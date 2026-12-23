package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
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
// turned it on for the gzipped ones. A verdict from the extension alone is
// still the extension's.
func TestShouldCompress_JudgesEachFilesContent(t *testing.T) {
	tests := []struct {
		name  string
		files []string // "gz" or "plain"
		ext   string
		want  []bool
	}{
		{name: "a gzipped .dat first, then plain", ext: ".dat",
			files: []string{"gz", "plain", "plain"}, want: []bool{false, true, true}},
		{name: "a plain .dat first, then gzipped", ext: ".dat",
			files: []string{"plain", "gz", "gz"}, want: []bool{true, false, false}},
		{name: "a gzipped .bin first, then plain", ext: ".bin",
			files: []string{"gz", "plain"}, want: []bool{false, true}},
		{name: "an unknown extension, plain first", ext: ".xyz",
			files: []string{"plain", "gz"}, want: []bool{true, false}},
		{name: ".txt is judged by its extension", ext: ".txt",
			files: []string{"plain", "gz"}, want: []bool{true, true}},
		{name: ".gz is judged by its extension", ext: ".gz",
			files: []string{"gz", "plain"}, want: []bool{false, false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			d := NewCompressionDetector()
			for i, kind := range tt.files {
				p := filepath.Join(dir, fmt.Sprintf("f%d%s", i, tt.ext))
				body := plain2812(i)
				if kind == "gz" {
					body = gzipped2812(t, string(body))
				}
				require.NoError(t, os.WriteFile(p, body, 0o600))
				got, reason := d.ShouldCompress(p, openForTest(p))
				assert.Equal(t, tt.want[i], got, "file %d (%s): %s", i, kind, reason)
			}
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

// TestShouldCompress_AProbeThatPassesDecidesOnlyItsFile pins #2812 for the
// #511 probe: a large unknown-extension file the probe found compressible
// was cached by its extension, so a large incompressible one after it was
// compressed unprobed.
func TestShouldCompress_AProbeThatPassesDecidesOnlyItsFile(t *testing.T) {
	dir := t.TempDir()
	d := NewCompressionDetector()
	zeros := filepath.Join(dir, "zeros.xyz")
	require.NoError(t, os.WriteFile(zeros, make([]byte, probeMinSize+1<<20), 0o600))
	should, reason := d.ShouldCompress(zeros, openForTest(zeros))
	require.True(t, should, reason)

	random := filepath.Join(dir, "random.xyz")
	buf := make([]byte, probeMinSize+1<<20)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	copy(buf, noMagicPrefix)
	require.NoError(t, os.WriteFile(random, buf, 0o600))
	should, reason = d.ShouldCompress(random, openForTest(random))
	assert.False(t, should, reason)
	assert.Equal(t, "incompressible_probe", reason)
}
