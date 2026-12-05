package fleet

import (
	"context"
	"errors"
	"testing"
)

func TestWriterIDFromPrefix(t *testing.T) {
	tests := []struct {
		prefix string
		want   string
		ok     bool
	}{
		{"writers/w1", "w1", true},
		{"/writers/w1/", "w1", true},
		{"nas/writers/lab-nas-1", "lab-nas-1", true},
		{"writers", "", false},
		{"w1", "", false},
		{"nas/backups", "", false},
		{"writers/w1/sub", "", false},
		{"", "", false},
	}
	for _, tc := range tests {
		got, ok := WriterIDFromPrefix(tc.prefix)
		if got != tc.want || ok != tc.ok {
			t.Errorf("WriterIDFromPrefix(%q) = %q, %v; want %q, %v", tc.prefix, got, ok, tc.want, tc.ok)
		}
	}
}

// TestReadWriterStatus: delete reads one writer's heartbeat (#1561). The
// writer is the one the key names (#1423); a missing heartbeat is not an
// error; one that can't be read is.
func TestReadWriterStatus(t *testing.T) {
	ctx := context.Background()
	api := &fakeReadAPI{objects: map[string][]byte{
		"nas/writers/a/status.json": mustJSON(t, WriterStatus{WriterID: "someone-else", Hostname: "a.local",
			Sources: []SourceStatus{{Path: "/data", OK: true, HeadUploadID: "u1"}}}),
	}, getErrs: map[string]error{"nas/writers/denied/status.json": errors.New("AccessDenied")}}

	st, found, err := ReadWriterStatus(ctx, api, "b", "nas/writers/a/")
	if err != nil || !found {
		t.Fatalf("ReadWriterStatus = %v, %v; want the heartbeat", found, err)
	}
	if st.WriterID != "a" {
		t.Errorf("WriterID = %q, want the key's %q", st.WriterID, "a")
	}
	if st.StoredAt.IsZero() {
		t.Error("StoredAt not set from LastModified")
	}
	if len(st.Sources) != 1 || st.Sources[0].HeadUploadID != "u1" {
		t.Errorf("sources = %+v", st.Sources)
	}

	if _, found, err := ReadWriterStatus(ctx, api, "b", "nas/writers/missing"); err != nil || found {
		t.Errorf("missing heartbeat: found=%v err=%v, want neither", found, err)
	}
	if _, _, err := ReadWriterStatus(ctx, api, "b", "nas/writers/denied"); err == nil {
		t.Error("an unreadable heartbeat must be an error")
	}
}
