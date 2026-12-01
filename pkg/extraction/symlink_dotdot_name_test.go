package extraction

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestSymlinkTargetUnsafe_DotDotComponentOnly pins #1335 for tar member
// handling: a symlink target is refused for a ".." component, not for any ".."
// in its text. "..data/x.txt", the link a Kubernetes ConfigMap mount holds,
// stays inside the extraction directory.
func TestSymlinkTargetUnsafe_DotDotComponentOnly(t *testing.T) {
	tests := []struct {
		linkname string
		want     bool
	}{
		{"..data/x.txt", false},
		{"..2026_01", false},
		{"..x", false},
		{"...", false},
		{"sub/..data", false},
		{"..", true},
		{"../outside", true},
		{"sub/../../outside", true},
		{"sub/..", true},
		{`..\outside`, true},
		{`sub\..\..\outside`, true},
		{"/etc/passwd", true},
		{`C:\Windows`, true},
	}
	for _, tc := range tests {
		if got := symlinkTargetUnsafe(tc.linkname); got != tc.want {
			t.Errorf("symlinkTargetUnsafe(%q) = %v, want %v", tc.linkname, got, tc.want)
		}
	}
}

// TestExtractor_KubernetesMountSymlinks extracts the layout of a ConfigMap
// mount: x.txt -> ..data/x.txt, ..data -> ..2026_01, and the file in
// ..2026_01/. It used to fail with "must not contain '..'" (#1335).
func TestExtractor_KubernetesMountSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks on Windows needs a privilege the runner may not have")
	}
	content := "configmap value"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range []*tar.Header{
		{Name: "..2026_01/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "..2026_01/x.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("write header %s: %v", h.Name, err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(content)); err != nil {
				t.Fatalf("write %s: %v", h.Name, err)
			}
		}
	}
	for _, h := range []*tar.Header{
		{Name: "..data", Typeflag: tar.TypeSymlink, Linkname: "..2026_01", Mode: 0o777},
		{Name: "x.txt", Typeflag: tar.TypeSymlink, Linkname: "..data/x.txt", Mode: 0o777},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("write header %s: %v", h.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}

	out := t.TempDir()
	extractor, err := NewExtractor(&ExtractorConfig{
		S3Client:  &mockS3Client{body: io.NopCloser(bytes.NewReader(buf.Bytes()))},
		Bucket:    "test-bucket",
		Key:       "archive.tar.gz",
		OutputDir: out,
	})
	if err != nil {
		t.Fatalf("create extractor: %v", err)
	}
	if _, err := extractor.Extract(context.Background()); err != nil {
		t.Fatalf("extract a ConfigMap mount's layout: %v", err)
	}
	for link, want := range map[string]string{"x.txt": "..data/x.txt", "..data": "..2026_01"} {
		got, err := os.Readlink(filepath.Join(out, link))
		if err != nil {
			t.Fatalf("readlink %s: %v", link, err)
		}
		if got != want {
			t.Errorf("%s -> %q, want %q", link, got, want)
		}
	}
	got, err := os.ReadFile(filepath.Join(out, "x.txt"))
	if err != nil {
		t.Fatalf("read through x.txt: %v", err)
	}
	if string(got) != content {
		t.Errorf("x.txt reads %q, want %q", got, content)
	}
}
