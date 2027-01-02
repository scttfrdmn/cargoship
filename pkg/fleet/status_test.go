package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// and fails GetObject with getErrs[key] when one is set. A listing without a
// delimiter returns the objects and keys under its prefix, last modified at
// modTimes[key] (fakeModTime when unset), or fails with listErrs[prefix].
type fakeReadAPI struct {
	commonPrefixes []string
	objects        map[string][]byte
	keys           []string // objects with no body, listed only
	modTimes       map[string]time.Time
	getErrs        map[string]error
	listErrs       map[string]error
	gotListPrefix  string
}

var fakeModTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func (f *fakeReadAPI) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	prefix := aws.ToString(in.Prefix)
	out := &s3.ListObjectsV2Output{}
	if aws.ToString(in.Delimiter) != "" {
		f.gotListPrefix = prefix
		for _, p := range f.commonPrefixes {
			out.CommonPrefixes = append(out.CommonPrefixes, s3types.CommonPrefix{Prefix: aws.String(p)})
		}
		return out, nil
	}
	if err := f.listErrs[prefix]; err != nil {
		return nil, err
	}
	keys := append([]string(nil), f.keys...)
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		mod, ok := f.modTimes[k]
		if !ok {
			mod = fakeModTime
		}
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k), LastModified: aws.Time(mod)})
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
	mod, ok := f.modTimes[aws.ToString(in.Key)]
	if !ok {
		mod = fakeModTime
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), LastModified: aws.Time(mod)}, nil
}

// mustJSON is st as WriteStatus writes it: with the format floor (#3166).
func mustJSON(t *testing.T, st WriterStatus) []byte {
	t.Helper()
	st.Floor = floor.Mark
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
		},
		// "missing" has a completed backup and no status.json at all.
		keys: []string{
			"nas/writers/missing/uploads/u1/shard-0/chunk-0.tar.zst",
			"nas/writers/missing/uploads/u1/manifest.json.gz",
		},
	}
	got, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	if api.gotListPrefix != "nas/writers/" {
		t.Errorf("list prefix = %q, want nas/writers/", api.gotListPrefix)
	}
	// #1342: bad (unparseable) and missing (no object) used to be skipped; they
	// come back as silent writers.
	want := []SilentWriter{
		{WriterID: "bad", Unparseable: true, LastActivity: fakeModTime},
		{WriterID: "missing", LastActivity: fakeModTime, CompletedBackup: true},
	}
	if len(silent) != len(want) {
		t.Fatalf("silent = %+v, want %+v", silent, want)
	}
	for i := range want {
		if silent[i] != want[i] {
			t.Errorf("silent[%d] = %+v, want %+v", i, silent[i], want[i])
		}
	}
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
	got, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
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
	// The readable writer is still returned, and the one with no heartbeat too.
	if len(got) != 1 || got[0].WriterID != "a" {
		t.Errorf("got %+v, want only writer a", got)
	}
	if len(silent) != 1 || silent[0].WriterID != "missing" {
		t.Errorf("silent = %+v, want only writer missing", silent)
	}
}

func TestListWriterStatuses_OversizedBodyIsUnparseable(t *testing.T) {
	huge := bytes.Repeat([]byte("x"), maxStatusBytes+1024)
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/big/"},
		objects:        map[string][]byte{"nas/writers/big/status.json": huge},
	}
	got, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	// A body truncated at the size bound won't parse as JSON.
	if len(got) != 0 || len(silent) != 1 || !silent[0].Unparseable {
		t.Errorf("got %+v, silent %+v: want the oversized heartbeat reported as unparseable", got, silent)
	}
}

// TestListWriterStatuses_SilentWriterObjects: what a silent writer's objects
// say about it. Its newest object is its last activity; a final manifest, in
// any form, is a completed backup, and nothing else is, nor one at the
// location before #1012, "//uploads/", which no release reads now (#3167);
// a listing that fails is reported on the writer, not as an error for the
// fleet.
func TestListWriterStatuses_SilentWriterObjects(t *testing.T) {
	older, newer := fakeModTime.Add(-time.Hour), fakeModTime.Add(time.Hour)
	denied := errors.New("api error AccessDenied")
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/new/", "nas/writers/enc/", "nas/writers/legacy/", "nas/writers/denied/"},
		keys: []string{
			"nas/writers/new/uploads/u1/shard-0/chunk-0.tar.zst",
			"nas/writers/new/uploads/u1/shard-0/chunk-1.tar.zst",
			"nas/writers/new/uploads/u1/manifest.partial.json.gz", // not a final manifest
			"nas/writers/enc/uploads/u1/manifest.encrypted.json.gz",
			"nas/writers/legacy//uploads/u1/manifest.json",
			"nas/writers/denied/uploads/u1/manifest.json.gz",
		},
		modTimes: map[string]time.Time{
			"nas/writers/new/uploads/u1/shard-0/chunk-0.tar.zst": older,
			"nas/writers/new/uploads/u1/shard-0/chunk-1.tar.zst": newer,
		},
		listErrs: map[string]error{"nas/writers/denied/": denied},
	}
	got, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil || len(got) != 0 {
		t.Fatalf("ListWriterStatuses = %+v, %v; want only silent writers", got, err)
	}
	byID := map[string]SilentWriter{}
	for _, s := range silent {
		byID[s.WriterID] = s
	}
	if s := byID["new"]; s.CompletedBackup || !s.LastActivity.Equal(newer) || s.ListErr != nil {
		t.Errorf("new = %+v, want no completed backup and its newest object's time", s)
	}
	if s := byID["enc"]; !s.CompletedBackup {
		t.Errorf("enc = %+v, want a completed backup", s)
	}
	if s := byID["legacy"]; s.CompletedBackup || s.UnfinishedUploads != 0 {
		t.Errorf("legacy = %+v, want no completed backup and no upload: //uploads/ isn't read", s)
	}
	if s := byID["denied"]; !errors.Is(s.ListErr, denied) || s.CompletedBackup || !s.LastActivity.IsZero() {
		t.Errorf("denied = %+v, want the list error and nothing else known", s)
	}
}

// TestListWriterStatuses_CountsUnfinishedUploads pins #1614 item 3: a first
// backup that crash-loops writes chunks under a new upload on each restart,
// as a sync can't resume, and never a heartbeat, so it showed "first backup
// in progress" for as long as it kept failing. The listing counts the
// writer's uploads with objects and no final manifest.
func TestListWriterStatuses_CountsUnfinishedUploads(t *testing.T) {
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/loop/", "nas/writers/done/"},
		keys: []string{
			"nas/writers/loop/uploads/u1/shard-0/chunk-0.tar.zst",
			"nas/writers/loop/uploads/u1/shard-0/chunk-1.tar.zst",
			"nas/writers/loop/uploads/u2/shard-0/chunk-0.tar.zst",
			"nas/writers/loop/uploads/u3/shard-0/chunk-0.tar.zst",
			"nas/writers/loop/uploads/u4/shard-0/chunk-0.tar.zst",
			"nas/writers/done/uploads/u1/shard-0/chunk-0.tar.zst",
			"nas/writers/done/uploads/u1/manifest.json.gz",
			"nas/writers/done/uploads/u2/shard-0/chunk-0.tar.zst",
		},
	}
	_, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	byID := map[string]SilentWriter{}
	for _, s := range silent {
		byID[s.WriterID] = s
	}
	if got := byID["loop"].UnfinishedUploads; got != 4 {
		t.Errorf("loop: UnfinishedUploads = %d, want 4 (u1 to u4, none with a final manifest)", got)
	}
	if got := byID["done"].UnfinishedUploads; got != 1 {
		t.Errorf("done: UnfinishedUploads = %d, want 1 (u2; u1 has its final manifest)", got)
	}
	if byID["loop"].InFirstBackup(fakeModTime, time.Hour) {
		t.Error("a first backup restarted three times, none finished, is still called in progress")
	}
}

// TestSilentWriter_InFirstBackup pins the grace rule (#1342): only a writer
// with no heartbeat at all, no completed backup, and an object written within
// the threshold is a new writer in its first backup.
func TestSilentWriter_InFirstBackup(t *testing.T) {
	now := fakeModTime
	const threshold = 2 * time.Hour
	tests := []struct {
		name string
		s    SilentWriter
		want bool
	}{
		{"uploading its first backup", SilentWriter{LastActivity: now.Add(-time.Minute)}, true},
		{"at the threshold", SilentWriter{LastActivity: now.Add(-threshold)}, true},
		{"uploads stopped past the threshold", SilentWriter{LastActivity: now.Add(-threshold - time.Second)}, false},
		{"completed a backup, no heartbeat", SilentWriter{LastActivity: now.Add(-time.Minute), CompletedBackup: true}, false},
		{"unparseable heartbeat", SilentWriter{LastActivity: now.Add(-time.Minute), Unparseable: true}, false},
		{"objects not listed", SilentWriter{ListErr: errors.New("denied")}, false},
		{"no objects found", SilentWriter{}, false},
		// #1614 item 3: a sync can't resume, so each restart of a first
		// backup starts another upload, and the one in progress is
		// unfinished too. Two restarts are tolerated (review round 2: a
		// reboot and a container update left three uploads, which was
		// flagged); a third restart is a crash loop.
		{"restarted once", SilentWriter{LastActivity: now.Add(-time.Minute), UnfinishedUploads: 2}, true},
		{"rebooted, then updated, and still uploading", SilentWriter{LastActivity: now.Add(-time.Minute), UnfinishedUploads: 3}, true},
		{"restarted a third time", SilentWriter{LastActivity: now.Add(-time.Minute), UnfinishedUploads: 4}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.s.InFirstBackup(now, threshold); got != tt.want {
				t.Errorf("InFirstBackup = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStatusKey(t *testing.T) {
	if got := StatusKey("archives/writers/x"); got != "archives/writers/x/status.json" {
		t.Errorf("StatusKey = %q", got)
	}
}

// TestListWriterStatuses_WriterIDFromKey pins #1423: a heartbeat's writer id
// was taken from its body, so writer A could write writer_id: B into
// writers/A/status.json and appear as B (two B rows, no A, B's alerts
// firing). The id now comes from the key. A body that names another writer
// is reported on its key's writer as an unparseable heartbeat; one that
// names none takes the key's.
func TestListWriterStatuses_WriterIDFromKey(t *testing.T) {
	ok := []SourceStatus{{OK: true}}
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/A/", "nas/writers/B/", "nas/writers/C/"},
		objects: map[string][]byte{
			"nas/writers/A/status.json": mustJSON(t, WriterStatus{WriterID: "B", Sources: ok}),
			"nas/writers/B/status.json": mustJSON(t, WriterStatus{WriterID: "B", Sources: ok}),
			"nas/writers/C/status.json": mustJSON(t, WriterStatus{Sources: ok}),
		},
	}
	got, silent, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil {
		t.Fatalf("ListWriterStatuses: %v", err)
	}
	var ids []string
	for _, st := range got {
		ids = append(ids, st.WriterID)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "B,C" {
		t.Errorf("heartbeat writer ids = %v, want B and C, each once: A's heartbeat must not appear as B", ids)
	}
	if len(silent) != 1 || silent[0].WriterID != "A" || !silent[0].Unparseable {
		t.Fatalf("silent = %+v, want writer A, its heartbeat reported as unparseable", silent)
	}
	if silent[0].WrongWriterID != "B" {
		t.Errorf("WrongWriterID = %q, want the id the body names, B", silent[0].WrongWriterID)
	}
	if s := silent[0]; s.InFirstBackup(fakeModTime, time.Hour) {
		t.Error("a writer whose heartbeat names another writer is not in its first backup: fleet monitor must alert on it")
	}
}

// TestValidateBase pins #1424: no fleet base with a writers segment, where a
// writer's data prefix could hold other writers' control prefixes.
func TestValidateBase(t *testing.T) {
	for _, tc := range []struct {
		base string
		ok   bool
	}{
		{"", true}, {"nas", true}, {"a/b", true}, {"my-writers", true}, {"writers-x", true}, {"fleet", true},
		{"writers", false}, {"writers/x", false}, {"a/writers", false}, {"a/writers/b", false},
	} {
		err := ValidateBase(tc.base)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateBase(%q) = %v, want ok=%v", tc.base, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "#1424") {
			t.Errorf("ValidateBase(%q) = %v, want it to cite #1424", tc.base, err)
		}
	}
}

// TestListWriterStatuses_StoredAtBoundsAge pins #1418: a heartbeat's age and
// clock skew come from when S3 stored it as well as its updated_at, so a
// writer whose clock runs ahead can't look fresher than S3 saw it.
func TestListWriterStatuses_StoredAtBoundsAge(t *testing.T) {
	stored := fakeModTime
	ok := []SourceStatus{{OK: true}}
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/fast/", "nas/writers/slow/", "nas/writers/near/"},
		objects: map[string][]byte{
			"nas/writers/fast/status.json": mustJSON(t, WriterStatus{WriterID: "fast", UpdatedAt: stored.Add(30 * 24 * time.Hour), Sources: ok}),
			"nas/writers/slow/status.json": mustJSON(t, WriterStatus{WriterID: "slow", UpdatedAt: stored.Add(-time.Hour), Sources: ok}),
			"nas/writers/near/status.json": mustJSON(t, WriterStatus{WriterID: "near", UpdatedAt: stored.Add(MaxClockSkew), Sources: ok}),
		},
	}
	got, _, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	if err != nil || len(got) != 3 {
		t.Fatalf("ListWriterStatuses = %+v, %v", got, err)
	}
	byID := map[string]WriterStatus{}
	for _, s := range got {
		byID[s.WriterID] = s
	}
	now := stored.Add(3 * time.Hour)
	tests := []struct {
		id      string
		age     time.Duration
		skew    time.Duration
		healthy bool
	}{
		{"fast", 3 * time.Hour, 30 * 24 * time.Hour, false},
		{"slow", 4 * time.Hour, -time.Hour, true},
		{"near", 3 * time.Hour, MaxClockSkew, true},
	}
	for _, tt := range tests {
		st := byID[tt.id]
		if !st.StoredAt.Equal(stored) {
			t.Errorf("%s: StoredAt = %v, want the object's LastModified %v", tt.id, st.StoredAt, stored)
		}
		if got := st.Age(now); got != tt.age {
			t.Errorf("%s: Age = %v, want %v", tt.id, got, tt.age)
		}
		if got := st.ClockSkew(); got != tt.skew {
			t.Errorf("%s: ClockSkew = %v, want %v", tt.id, got, tt.skew)
		}
		if got := st.Healthy(); got != tt.healthy {
			t.Errorf("%s: Healthy = %v, want %v", tt.id, got, tt.healthy)
		}
	}
	// Without StoredAt (a heartbeat not read from S3) age is from updated_at.
	if st := (WriterStatus{UpdatedAt: stored}); st.Age(now) != 3*time.Hour || st.ClockSkew() != 0 {
		t.Errorf("no StoredAt: Age = %v, ClockSkew = %v", st.Age(now), st.ClockSkew())
	}
}

func TestHealthy_NoSources(t *testing.T) {
	if (WriterStatus{}).Healthy() {
		t.Errorf("a writer with no sources is not healthy")
	}
}
