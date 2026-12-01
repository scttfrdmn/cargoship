package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// fakePutAPI captures the last PutObject call.
type fakePutAPI struct {
	key      string
	body     []byte
	sse      s3types.ServerSideEncryption
	kmsKeyID string
}

func (f *fakePutAPI) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.key = aws.ToString(in.Key)
	f.body, _ = io.ReadAll(in.Body)
	f.sse, f.kmsKeyID = in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId)
	return &s3.PutObjectOutput{}, nil
}

// TestWriteStatus_Encryption pins #1212: a fleet writer with a KMS key stores its
// heartbeat SSE-KMS under that key; without one it keeps the bucket default.
func TestWriteStatus_Encryption(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/fleet"
	tests := []struct {
		name    string
		kmsKey  string
		wantSSE s3types.ServerSideEncryption
	}{
		{"fleet key", key, s3types.ServerSideEncryptionAwsKms},
		{"no key: bucket default", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakePutAPI{}
			if err := WriteStatus(context.Background(), api, "bucket", "writers/w1", WriterStatus{WriterID: "w1"}, tt.kmsKey); err != nil {
				t.Fatalf("WriteStatus: %v", err)
			}
			if api.sse != tt.wantSSE || api.kmsKeyID != tt.kmsKey {
				t.Errorf("SSE = %q key %q, want %q key %q", api.sse, api.kmsKeyID, tt.wantSSE, tt.kmsKey)
			}
		})
	}
}

func TestWriteStatus_KeyAndRoundTrip(t *testing.T) {
	api := &fakePutAPI{}
	st := WriterStatus{
		WriterID:   "lab-nas-1",
		Hostname:   "nas.local",
		InstanceID: "inst-1",
		UpdatedAt:  time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC),
		Sources:    []SourceStatus{{Path: "/data", OK: true, Files: 3, Bytes: 42}},
	}
	if err := WriteStatus(context.Background(), api, "bucket", "archives/writers/lab-nas-1", st, ""); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	if want := "archives/writers/lab-nas-1/status.json"; api.key != want {
		t.Errorf("key = %q, want %q", api.key, want)
	}
	var got WriterStatus
	if err := json.Unmarshal(api.body, &got); err != nil {
		t.Fatalf("stored body is not valid JSON: %v", err)
	}
	if got.WriterID != st.WriterID || !got.UpdatedAt.Equal(st.UpdatedAt) || len(got.Sources) != 1 {
		t.Errorf("round-trip mismatch: got %+v", got)
	}
	if !got.Healthy() {
		t.Errorf("Healthy() = false, want true for an all-OK writer")
	}
}

// fakeReadAPI serves a fixed set of CommonPrefixes and per-key object bodies,
// and fails GetObject with getErrs[key] when one is set.
type fakeReadAPI struct {
	commonPrefixes []string
	objects        map[string][]byte
	getErrs        map[string]error
	gotListPrefix  string
}

func (f *fakeReadAPI) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.gotListPrefix = aws.ToString(in.Prefix)
	out := &s3.ListObjectsV2Output{}
	for _, p := range f.commonPrefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, s3types.CommonPrefix{Prefix: aws.String(p)})
	}
	return out, nil
}

func (f *fakeReadAPI) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := f.getErrs[aws.ToString(in.Key)]; err != nil {
		return nil, err
	}
	body, ok := f.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func mustJSON(t *testing.T, st WriterStatus) []byte {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestListWriterStatuses(t *testing.T) {
	api := &fakeReadAPI{
		commonPrefixes: []string{
			"nas/writers/a/",
			"nas/writers/b/",
			"nas/writers/bad/",
			"nas/writers/missing/",
		},
		objects: map[string][]byte{
			"nas/writers/a/status.json":   mustJSON(t, WriterStatus{WriterID: "a", Sources: []SourceStatus{{OK: true}}}),
			"nas/writers/b/status.json":   mustJSON(t, WriterStatus{WriterID: "b", Sources: []SourceStatus{{OK: false, LastError: "boom"}}}),
			"nas/writers/bad/status.json": []byte("{not json"),
			// "missing" has no status.json at all.
		},
	}
	got, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	if api.gotListPrefix != "nas/writers/" {
		t.Errorf("list prefix = %q, want nas/writers/", api.gotListPrefix)
	}
	// bad (unparseable) and missing (no object) are both skipped.
	if len(got) != 2 {
		t.Fatalf("got %d writers, want 2: %+v", len(got), got)
	}
	byID := map[string]WriterStatus{}
	for _, s := range got {
		byID[s.WriterID] = s
	}
	if !byID["a"].Healthy() {
		t.Errorf("writer a should be healthy")
	}
	if byID["b"].Healthy() {
		t.Errorf("writer b has a failed source; should be unhealthy")
	}
}

// TestListWriterStatuses_ReportsUnreadableHeartbeat pins the #1212 follow-on: a
// heartbeat stored SSE-KMS can't be read by a control identity without
// kms:Decrypt on the fleet key, and every read error used to drop the writer
// silently, so fleet status and fleet monitor saw a KMS fleet as empty.
func TestListWriterStatuses_ReportsUnreadableHeartbeat(t *testing.T) {
	denied := errors.New("api error AccessDenied: kms:Decrypt not allowed")
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/a/", "nas/writers/kms/", "nas/writers/missing/"},
		objects: map[string][]byte{
			"nas/writers/a/status.json": mustJSON(t, WriterStatus{WriterID: "a", Sources: []SourceStatus{{OK: true}}}),
		},
		getErrs: map[string]error{"nas/writers/kms/status.json": denied},
	}
	got, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	var unreadable *UnreadableHeartbeatsError
	if !errors.As(err, &unreadable) {
		t.Fatalf("ListWriterStatuses error = %v, want an UnreadableHeartbeatsError naming writer kms", err)
	}
	if len(unreadable.Writers) != 1 || !errors.Is(unreadable.Writers["kms"], denied) {
		t.Errorf("unreadable = %v, want only writer kms with the read error", unreadable.Writers)
	}
	if !strings.Contains(err.Error(), "kms:Decrypt") {
		t.Errorf("error %q should point at kms:Decrypt", err)
	}
	// The readable writer is still returned; the one with no heartbeat yet is skipped.
	if len(got) != 1 || got[0].WriterID != "a" {
		t.Errorf("got %+v, want only writer a", got)
	}
}

func TestListWriterStatuses_SkipsOversizedBody(t *testing.T) {
	huge := bytes.Repeat([]byte("x"), maxStatusBytes+1024)
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/big/"},
		objects:        map[string][]byte{"nas/writers/big/status.json": huge},
	}
	got, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	// A body truncated at the size bound won't parse as JSON, so it's skipped.
	if len(got) != 0 {
		t.Errorf("oversized body should be skipped, got %d writers", len(got))
	}
}

func TestStatusKey(t *testing.T) {
	if got := StatusKey("archives/writers/x"); got != "archives/writers/x/status.json" {
		t.Errorf("StatusKey = %q", got)
	}
}

func TestHealthy_NoSources(t *testing.T) {
	if (WriterStatus{}).Healthy() {
		t.Errorf("a writer with no sources is not healthy")
	}
}
