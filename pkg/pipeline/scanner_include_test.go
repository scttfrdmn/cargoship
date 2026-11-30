package pipeline

import (
	"fmt"
	"path/filepath"
	"testing"
)

// newIncludeScanner builds a scanner stage rooted at root with the given include
// list.
func newIncludeScanner(t testing.TB, root string, include []string) *ScannerStage {
	t.Helper()
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1, IncludeOnlyFiles: include}, make(chan *Job, 1), nil)
	if err != nil {
		t.Fatalf("NewScannerStage: %v", err)
	}
	return s
}

// TestShouldInclude_Matches pins the include filter's semantics: an empty list
// includes everything, and a non-empty one includes exactly the listed relative
// paths.
func TestShouldInclude_Matches(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name    string
		include []string
		rel     string
		want    bool
	}{
		{"no filter includes all", nil, "anything.txt", true},
		{"empty filter includes all", []string{}, "anything.txt", true},
		{"listed file", []string{"a.txt", filepath.Join("sub", "b.txt")}, "a.txt", true},
		{"listed nested file", []string{"a.txt", filepath.Join("sub", "b.txt")}, filepath.Join("sub", "b.txt"), true},
		{"unlisted file", []string{"a.txt"}, "c.txt", false},
		{"basename of a nested entry is not a match", []string{filepath.Join("sub", "b.txt")}, "b.txt", false},
		{"duplicate entries", []string{"a.txt", "a.txt"}, "a.txt", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newIncludeScanner(t, root, tt.include)
			if got := s.shouldInclude(filepath.Join(root, tt.rel), root); got != tt.want {
				t.Errorf("shouldInclude(%q) = %v, want %v", tt.rel, got, tt.want)
			}
		})
	}
}

// TestShouldInclude_SetBuiltOnce is the #1013 regression. shouldInclude used to
// scan IncludeOnlyFiles linearly for every walked file, so a first sync (which
// lists every file) was quadratic: about 4 hours of walking at 1M files. The
// stage now builds a set once, at construction, and the walk only looks names up
// in it. Changing the slice afterwards therefore can't change a decision; before
// the fix it did, because every call re-read the slice.
func TestShouldInclude_SetBuiltOnce(t *testing.T) {
	root := t.TempDir()
	include := []string{"a.txt", "b.txt"}
	s := newIncludeScanner(t, root, include)

	// Rewrite the caller's slice in place and then truncate the config's view of it.
	include[0] = "rewritten.txt"
	s.config.IncludeOnlyFiles = s.config.IncludeOnlyFiles[:0]

	if !s.shouldInclude(filepath.Join(root, "a.txt"), root) {
		t.Errorf("a.txt excluded: the filter re-read IncludeOnlyFiles instead of the set built at construction")
	}
	if s.shouldInclude(filepath.Join(root, "unlisted.txt"), root) {
		t.Errorf("unlisted.txt included: the filter re-read IncludeOnlyFiles instead of the set built at construction")
	}
}

// BenchmarkShouldInclude measures one lookup against include lists of growing
// size. With the set its ns/op is flat; with the old linear scan it grew with the
// list, which made a walk of n files cost O(n²) (#1013).
func BenchmarkShouldInclude(b *testing.B) {
	root := b.TempDir()
	for _, n := range []int{1_000, 10_000, 100_000} {
		include := make([]string, n)
		for i := range include {
			include[i] = fmt.Sprintf("cargoship-bench-%07d.dat", i)
		}
		s := newIncludeScanner(b, root, include)
		// The last entry is the worst case for a linear scan.
		path := filepath.Join(root, include[n-1])
		b.Run(fmt.Sprintf("list=%d", n), func(b *testing.B) {
			for b.Loop() {
				if !s.shouldInclude(path, root) {
					b.Fatal("listed file excluded")
				}
			}
		})
	}
}
