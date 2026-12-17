package staging

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// randomBytes is n bytes of seed's ChaCha8 stream, which reads as random
// data does, and as a compressed archive does.
func randomBytes(n int, seed byte) []byte {
	data := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(data)
	return data
}

// TestPredictBoundaries_AnalysesRandomDataQuickly pins #2498. StageChunks
// analyses up to 10 MiB of each part before it is staged, and
// detectRepetitivePatterns tried each pattern length from 16 to 256 bytes at
// each offset of a 16 KiB window: about 3.9M comparisons a window. Data with
// no repeats, which a compressed archive is, never took its early exit, so a
// 16 MiB part took 9 s, and a staging upload of a .tar.zst ran at about
// 1.6 MiB/s at best. It takes a fraction of a second now.
func TestPredictBoundaries_AnalysesRandomDataQuickly(t *testing.T) {
	if raceDetector {
		t.Skip("the race detector slows the analysis too much to time it")
	}
	data := randomBytes(16<<20, 1)
	cbp := NewChunkBoundaryPredictor(DefaultStagingConfig())
	start := time.Now()
	_, err := cbp.PredictBoundaries(bytes.NewReader(data), "binary", int64(len(data)))
	require.NoError(t, err)
	// It took 7.8-11.8 s; it takes about 0.1 s, and 0.8 s under
	// -covermode=atomic, as CI's -short lane and the pre-commit hook run it
	// (#2528's review): 5 s leaves room for a loaded runner.
	assert.Less(t, time.Since(start), 5*time.Second, "the analysis of a 16 MiB random part")
}

// exhaustiveRepetitivePatterns is detectRepetitivePatterns as it was before
// #2498: each pattern length at each offset. The faster search must find
// what it found, less what #2494 drops (distinctRepeats2494).
func exhaustiveRepetitivePatterns(data []byte, offset int64) []ContentPattern {
	patterns := make([]ContentPattern, 0)
	minPatternLength := 16
	minRepetitions := 3

	for patternLen := minPatternLength; patternLen <= 256 && patternLen < len(data)/minRepetitions; patternLen++ {
		for start := 0; start <= len(data)-patternLen*minRepetitions; start++ {
			pattern := data[start : start+patternLen]
			repetitions := 1

			pos := start + patternLen
			for pos+patternLen <= len(data) {
				if bytes.Equal(data[pos:pos+patternLen], pattern) {
					repetitions++
					pos += patternLen
				} else {
					break
				}
			}

			if repetitions >= minRepetitions {
				totalLength := int64(repetitions * patternLen)
				patterns = append(patterns, ContentPattern{
					Type:            PatternRepetitive,
					Offset:          offset + int64(start),
					Length:          totalLength,
					Frequency:       float64(repetitions),
					Compressibility: 0.95,
				})
				start = pos - 1
			}
		}
	}
	return patterns
}

// distinctRepeats2494 is patterns, found in the order the search finds
// them, less each whose bytes are all in one kept before it, and at most
// maxRepeatsPerWindow: what #2494 keeps.
func distinctRepeats2494(patterns []ContentPattern) []ContentPattern {
	kept := make([]ContentPattern, 0)
	for _, p := range patterns {
		if len(kept) == maxRepeatsPerWindow {
			break
		}
		if !withinAny(kept, p) {
			kept = append(kept, p)
		}
	}
	return kept
}

// TestDetectRepetitivePatterns_FindsWhatTheExhaustiveSearchFound pins that
// #2498's faster search changes no result: on random data, on repeats of
// each length the search looks for and either side of it, on repeats set in
// random data, on runs of one byte, and on windows too short to hold three
// repeats.
func TestDetectRepetitivePatterns_FindsWhatTheExhaustiveSearchFound(t *testing.T) {
	// The exhaustive search is slow, about 30 s under -race for 16 KiB
	// windows, so these are 4 KiB, which holds three repeats of each length
	// searched for, and one is 16 KiB without -race.
	window := 4 << 10
	repeat := func(unit []byte, n int) []byte { return bytes.Repeat(unit, n/len(unit)+1)[:n] }
	cases := map[string][]byte{
		"random":        randomBytes(window, 2),
		"empty":         nil,
		"too short":     randomBytes(47, 3),
		"zeros":         make([]byte, window),
		"a last window": randomBytes(5000, 4),
		"text":          repeat([]byte("the quick brown fox jumps over the lazy dog, "), window),
		"three of 16":   append(repeat(randomBytes(16, 5), 48), randomBytes(3, 7)...), // 51 bytes: 16 is searched for
		"two of 16":     append(repeat(randomBytes(16, 6), 32), randomBytes(19, 8)...),
	}
	for _, period := range []int{1, 7, 15, 16, 17, 31, 32, 100, 255, 256, 257, 300} {
		cases["period "+itoa(period)] = repeat(randomBytes(period, byte(period)), window)
	}
	// Repeats set in random data, at offsets on and off the probes, of
	// lengths around three times the period.
	r := rand.New(rand.NewPCG(2498, 1))
	for i := range 24 {
		data := randomBytes(window, byte(100+i))
		for range 1 + r.IntN(4) {
			period := 16 + r.IntN(260)
			n := period*(2+r.IntN(3)) + r.IntN(period)
			at := r.IntN(window - n)
			copy(data[at:], repeat(randomBytes(period, byte(i)), n))
		}
		cases["mixed "+itoa(i)] = data
	}
	// Runs of just three copies, each a byte further along than the last,
	// so that one starts at each offset from a probe; and runs a byte short
	// of three copies, each followed closely by one of three.
	for _, period := range []int{16, 23} {
		exact := randomBytes(8<<10, byte(200+period))
		for at, i := 100, 0; at+3*period <= len(exact); at, i = at+4*period+1, i+1 {
			copy(exact[at:], repeat(randomBytes(period, byte(i)), 3*period))
		}
		cases["three of "+itoa(period)+", at each offset"] = exact
		pairs := randomBytes(8<<10, byte(220+period))
		for at, gap := 100, 1; at+7*period+gap <= len(pairs); at, gap = at+7*period+gap+50, gap%(2*period)+1 {
			copy(pairs[at:], repeat(randomBytes(period, byte(gap)), 3*period-1))
			copy(pairs[at+3*period-1+gap:], repeat(randomBytes(period, byte(100+gap)), 3*period))
		}
		cases["a byte short of three of "+itoa(period)+", then three"] = pairs
	}
	if !raceDetector {
		cases["random, a whole window"] = randomBytes(16<<10, 14)
	}
	// A window whose repeats are a byte short of three, either side.
	short := randomBytes(window, 9)
	copy(short[500:], repeat(randomBytes(40, 10), 3*40-1))
	copy(short[2500:], repeat(randomBytes(40, 11), 3*40))
	cases["a byte short"] = short

	// #2528's review, N3: random windows, on small alphabets, with runs set
	// in them. A search that went on a byte too far after a run too short,
	// missing one that starts just past it, passed every case above.
	windows := 300
	if raceDetector {
		windows = 100
	}
	for i, data := range differentialWindows2498(windows, 2<<10) {
		cases["differential "+itoa(i)] = data
	}

	cpd := NewContentPatternDetector()
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			want := distinctRepeats2494(exhaustiveRepetitivePatterns(data, 4096))
			assert.Equal(t, want, cpd.detectRepetitivePatterns(data, 4096))
		})
	}
}

// differentialWindows2498 is n windows of up to most bytes, each on an
// alphabet of 1 to 256 symbols, with up to five runs set in it: of periods
// from 1 to 300, of two to five copies and part of one more, some a byte
// short, at the window's start, at its end, or anywhere. A third have a byte
// changed after.
func differentialWindows2498(n, most int) [][]byte {
	r := rand.New(rand.NewPCG(2528, 3))
	alphabets := []int{1, 2, 3, 4, 16, 256}
	windows := make([][]byte, n)
	for w := range windows {
		size := r.IntN(most + 1)
		symbols := alphabets[r.IntN(len(alphabets))]
		symbol := func() byte { return byte(r.IntN(symbols)) }
		data := make([]byte, size)
		for i := range data {
			data[i] = symbol()
		}
		for range r.IntN(6) {
			period := 1 + r.IntN(300)
			length := period*(2+r.IntN(4)) + r.IntN(period)
			if r.IntN(4) == 0 {
				length-- // a byte short
			}
			if length <= 0 || length > size {
				continue
			}
			at := r.IntN(size - length + 1)
			switch r.IntN(3) {
			case 0:
				at = 0
			case 1:
				at = size - length
			}
			unit := make([]byte, period)
			for i := range unit {
				unit[i] = symbol()
			}
			for i := range length {
				data[at+i] = unit[i%period]
			}
		}
		if size > 0 && r.IntN(3) == 0 {
			data[r.IntN(size)] ^= byte(1 + r.IntN(255))
		}
		windows[w] = data
	}
	return windows
}

// itoa is n in decimal.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// gatedReader returns nothing until open is closed, and then reads r.
type gatedReader struct {
	open chan struct{}
	r    io.Reader
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.open
	return g.r.Read(p)
}

// TestStageChunks_HonoursEnableContentAnalysis pins the second half of
// #2498. StagingConfig.EnableContentAnalysis was never read, so StageChunks
// analysed each part, reading its first 10 MiB or so before it returned,
// whatever the caller set. With it off, StageChunks doesn't read the part:
// the staging worker reads all of it, and stages it.
func TestStageChunks_HonoursEnableContentAnalysis(t *testing.T) {
	config := DefaultStagingConfig()
	config.EnableContentAnalysis = false
	ps := newTestStager(t, context.Background(), config)
	require.NoError(t, ps.Start())
	t.Cleanup(func() { _ = ps.Stop() })

	data := randomBytes(1<<20, 12)
	part := &gatedReader{open: make(chan struct{}), r: bytes.NewReader(data)}
	t.Cleanup(func() {
		select {
		case <-part.open:
		default:
			close(part.open)
		}
	})
	const stream = "archives/d.tar.zst-part-1"
	staged := make(chan error, 1)
	returned := make(chan error, 1)
	go func() {
		returned <- ps.StageChunks(&StagingRequest{
			StreamID:     stream,
			Reader:       part,
			ExpectedSize: int64(len(data)),
			ContentType:  "binary",
			Callback:     func(_ *StagedChunk, err error) { staged <- err },
		})
	}()
	select {
	case err := <-returned:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("StageChunks read the part, to analyse it")
	}

	close(part.open)
	select {
	case err := <-staged:
		require.NoError(t, err, "the part is staged")
	case <-time.After(time.Minute):
		t.Fatal("the part wasn't staged")
	}
	got, err := ps.GetStagedChunk(stream)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, got.Data), "the staged chunk holds each byte of the part")
}

// BenchmarkPredictBoundaries is the analysis of a 16 MiB part, random as a
// compressed archive is, and patterned (#2498).
func BenchmarkPredictBoundaries(b *testing.B) {
	patterned := make([]byte, 16<<20)
	for i := range patterned {
		patterned[i] = byte(1 + (i>>12)%251)
	}
	for _, bc := range []struct {
		name string
		data []byte
	}{
		{"random", randomBytes(16<<20, 13)},
		{"patterned", patterned},
	} {
		b.Run(bc.name, func(b *testing.B) {
			cbp := NewChunkBoundaryPredictor(DefaultStagingConfig())
			b.SetBytes(int64(len(bc.data)))
			for b.Loop() {
				if _, err := cbp.PredictBoundaries(bytes.NewReader(bc.data), "binary", int64(len(bc.data))); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
