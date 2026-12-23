package termsafe

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pipeAsStd points *std at a pipe for fn and returns what fn wrote to it.
func pipeAsStd(t *testing.T, std **os.File, fn func(w *os.File)) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	orig := *std
	*std = w
	func() {
		defer func() { *std = orig }()
		fn(w)
	}()
	require.NoError(t, w.Close())
	return <-done
}

// TestStd_IsTheFileUntilFiltered pins Stdout and Stderr (#2815): each is
// os.Stdout or os.Stderr as it is when called, written as it is, until
// Filter is given that file, and again after undo.
func TestStd_IsTheFileUntilFiltered(t *testing.T) {
	const evil = "a\x1b[2J\u202eb\n"
	const safe = `a\x1b[2J\u202eb` + "\n"
	for _, tc := range []struct {
		name string
		std  **os.File
		get  func() io.Writer
	}{{"stdout", &os.Stdout, Stdout}, {"stderr", &os.Stderr, Stderr}} {
		t.Run(tc.name, func(t *testing.T) {
			got := pipeAsStd(t, tc.std, func(w *os.File) {
				assert.Same(t, w, tc.get(), "an unfiltered file is returned as it is")
				_, _ = io.WriteString(tc.get(), evil)
				undo := Filter(w)
				assert.Same(t, tc.get(), Writer(w), "Writer gives a filtered file's one writer")
				assert.Same(t, w, Raw(tc.get()), "and Raw the file")
				_, _ = io.WriteString(tc.get(), evil)
				_, _ = tc.get().Write([]byte("\xe6"))
				undo()
				assert.Same(t, w, tc.get(), "undo stops filtering")
				_, _ = io.WriteString(tc.get(), evil)
			})
			assert.Equal(t, evil+safe+`\xe6`+evil, got, "undo flushes what the writer held")
		})
	}
}

// TestPrint_WritesAsFmtDoes pins Print, Printf and Println: they write to
// Stdout what fmt's do to os.Stdout.
func TestPrint_WritesAsFmtDoes(t *testing.T) {
	got := pipeAsStd(t, &os.Stdout, func(w *os.File) {
		Print("a", 1, "b")
		Printf("%s=%d\n", "n", 2)
		Println("c", 3)
		defer Filter(w)()
		Printf("%s\n", "\x1b[2J")
	})
	assert.Equal(t, "a1b"+"n=2\n"+"c 3\n"+`\x1b[2J`+"\n", got)
}
