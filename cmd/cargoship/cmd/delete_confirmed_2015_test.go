package cmd

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answeringDeleter answers each DeleteObjects with the keys of the request
// it lists deleted and those it lists refused, and records whether the
// request was quiet.
type answeringDeleter struct {
	deleted, refused map[string]bool
	quiet            []bool
}

func (d *answeringDeleter) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	d.quiet = append(d.quiet, aws.ToBool(in.Delete.Quiet))
	out := &s3.DeleteObjectsOutput{}
	for _, o := range in.Delete.Objects {
		k := aws.ToString(o.Key)
		switch {
		case d.refused[k]:
			out.Errors = append(out.Errors, types.Error{Key: o.Key, Code: aws.String("AccessDenied"), Message: aws.String("Access Denied")})
		case d.deleted[k]:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: o.Key})
		}
	}
	return out, nil
}

// HeadObject finds each key the fake lists deleted gone, and every other
// one still stored: it deletes nothing.
func (d *answeringDeleter) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if d.deleted[aws.ToString(in.Key)] {
		return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"}
	}
	return &s3.HeadObjectOutput{}, nil
}

// TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted pins #2015. In
// Quiet mode a DeleteObjects answer lists only the keys it couldn't delete,
// and deleteKeyBatches counted every other key deleted: an answer that
// listed nothing, from an endpoint that deleted nothing, read as every key
// deleted, and its keys as confirmed. It asks for each key's result, counts
// a key deleted only when the answer lists it so, and reports a key the
// answer doesn't list as a per-key error, which confirmedKeys leaves out.
func TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted(t *testing.T) {
	keys := []string{"p/uploads/u/a", "p/uploads/u/b", "p/uploads/u/c"}
	for _, tc := range []struct {
		name             string
		deleted, refused []string
		wantDeleted      []string
		wantFailed       map[string]string // key: code
	}{
		{name: "each key listed deleted", deleted: keys, wantDeleted: keys, wantFailed: map[string]string{}},
		{name: "an answer that lists nothing confirms nothing", wantFailed: map[string]string{
			keys[0]: "NotConfirmed", keys[1]: "NotConfirmed", keys[2]: "NotConfirmed"}},
		{name: "one deleted, one refused, one not listed", deleted: keys[:1], refused: keys[1:2],
			wantDeleted: keys[:1], wantFailed: map[string]string{keys[1]: "AccessDenied", keys[2]: "NotConfirmed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := func(ks []string) map[string]bool {
				m := map[string]bool{}
				for _, k := range ks {
					m[k] = true
				}
				return m
			}
			d := &answeringDeleter{deleted: set(tc.deleted), refused: set(tc.refused)}
			n, failed, err := deleteKeyBatches(context.Background(), d, "b", keys, 0, nil)
			require.NoError(t, err)
			assert.Equal(t, []bool{false}, d.quiet, "each key's result is asked for")
			assert.Equal(t, len(tc.wantDeleted), n)
			got := map[string]string{}
			for _, e := range failed {
				got[aws.ToString(e.Key)] = aws.ToString(e.Code)
			}
			assert.Equal(t, tc.wantFailed, got)
			want := tc.wantDeleted
			if want == nil {
				want = []string{}
			}
			assert.Equal(t, want, confirmedKeys(keys, n, failed), "what is confirmed deleted")
		})
	}
}

// deleteEndpoint is an S3 endpoint for deleteKeyBatches: it answers each
// DeleteObjects with answer, given the keys sent, and each HEAD with 404 for
// a key in gone, 500 for one in failing, and 200 otherwise.
type deleteEndpoint struct {
	answer        func(keys []string) string
	status        int // of each DeleteObjects answer, 200 when unset
	gone, failing map[string]bool
	mu            sync.Mutex
	heads         []string
}

func (d *deleteEndpoint) client(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			var req struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var keys []string
			for _, o := range req.Objects {
				keys = append(keys, o.Key)
			}
			w.Header().Set("Content-Type", "application/xml")
			if d.status != 0 {
				w.WriteHeader(d.status)
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+d.answer(keys)+`</DeleteResult>`)
		case r.Method == http.MethodHead:
			d.mu.Lock()
			d.heads = append(d.heads, key)
			d.mu.Unlock()
			switch {
			case d.gone[key]:
				w.WriteHeader(http.StatusNotFound)
			case d.failing[key]:
				w.WriteHeader(http.StatusInternalServerError)
			}
		default:
			http.Error(w, "the test endpoint doesn't serve "+r.Method, http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}

// rawDeleted lists keys deleted in a DeleteObjects answer as they are, with
// no XML escaping: a raw CR, as S3 may send one.
func rawDeleted(keys []string) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("<Deleted><Key>" + k + "</Key></Deleted>")
	}
	return b.String()
}

// TestDeleteKeyBatches_HeadsAKeyItsAnswerDoesntConfirm pins the #2035
// review's M1. A key the DeleteObjects answer doesn't list as deleted was
// NotConfirmed, but the answer's keys aren't always the keys sent: XML reads
// a raw CR as an LF, so a direct upload's "Icon\r", common on macOS, came
// back as "Icon\n", and an answer with a character XML can't carry, such as
// U+0001, failed to parse at all, and failed the batch. Each such delete
// failed every run, of keys S3 had deleted. A key the answer doesn't confirm
// is HEADed: a 404 is a delete done. An answer that can't be read HEADs
// each key of its batch. A key still stored is NotConfirmed, as before.
func TestDeleteKeyBatches_HeadsAKeyItsAnswerDoesntConfirm(t *testing.T) {
	icon, ctrl := "p/uploads/u/files/Icon\r", "p/uploads/u/files/x\x01y"
	for _, tc := range []struct {
		name          string
		keys          []string
		answer        func(keys []string) string
		status        int
		gone, failing []string
		wantErr       string
		wantDeleted   int
		wantFailed    map[string]string // key: what its message holds
		wantHeads     []string
	}{
		{name: "a CR the answer reads as an LF, of a key S3 no longer stores, is deleted",
			keys: []string{icon, "p/uploads/u/files/a"}, answer: rawDeleted, gone: []string{icon},
			wantDeleted: 2, wantFailed: map[string]string{}, wantHeads: []string{icon}},
		{name: "an empty answer, of a key S3 still stores, isn't confirmed",
			keys: []string{"p/uploads/u/files/a"}, answer: func([]string) string { return "" },
			wantFailed: map[string]string{"p/uploads/u/files/a": "doesn't list it as deleted, and it is still stored"},
			wantHeads:  []string{"p/uploads/u/files/a"}},
		{name: "an answer that can't be read, of keys S3 no longer stores, is a delete done",
			keys: []string{ctrl, "p/uploads/u/files/a"}, answer: func([]string) string { return "<Deleted><Key>&#x1;</Key></Deleted>" },
			gone: []string{ctrl, "p/uploads/u/files/a"}, wantDeleted: 2, wantFailed: map[string]string{},
			wantHeads: []string{ctrl, "p/uploads/u/files/a"}},
		{name: "an answer that can't be read, of a key S3 still stores, isn't confirmed",
			keys: []string{ctrl}, answer: func([]string) string { return "<Deleted><Key>&#x1;</Key></Deleted>" },
			wantFailed: map[string]string{ctrl: "couldn't be read"}, wantHeads: []string{ctrl}},
		{name: "a HEAD that fails leaves it unconfirmed, and says why",
			keys: []string{"p/uploads/u/files/a"}, answer: func([]string) string { return "" },
			failing:    []string{"p/uploads/u/files/a"},
			wantFailed: map[string]string{"p/uploads/u/files/a": "a HEAD of it failed"}, wantHeads: []string{"p/uploads/u/files/a"}},
		{name: "an error answer that can't be read stops the batch, as one that can does",
			keys: []string{"p/uploads/u/files/a"}, status: http.StatusInternalServerError,
			answer: func([]string) string { return "<Code>&#x1;</Code>" }, wantErr: "delete batch 0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := func(ks []string) map[string]bool {
				m := map[string]bool{}
				for _, k := range ks {
					m[k] = true
				}
				return m
			}
			d := &deleteEndpoint{answer: tc.answer, status: tc.status, gone: set(tc.gone), failing: set(tc.failing)}
			n, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", tc.keys, 0, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, d.heads, "nothing is HEADed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantDeleted, n, "deleted")
			got := map[string]string{}
			for _, e := range failed {
				assert.Equal(t, "NotConfirmed", aws.ToString(e.Code))
				got[aws.ToString(e.Key)] = aws.ToString(e.Message)
			}
			require.Len(t, got, len(tc.wantFailed), "%v", got)
			for k, msg := range tc.wantFailed {
				assert.Contains(t, got[k], msg, "%q", k)
			}
			assert.ElementsMatch(t, tc.wantHeads, d.heads, "what is HEADed")
		})
	}
}

// TestDeleteKeyBatches_NamesARefusalOfAKeyAsXMLReadsIt: a refusal whose key
// XML read as another, "Icon\n" for "Icon\r", is no key sent. The key sent
// is HEADed, and still stored, so it isn't confirmed; and the refusal is
// reported as it came, so S3's reason isn't lost.
func TestDeleteKeyBatches_NamesARefusalOfAKeyAsXMLReadsIt(t *testing.T) {
	icon := "p/uploads/u/files/Icon\r"
	d := &deleteEndpoint{answer: func(keys []string) string {
		return "<Error><Key>" + keys[0] + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>"
	}}
	n, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", []string{icon}, 0, nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	got := map[string]string{}
	for _, e := range failed {
		got[aws.ToString(e.Key)] = aws.ToString(e.Code)
	}
	assert.Equal(t, map[string]string{icon: "NotConfirmed", "p/uploads/u/files/Icon\n": "AccessDenied"}, got)
	assert.Equal(t, []string{icon}, d.heads)
}
