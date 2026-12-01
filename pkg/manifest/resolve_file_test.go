package manifest

import (
	"strings"
	"testing"
)

// TestResolveFile pins the exported form of restore --file's matching, which
// download --files uses (#1250).
func TestResolveFile(t *testing.T) {
	m := &Manifest{Files: []FileEntry{
		{Path: "/home/me/proj/data/a.txt"},
		{Path: "/home/me/proj/other/a.txt"},
		{Path: "/home/me/proj/sub/key.pem"},
	}}
	se := NewSelectiveExtractor(m, nil, 0)
	tests := []struct {
		target, want, wantErr string
	}{
		{target: "/home/me/proj/sub/key.pem", want: "/home/me/proj/sub/key.pem"},
		{target: "sub/key.pem", want: "/home/me/proj/sub/key.pem"},
		{target: "key.pem", want: "/home/me/proj/sub/key.pem"},
		{target: "data/a.txt", want: "/home/me/proj/data/a.txt"},
		{target: "a.txt", wantErr: "matches 2 files"},
		{target: "nope.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			e, err := se.ResolveFile(tt.target)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.want == "" && e != nil:
				t.Fatalf("got %q, want no match", e.Path)
			case tt.want != "" && (e == nil || e.Path != tt.want):
				t.Fatalf("got %v, want %q", e, tt.want)
			}
		})
	}
}
