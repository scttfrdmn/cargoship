package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// gzipped2812 returns text gzip-compressed, a file whose first bytes are
// the GZIP signature.
func gzipped2812(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, err := w.Write([]byte(text))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}

// plain2812 returns compressible text that matches no signature.
func plain2812(i int) []byte {
	return bytes.Repeat([]byte(fmt.Sprintf("cargoship-test 2812 line of file %d\n", i)), 512)
}

// TestShouldCompress_JudgesEachFilesContent pins #2812: ShouldCompress
// cached its magic-byte verdict by extension, so the first file of an
// extension whose content it reads (.dat, .bin, .tmp, or one it doesn't
// know) decided every other's. A .dat starting with the GZIP signature
// turned compression off for the plain .dat files after it, and a plain one
// turned it on for the gzipped ones. Each of an extension's first 8 is
// judged on its content now, then their majority decides the rest, which
// aren't opened (the #2812 review, round 1); a tie is compressible. A
// verdict from the extension alone is still the extension's, and opens
// nothing.
func TestShouldCompress_JudgesEachFilesContent(t *testing.T) {
	const gz, plain = "gz", "plain"
	repeat := func(kind string, n int) []string { return slices.Repeat([]string{kind}, n) }
	tests := []struct {
		name   string
		ext    string
		files  []string
		want   []bool
		opened int
	}{
		{name: "a gzipped .dat first, then plain", ext: ".dat",
			files: []string{gz, plain, plain}, want: []bool{false, true, true}, opened: 3},
		{name: "a plain .dat first, then gzipped", ext: ".dat",
			files: []string{plain, gz, gz}, want: []bool{true, false, false}, opened: 3},
		{name: "a gzipped .bin first, then plain", ext: ".bin",
			files: []string{gz, plain}, want: []bool{false, true}, opened: 2},
		{name: "an unknown extension, plain first", ext: ".xyz",
			files: []string{plain, gz}, want: []bool{true, false}, opened: 2},
		{name: "the 9th onward takes the first 8's majority", ext: ".dat",
			files:  slices.Concat([]string{gz, plain, gz, gz, plain, gz, gz, gz}, repeat(plain, 3)),
			want:   slices.Concat([]bool{false, true, false, false, true, false, false, false}, slices.Repeat([]bool{false}, 3)),
			opened: 8},
		{name: "a tie is compressible", ext: ".dat",
			files: slices.Concat(repeat(gz, 4), repeat(plain, 4), repeat(gz, 2)),
			want:  slices.Concat(slices.Repeat([]bool{false}, 4), slices.Repeat([]bool{true}, 6)), opened: 8},
		{name: "a minority of headers doesn't flip it", ext: ".bin",
			files:  slices.Concat([]string{gz, plain, plain, gz, plain, plain, gz, plain}, repeat(gz, 3)),
			want:   slices.Concat([]bool{false, true, true, false, true, true, false, true}, slices.Repeat([]bool{true}, 3)),
			opened: 8},
		{name: ".txt is judged by its extension", ext: ".txt",
			files: []string{plain, gz}, want: []bool{true, true}, opened: 0},
		{name: ".gz is judged by its extension", ext: ".gz",
			files: []string{gz, plain}, want: []bool{false, false}, opened: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Len(t, tt.want, len(tt.files))
			dir := t.TempDir()
			d := NewCompressionDetector()
			opened := 0
			for i, kind := range tt.files {
				p := filepath.Join(dir, fmt.Sprintf("f%d%s", i, tt.ext))
				body := plain2812(i)
				if kind == gz {
					body = gzipped2812(t, string(body))
				}
				require.NoError(t, os.WriteFile(p, body, 0o600))
				got, reason := d.ShouldCompress(p, func() (*os.File, error) {
					opened++
					return openForTest(p)()
				})
				assert.Equal(t, tt.want[i], got, "file %d (%s): %s", i, kind, reason)
				if i >= 8 && tt.opened > 0 { // sampledPerExtension, which main hasn't: this runs there
					assert.Contains(t, reason, "sampled_majority:", "file %d", i)
				}
			}
			assert.Equal(t, tt.opened, opened, "files opened")
		})
	}
}

// TestArchiverStage_Process_OneGzipHeaderDoesNotDecideTheChunk pins #2812
// through the archiver: of five .dat files, the first starting with the
// GZIP signature, the chunk was stored uncompressed, as all five were
// counted already compressed. And of five whose first is plain and three
// gzipped, the chunk was compressed, as none was.
func TestArchiverStage_Process_OneGzipHeaderDoesNotDecideTheChunk(t *testing.T) {
	tests := []struct {
		name        string
		files       []string
		compression string
		pre         string
	}{
		{name: "gzipped first, four plain", files: []string{"gz", "plain", "plain", "plain", "plain"},
			compression: "zstd", pre: "1"},
		{name: "plain first, three gzipped", files: []string{"plain", "gz", "gz", "gz", "plain"},
			compression: "none", pre: "3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			var files []chunking.File
			var total int64
			for i, kind := range tt.files {
				body := plain2812(i)
				if kind == "gz" {
					body = gzipped2812(t, string(body))
				}
				p := filepath.Join(dir, fmt.Sprintf("file%d.dat", i))
				require.NoError(t, os.WriteFile(p, body, 0o600))
				files = append(files, chunking.File{Path: p, Size: int64(len(body))})
				total += int64(len(body))
			}
			input, output := make(chan *Job, 1), make(chan *Job, 1)
			stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, CompressionType: "zstd"}, input, output)
			require.NoError(t, err)
			defer func() { _ = stage.Stop() }()

			job := &Job{ID: 0, Chunk: chunking.Chunk{ID: 0, Files: files, TotalSize: total}}
			require.NoError(t, stage.Process(context.Background(), job))
			out := <-output
			require.NotNil(t, out.Archive)
			_ = out.Archive.Close()
			assert.Equal(t, tt.compression, out.Metadata["compression"])
			assert.Equal(t, tt.pre, out.Metadata["precompressed_files"])
		})
	}
}

// TestShouldCompress_TheProbeIsCachedAsInV054 pins what #2812 keeps of
// v0.54.0's cache for the #511 probe, within an extension's first 8 files:
// once a file of an extension whose magic bytes identify no format is
// judged compressible, no later file of it is probed, so a large
// incompressible one after a compressible one is compressed, a residual
// outside #2812; its magic bytes are still read. An incompressible verdict
// isn't cached: each such file is probed until one of the extension is
// judged compressible.
func TestShouldCompress_TheProbeIsCachedAsInV054(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, body []byte) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, body, 0o600))
		return p
	}
	random := func() []byte {
		buf := make([]byte, probeMinSize+1<<20)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, noMagicPrefix)
		return buf
	}
	d := NewCompressionDetector()
	steps := []struct {
		path   string
		should bool
		reason string
	}{
		{write("r1.xyz", random()), false, "incompressible_probe"},
		{write("r2.xyz", random()), false, "incompressible_probe"},
		{write("zeros.xyz", make([]byte, probeMinSize+1<<20)), true, "compressible"},
		{write("r3.xyz", random()), true, "compressible"}, // the residual: unprobed, as in v0.54.0
		{write("g.xyz", gzipped2812(t, string(plain2812(0)))), false, "already_compressed_magic:GZIP"},
	}
	for i, s := range steps {
		should, reason := d.ShouldCompress(s.path, openForTest(s.path))
		assert.Equal(t, s.should, should, "step %d (%s): %s", i, filepath.Base(s.path), reason)
		assert.Equal(t, s.reason, reason, "step %d (%s)", i, filepath.Base(s.path))
	}
}

// TestExtensionSample_DecidesOnceUnderConcurrency pins the #2812 review,
// round 1: an extension's verdict is given once, by the 8th file judged,
// however many are judged at once, as the archiver's workers judge them.
func TestExtensionSample_DecidesOnceUnderConcurrency(t *testing.T) {
	var e extensionSample
	verdicts := make(chan *compressionDecision, 64)
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			if v := e.add(i%4 != 0); v != nil {
				verdicts <- v
			}
		})
	}
	wg.Wait()
	close(verdicts)
	var got []*compressionDecision
	for v := range verdicts {
		got = append(got, v)
	}
	require.Len(t, got, 1)
	assert.Equal(t, sampledPerExtension, e.judged)
}

// TestShouldCompress_AnIncompressibleProbeIsNotSampled pins the #2812
// review, round 2: an incompressible probe verdict counted toward an
// extension's first 8, so eight large random .xyz files made
// sampled_majority:already_compressed the extension's verdict, and every
// .xyz after them, plain logs included, was stored raw unopened. v0.54.0
// never cached that verdict (#511): it is the file's own, and the next file
// of the extension is judged as v0.54.0 would judge it.
func TestShouldCompress_AnIncompressibleProbeIsNotSampled(t *testing.T) {
	dir := t.TempDir()
	buf := make([]byte, probeMinSize)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	copy(buf, noMagicPrefix)
	d := NewCompressionDetector()
	for i := range 8 {
		p := filepath.Join(dir, fmt.Sprintf("r%d.xyz", i))
		require.NoError(t, os.WriteFile(p, buf, 0o600))
		should, reason := d.ShouldCompress(p, openForTest(p))
		require.False(t, should, "file %d: %s", i, reason)
		require.Equal(t, "incompressible_probe", reason, "file %d", i)
	}
	p := filepath.Join(dir, "log.xyz")
	require.NoError(t, os.WriteFile(p, plain2812(0), 0o600))
	should, reason := d.ShouldCompress(p, openForTest(p))
	assert.True(t, should, reason)
	assert.Equal(t, "compressible", reason)
	_, decided := d.decisionCache.Load(".xyz")
	assert.False(t, decided, "the extension's sample hasn't closed")
}
