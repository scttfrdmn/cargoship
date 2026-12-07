package manifest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// condObjectStore is a one-bucket S3 endpoint for PutObject (with If-None-Match:
// *) and GetObject, keyed by URL path.
type condObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	gets    int
	denyGet bool
	getETag string // the ETag a GET answers with (#1830)
}

func (s *condObjectStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		s.puts++
		body, _ := io.ReadAll(r.Body)
		if _, ok := s.objects[r.URL.Path]; ok && r.Header.Get("If-None-Match") == "*" {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		s.objects[r.URL.Path] = body
		w.Header().Set("ETag", `"cargoship-test"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.gets++
		if s.denyGet {
			writeS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		body, ok := s.objects[r.URL.Path]
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		if s.getETag != "" {
			w.Header().Set("ETag", s.getETag)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>test</Message></Error>`)
}

// dropFirstPutResponse delivers the first PUT, then loses its response as a
// reset connection would, so the SDK retries a write that succeeded.
type dropFirstPutResponse struct {
	next    http.RoundTripper
	mu      sync.Mutex
	dropped bool
}

func (d *dropFirstPutResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.next.RoundTrip(r)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil || r.Method != http.MethodPut || d.dropped {
		return resp, err
	}
	d.dropped = true
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil, errors.New("read tcp: connection reset by peer (cargoship-test)")
}

// lossyStoreClient is a client for store whose first PUT's response is lost,
// with the SDK's retries on.
func lossyStoreClient(t *testing.T, store *condObjectStore) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:       &http.Client{Transport: &dropFirstPutResponse{next: http.DefaultTransport}},
		RetryMaxAttempts: 3,
	})
}

// TestCreateOnly_LostResponseIsOurs pins #1515: a CreateOnly manifest write
// whose first PUT stored the object but lost the response was retried by the
// SDK, got 412, and was reported as ErrManifestExists, so the pipeline said
// another upload held the ID. An object at the key that is, byte for byte, the
// one this write sent is this write's.
func TestCreateOnly_LostResponseIsOurs(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/k"
	newManifest := func(enc *EncryptionMetadata) *Manifest {
		return &Manifest{UploadID: "20261204-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0", Encryption: enc}
	}
	writes := map[string]func(context.Context, *s3.Client) error{
		"plaintext": func(ctx context.Context, c *s3.Client) error {
			return newManifest(nil).UploadToS3(ctx, c, true, CreateOnly())
		},
		"encrypted": func(ctx context.Context, c *s3.Client) error {
			m := newManifest(&EncryptionMetadata{Enabled: true, ManifestEncrypted: true, ManifestKMSKeyID: key})
			return m.UploadToS3WithEncryption(ctx, c, &fakeKMS{}, true, CreateOnly())
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			store := &condObjectStore{objects: map[string][]byte{}}
			if err := write(context.Background(), lossyStoreClient(t, store)); err != nil {
				t.Fatalf("a manifest this write stored was reported as another's: %v", err)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if store.puts != 2 || len(store.objects) != 1 {
				t.Fatalf("%d PUTs and %d objects, want the lost PUT, its retry, and one object", store.puts, len(store.objects))
			}
		})
	}
}

// TestCreateOnly_AnotherManifestIsStillTaken: the read-back of #1515 accepts
// only the bytes this write sent. Another manifest at the key, or one that
// can't be read back, is ErrManifestExists, as before.
func TestCreateOnly_AnotherManifestIsStillTaken(t *testing.T) {
	m := &Manifest{UploadID: "20261204-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0"}
	path := "/b/" + UploadKey(m.Prefix, m.UploadID, ManifestFileNameGZ)
	for _, tc := range []struct {
		name    string
		stored  []byte
		denyGet bool
		want    string
	}{
		{name: "another upload's manifest", stored: []byte("cargoship-test another manifest")},
		{name: "a longer object that starts with ours"},
		{name: "unreadable", stored: []byte("cargoship-test x"), denyGet: true, want: "read it back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := tc.stored
			if stored == nil { // our bytes, and more
				data, err := m.ToJSON()
				if err != nil {
					t.Fatal(err)
				}
				gz, err := gzipBytes(data)
				if err != nil {
					t.Fatal(err)
				}
				stored = append(gz, "cargoship-test"...)
			}
			store := &condObjectStore{objects: map[string][]byte{path: stored}, denyGet: tc.denyGet}
			err := m.UploadToS3(context.Background(), storeClient(t, store), true, CreateOnly())
			if !errors.Is(err, ErrManifestExists) {
				t.Fatalf("want ErrManifestExists, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want it to mention %q", err, tc.want)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if !bytes.Equal(store.objects[path], stored) || store.gets != 1 {
				t.Errorf("the stored object must be untouched and read back once (gets %d)", store.gets)
			}
		})
	}
}
