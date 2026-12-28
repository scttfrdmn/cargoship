package fsynctest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// failures is a testing.TB that keeps what Errorf reports.
type failures struct {
	testing.TB
	got []string
}

func (f *failures) Helper() {}

func (f *failures) Errorf(format string, args ...any) {
	f.got = append(f.got, fmt.Sprintf(format, args...))
}

// write is a temp-and-rename write of data to path, with its fsyncs in the
// order the flags give.
func write(t *testing.T, ops fsync.Ops, path, data string, syncFile, renameFirst, syncDir bool) {
	t.Helper()
	f, err := os.CreateTemp(filepath.Dir(path), ".x-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
	if renameFirst {
		// Windows won't rename an open file, so the file is renamed closed
		// and synced through a handle opened at its new name.
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(f.Name(), path); err != nil {
			t.Fatal(err)
		}
		if f, err = os.OpenFile(path, os.O_WRONLY, 0); err != nil { //nolint:gosec // the test's own temp dir
			t.Fatal(err)
		}
	}
	if syncFile {
		_ = ops.SyncFile(f)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if !renameFirst {
		if err := os.Rename(f.Name(), path); err != nil {
			t.Fatal(err)
		}
	}
	if syncDir {
		_ = ops.SyncDir(filepath.Dir(path))
	}
}

func TestWatch(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		data                           string
		syncFile, renameFirst, syncDir bool
		failures                       int
	}{
		{"in order", "data", true, false, true, 0},
		{"no fsyncs", "data", false, false, false, 1},
		{"no directory sync", "data", true, false, false, 1},
		{"the file synced after the rename", "data", true, true, true, 1},
		{"an empty file synced", "", true, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "record.json")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			tb := &failures{TB: t}
			r, ops := Watch(tb, path)
			write(t, ops, path, tc.data, tc.syncFile, tc.renameFirst, tc.syncDir)
			r.Check()
			if len(tb.got) != tc.failures {
				t.Errorf("reported %q, want %d failures", tb.got, tc.failures)
			}
		})
	}
}
