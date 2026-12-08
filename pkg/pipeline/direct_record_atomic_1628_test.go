package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// snapshotEveryCall is a direct builder that, after each record the uploader
// makes, serialises the builder as a partial-manifest save does
// (SnapshotJSON) and notes a snapshot that lists the file as stored without
// its mode or its content hash.
type snapshotEveryCall struct {
	t     *testing.T
	inner *manifest.Builder
	path  string

	mu   sync.Mutex
	torn []string
}

func (s *snapshotEveryCall) RecordDirect(path string, r manifest.DirectFileRecord) {
	s.inner.RecordDirect(path, r)
	s.check("RecordDirect")
}

// check serialises the builder, as savePartialManifest does, and notes a
// snapshot whose entry has a key but no mode or no content hash.
func (s *snapshotEveryCall) check(after string) {
	s.t.Helper()
	snap, err := s.inner.SnapshotJSON()
	if err != nil {
		s.t.Errorf("snapshot after %s: %v", after, err)
		return
	}
	m, err := manifest.FromJSON(snap.JSON)
	if err != nil {
		s.t.Errorf("parse the snapshot after %s: %v", after, err)
		return
	}
	for _, f := range m.Files {
		if f.Path != s.path || f.S3Key == "" {
			continue
		}
		if _, ok := f.RecordedMode(); !ok || f.ContentHash == "" {
			s.mu.Lock()
			s.torn = append(s.torn, fmt.Sprintf("after %s: key %q, mode recorded %v, content hash %q", after, f.S3Key, ok, f.ContentHash))
			s.mu.Unlock()
		}
	}
}

// TestDirectUploader_RecordsAFileAllAtOnce pins #1628 item 4. The direct
// uploader recorded a stored file in three builder calls (RecordDirectFile,
// SetFileContentHash, SetFileMode), each under the builder's lock but none
// under one lock with the others, and not under manifestMu, which a
// partial-manifest save holds. A save between them stored a partial
// manifest listing the file as stored with no mode and no content hash. A
// run killed before the next save left it so, and its resume skips a file
// the partial manifest records as stored, keeping the entry as it is: the
// final manifest recorded no mode, and restore wrote the file 0644 where
// it was 0600.
func TestDirectUploader_RecordsAFileAllAtOnce(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	path := filepath.Join(src, "secret.key")
	content := []byte("a key only its owner reads")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := manifest.NewBuilder("u", src, "b", "", "r")
	if err != nil {
		t.Fatal(err)
	}
	inner.AddFile(manifest.FileEntry{Path: path, Size: info.Size(), ModTime: info.ModTime()})
	builder := &snapshotEveryCall{t: t, inner: inner, path: path}

	input := make(chan *Job, 1)
	output := make(chan *Job, 1)
	up, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: &mockS3Client{}, Bucket: "b", SourcePath: src, UploadID: "u",
		FileChecksums: true, ManifestBuilder: builder,
		Workers: 1, MaxRetries: 1, RetryDelay: time.Millisecond,
		WorkerPool: NewAdaptiveWorkerPool(ctx, &AdaptiveWorkerPoolConfig{
			InitialWorkers: 1, MaxWorkers: 1, EnableAdaptive: false,
		}),
	}, input, output)
	if err != nil {
		t.Fatal(err)
	}
	if err := up.Start(ctx); err != nil {
		t.Fatal(err)
	}
	input <- &Job{ID: 1, Chunk: chunking.Chunk{ID: 1, Files: []chunking.File{
		{Path: path, Size: info.Size(), ModTime: info.ModTime()},
	}}}
	close(input)
	job := <-output
	_ = up.Stop()
	if job.Error != nil {
		t.Fatalf("upload: %v", job.Error)
	}

	builder.mu.Lock()
	torn := builder.torn
	builder.mu.Unlock()
	if len(torn) > 0 {
		t.Errorf("a partial-manifest save between the uploader's records listed the file stored with no mode or "+
			"content hash; a resume keeps that entry, and restore writes the file 0644:\n%v", torn)
	}

	m := inner.Build()
	if len(m.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(m.Files))
	}
	f := m.Files[0]
	if f.S3Key == "" || f.Checksum == "" || f.ContentHash == "" {
		t.Errorf("entry = %+v: want its key, checksum and content hash", f)
	}
	mode, ok := f.RecordedMode()
	if want := uint32(0o600); runtime.GOOS != "windows" && (!ok || mode != want) {
		t.Errorf("mode = %o (recorded %v), want %o", mode, ok, want)
	}
}
