package manifest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// conditionalStore is an S3 endpoint for PutObject that answers a conditional
// write (If-None-Match) with status/code, and records what each PUT carried.
type conditionalStore struct {
	status int
	code   string

	mu   sync.Mutex
	puts []recordedPut
}

type recordedPut struct {
	ifNoneMatch string
	body        []byte
}

func (s *conditionalStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet { // #1515's read-back: another upload's manifest
		_, _ = io.WriteString(w, "cargoship-test another upload's manifest")
		return
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.puts = append(s.puts, recordedPut{ifNoneMatch: r.Header.Get("If-None-Match"), body: body})
	s.mu.Unlock()
	if r.Header.Get("If-None-Match") != "" && s.status != 0 {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+s.code+`</Code><Message>test</Message></Error>`)
		return
	}
	w.Header().Set("ETag", `"cargoship-test"`)
	w.WriteHeader(http.StatusOK)
}

func storeClient(t *testing.T, h http.Handler) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		RetryMaxAttempts: 1,
	})
}

// TestUploadToS3_CreateOnly pins #1436's conditional manifest write: with
// CreateOnly the manifest is sent with If-None-Match: *, a 412 (or a 409
// ConditionalRequestConflict) is ErrManifestExists, and a store that doesn't
// implement conditional writes fails it with ErrConditionalWritesUnsupported,
// sending nothing again (#3138: it got the same bytes in a plain write).
func TestUploadToS3_CreateOnly(t *testing.T) {
	m := &Manifest{UploadID: "20261203-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0"}
	for _, tc := range []struct {
		name            string
		status          int
		code            string
		opts            []WriteOption
		wantExists      bool
		wantUnsupported bool
		wantErr         bool
		wantPuts        int
		wantCond        bool
	}{
		{name: "plain write", opts: nil, wantPuts: 1},
		{name: "key is free", opts: []WriteOption{CreateOnly()}, wantPuts: 1, wantCond: true},
		{name: "key is taken", status: http.StatusPreconditionFailed, code: "PreconditionFailed",
			opts: []WriteOption{CreateOnly()}, wantExists: true, wantErr: true, wantPuts: 1, wantCond: true},
		{name: "a conditional write in progress", status: http.StatusConflict, code: "ConditionalRequestConflict",
			opts: []WriteOption{CreateOnly()}, wantExists: true, wantErr: true, wantPuts: 1, wantCond: true},
		{name: "no conditional writes", status: http.StatusNotImplemented, code: "NotImplemented",
			opts: []WriteOption{CreateOnly()}, wantUnsupported: true, wantErr: true, wantPuts: 1, wantCond: true},
		{name: "another error", status: http.StatusForbidden, code: "AccessDenied",
			opts: []WriteOption{CreateOnly()}, wantErr: true, wantPuts: 1, wantCond: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &conditionalStore{status: tc.status, code: tc.code}
			err := m.UploadToS3(context.Background(), storeClient(t, store), true, tc.opts...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("UploadToS3 err = %v, want error %v", err, tc.wantErr)
			}
			if got := errors.Is(err, ErrManifestExists); got != tc.wantExists {
				t.Fatalf("errors.Is(err, ErrManifestExists) = %v, want %v (err %v)", got, tc.wantExists, err)
			}
			if got := errors.Is(err, ErrConditionalWritesUnsupported); got != tc.wantUnsupported {
				t.Fatalf("errors.Is(err, ErrConditionalWritesUnsupported) = %v, want %v (err %v)", got, tc.wantUnsupported, err)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.puts) != tc.wantPuts {
				t.Fatalf("%d PUTs, want %d", len(store.puts), tc.wantPuts)
			}
			if cond := store.puts[0].ifNoneMatch == "*"; cond != tc.wantCond {
				t.Fatalf("first PUT If-None-Match %q, want conditional %v", store.puts[0].ifNoneMatch, tc.wantCond)
			}
			last := store.puts[len(store.puts)-1]
			if !tc.wantErr {
				got, err := FromJSONCompressed(last.body)
				if err != nil || got.UploadID != m.UploadID {
					t.Fatalf("stored manifest unreadable (%v) or wrong (%+v)", err, got)
				}
			}
		})
	}
}
