package staging

import (
	"bytes"
	"crypto/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDetectPatterns_TellsWindowsThatBeginAlikeApart pins #2535: the
// patterns found in a window were cached by an MD5 of its first KiB, so a
// window that began as a cached one did was given that one's patterns. Each
// window has its own, as a detector that cached none finds; and a window
// seen before, at another offset, has its patterns there.
func TestDetectPatterns_TellsWindowsThatBeginAlikeApart(t *testing.T) {
	repeating := bytes.Repeat([]byte("0123456789abcdef"), (4<<10)/16)
	random := slices.Clone(repeating)
	_, err := rand.Read(random[1<<10:])
	require.NoError(t, err)
	windows := []struct {
		name string
		data []byte
	}{
		{"a repeating window", repeating},
		{"one that begins as it does", random},
		{"its first 2 KiB", repeating[:2<<10]},
		{"its first KiB, and a byte more", repeating[:1<<10+1]},
	}

	cpd := NewContentPatternDetector()
	for _, w := range windows {
		want := NewContentPatternDetector().DetectPatterns(w.data, 7)
		assert.Equal(t, want, cpd.DetectPatterns(w.data, 7), "%s has its own patterns", w.name)
	}
	require.NotEqual(t, NewContentPatternDetector().DetectPatterns(repeating, 7),
		NewContentPatternDetector().DetectPatterns(random, 7), "the two windows have different patterns")
	for _, w := range windows {
		want := NewContentPatternDetector().DetectPatterns(w.data, 1<<20)
		assert.Equal(t, want, cpd.DetectPatterns(w.data, 1<<20), "%s, seen before, has its patterns at the new offset", w.name)
	}
}
