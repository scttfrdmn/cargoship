package staging

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exactShingles2494 is the set of data's shingles as they were before
// #2494: the djb2 hash of each window of w bytes.
func exactShingles2494(data []byte, w int) map[uint64]bool {
	shingles := map[uint64]bool{}
	for i := 0; i+w <= len(data); i++ {
		var h uint64 = 5381
		for _, b := range data[i : i+w] {
			h = h*33 + uint64(b)
		}
		shingles[h] = true
	}
	return shingles
}

// exactJaccard2494 is the Jaccard similarity of two sets of shingles, as it
// was before #2494.
func exactJaccard2494(a, b map[uint64]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	both := 0
	for h := range b {
		if a[h] {
			both++
		}
	}
	return float64(both) / float64(len(a)+len(b)-both)
}

// TestNewShingleSketch_HoldsTheLeastShingles pins that the sketch rolls the
// shingles' hashes as djb2 hashed each window: it holds the 256 least of
// them, mixed, or all of them, and says which.
func TestNewShingleSketch_HoldsTheLeastShingles(t *testing.T) {
	for _, tt := range []struct {
		name   string
		data   []byte
		window int
	}{
		{"a few shingles", []byte("The quick brown fox jumps over the lazy dog and runs through the meadow"), 8},
		{"many", randomBytes(4096, 31), 16},
		{"repeats", []byte("abababababababababababababababababababab"), 4},
		{"one window", []byte("abcdefghijklmnop"), 16},
		{"a window of one", randomBytes(1000, 32), 1},
		{"one more, past the 256 least", oneMore2494(t), 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var want []uint64
			for h := range exactShingles2494(tt.data, tt.window) {
				want = append(want, mix64(h))
			}
			slices.Sort(want)
			complete := len(want) <= sketchSize
			want = want[:min(len(want), sketchSize)]

			got := newShingleSketch(tt.data, tt.window)
			assert.Equal(t, want, got.hashes)
			assert.Equal(t, complete, got.complete)
		})
	}
}

// TestShingleSketch_IsTheSimilarityTheShinglesHad pins that the sketch's
// similarity is the exact Jaccard similarity of the shingles, as it was,
// when each chunk has 256 distinct shingles or fewer, and is within 0.1 of
// it otherwise: its standard error is under 0.032.
func TestShingleSketch_IsTheSimilarityTheShinglesHad(t *testing.T) {
	r := rand.New(rand.NewPCG(2494, 1))
	mutate := func(data []byte, share float64) []byte {
		out := slices.Clone(data)
		for i := range out {
			if r.Float64() < share {
				out[i] = byte(r.IntN(256))
			}
		}
		return out
	}
	text := []byte("The quick brown fox jumps over the lazy dog and runs through the meadow")
	big := randomBytes(64<<10, 33)
	// 200 shingles each, 100 shared: each sketch holds all its chunk's, but
	// 300 together, over a sketch's 256.
	few := randomBytes(215, 37)
	fewer := append(slices.Clone(few[:115]), randomBytes(100, 38)...)
	for _, tt := range []struct {
		name  string
		a, b  []byte
		exact bool
	}{
		{"short texts", text, []byte("The quick brown fox jumps over the lazy cat and runs through the meadow"), true},
		{"a short text and itself", text, text, true},
		{"too short for a window", []byte("abc"), []byte("abd"), true},
		{"300 shingles together", few, fewer, true},
		{"identical", big, big, false},
		{"0.1% changed", big, mutate(big, 0.001), false},
		{"1% changed", big, mutate(big, 0.01), false},
		{"5% changed", big, mutate(big, 0.05), false},
		{"unrelated", big, randomBytes(64<<10, 34), false},
		{"shifted", big, append([]byte("inserted"), big[:len(big)-8]...), false},
		{"half shared", big, append(slices.Clone(big[:32<<10]), randomBytes(32<<10, 35)...), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := exactJaccard2494(exactShingles2494(tt.a, 16), exactShingles2494(tt.b, 16))
			got := newShingleSketch(tt.a, 16).similarity(newShingleSketch(tt.b, 16))
			if tt.exact {
				assert.InDelta(t, want, got, 1e-12)
				return
			}
			assert.InDelta(t, want, got, 0.1)
		})
	}
}

// TestAnalyzeChunk_FindsASimilarPart pins that the sketch finds a part alike
// as the per-byte comparison did, and estimates its delta from the
// similarity, with no copy of the part it is alike.
func TestAnalyzeChunk_FindsASimilarPart(t *testing.T) {
	r := rand.New(rand.NewPCG(2494, 2))
	base := randomBytes(256<<10, 36)
	alike := slices.Clone(base)
	for i := range alike {
		if r.Float64() < 0.001 {
			alike[i] = byte(r.IntN(256))
		}
	}
	cd := NewChunkDeduplicator(nil)
	require.Equal(t, ActionStore, cd.AnalyzeChunk(base, "binary").RecommendedAction)
	result := cd.AnalyzeChunk(alike, "binary")

	exact := exactJaccard2494(exactShingles2494(base, 16), exactShingles2494(alike, 16))
	require.True(t, result.IsSemanticDuplicate, "a similarity of %.3f", result.SimilarityScore)
	assert.InDelta(t, 1.1*exact, result.SimilarityScore, 0.11, "with the content type's bonus")
	assert.Equal(t, ActionDeltaCompress, result.RecommendedAction)
	// The delta is of the bytes not alike, about 3% of them: the bonus,
	// which takes the score over 1, isn't in it.
	assert.InDelta(t, estimateDeltaSize(len(alike), exact), result.DeltaSize, 0.1*float64(len(alike)))
	assert.Greater(t, result.DeltaSize, int64(64))
	assert.Equal(t, int64(len(alike))-result.DeltaSize, result.BytesSaved)
}

// TestMix64_IsSplitMix64sFinalizer pins the sketch's mixing: SplitMix64's
// first output from a seed of 0 is its finalizer of the golden gamma.
func TestMix64_IsSplitMix64sFinalizer(t *testing.T) {
	assert.Equal(t, uint64(0xe220a8397b1dcdaf), mix64(0x9e3779b97f4a7c15))
	assert.Equal(t, uint64(0x5692161d100b05e5), mix64(1))
	assert.Equal(t, uint64(0), mix64(0))
}

// oneMore2494 is data whose windows of 2 bytes are 256 distinct ones, then
// one more, whose hash is over theirs: a sketch that never drops a hash
// still doesn't hold them all.
func oneMore2494(t *testing.T) []byte {
	t.Helper()
	hash := func(x, y byte) uint64 { return mix64((5381*33+uint64(x))*33 + uint64(y)) }
	data := []byte{0}
	seen := map[[2]byte]bool{}
	for next := byte(0); len(seen) < sketchSize; next++ {
		w := [2]byte{data[len(data)-1], next}
		if !seen[w] {
			seen[w] = true
			data = append(data, next)
		}
	}
	var most uint64
	for w := range seen {
		most = max(most, hash(w[0], w[1]))
	}
	for x := range 256 {
		w := [2]byte{data[len(data)-1], byte(x)}
		if !seen[w] && hash(w[0], w[1]) > most {
			return append(data, byte(x))
		}
	}
	t.Fatal("no window to add")
	return nil
}

// TestAnalyzeChunk_ComparesWithTheLastStored pins which stored chunks a
// chunk is compared with, past the cap of 64: those stored last, which a
// part of an upload is most likely to be alike.
func TestAnalyzeChunk_ComparesWithTheLastStored(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	var last []byte
	for i := range 100 {
		last = randomBytes(2<<10, byte(40+i))
		cd.AnalyzeChunk(last, "binary")
	}
	alike := slices.Clone(last)
	alike[100] ^= 0xff
	result := cd.AnalyzeChunk(alike, "binary")
	assert.True(t, result.IsSemanticDuplicate, "the chunk stored last, but for a byte")
	assert.Equal(t, cd.computeStrongHash(last), result.ExistingHash)
}

// TestAnalyzeChunk_OfTwoAsSimilarTakesTheFirstStored pins that the order of
// the comparisons is as it was: of two stored chunks exactly as similar,
// the first stored is taken. b and c are a with their first 20 bytes
// changed, so c is as alike a as b.
func TestAnalyzeChunk_OfTwoAsSimilarTakesTheFirstStored(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.ChunkSizeThreshold = 100 // a chunk of 200 bytes, whose 185 shingles a sketch holds
	cd := NewChunkDeduplicator(config)
	a := randomBytes(200, 50)
	b := append(randomBytes(20, 51), a[20:]...)
	c := append(randomBytes(20, 52), a[20:]...)
	require.Equal(t, ActionStore, cd.AnalyzeChunk(a, "binary").RecommendedAction)
	require.Equal(t, cd.computeStrongHash(a), cd.AnalyzeChunk(b, "binary").ExistingHash)

	result := cd.AnalyzeChunk(c, "binary")
	require.True(t, result.IsSemanticDuplicate)
	assert.Equal(t, cd.computeStrongHash(a), result.ExistingHash, "a, not b")
}
