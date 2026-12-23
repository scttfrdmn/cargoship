package termsafe

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// filtered maps each file Filter was given to the one Writer that writes
// to it. A file is the process's own, as os.Stdout and os.Stderr are, so
// the map is too: every print the CLI makes to a file goes through that
// file's Writer, wherever it is made, so its bytes stay in order and Flush
// writes what it holds.
var filtered sync.Map // *os.File -> *writer

// Filter makes Stdout, Stderr and Writer write f terminal-safe through one
// Writer, from now on. main gives it stderr, always, and stdout when stdout
// is a terminal (#2815), before anything is printed. undo makes them write
// to f as it is again, after Flush; it is for a test.
func Filter(f *os.File) (undo func()) {
	filtered.LoadOrStore(f, &writer{w: f})
	return func() {
		if w, ok := filtered.LoadAndDelete(f); ok {
			_ = Flush(w.(*writer))
		}
	}
}

// fileWriter is f's Writer when Filter was given f, and f otherwise.
func fileWriter(f *os.File) io.Writer {
	if w, ok := filtered.Load(f); ok {
		return w.(*writer)
	}
	return f
}

// Stdout is what the CLI writes its output to in place of os.Stdout:
// os.Stdout, as it is when Stdout is called, made terminal-safe when Filter
// was given it. A test or a command that points os.Stdout elsewhere, as
// --json points it at stderr for a run, so points Stdout there too. A print
// to os.Stdout itself is refused by scripts/ci/check-raw-output.sh.
func Stdout() io.Writer { return fileWriter(os.Stdout) }

// Stderr is Stdout's counterpart for os.Stderr, which main always filters.
func Stderr() io.Writer { return fileWriter(os.Stderr) }

// Print, Printf and Println write to Stdout as fmt.Print, fmt.Printf and
// fmt.Println write to os.Stdout, and as those are used, without an error to
// check: a write to stdout that fails has nowhere to be reported.
func Print(a ...any) { _, _ = fmt.Fprint(Stdout(), a...) }

// Printf writes to Stdout as fmt.Printf writes to os.Stdout (Print).
func Printf(format string, a ...any) { _, _ = fmt.Fprintf(Stdout(), format, a...) }

// Println writes to Stdout as fmt.Println writes to os.Stdout (Print).
func Println(a ...any) { _, _ = fmt.Fprintln(Stdout(), a...) }
