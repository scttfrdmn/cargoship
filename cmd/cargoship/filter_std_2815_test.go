package main

import (
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// TestFilterStd_FiltersStderrAlwaysAndStdoutOnATerminal pins main's half of
// #2815's second change: what a command prints to termsafe.Stderr is
// escaped always, and what it prints to termsafe.Stdout only when stdout is
// a terminal, as the root's writers are. Undone, both are the files again.
func TestFilterStd_FiltersStderrAlwaysAndStdoutOnATerminal(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal %v", terminal), func(t *testing.T) {
			outR, outW, err := os.Pipe()
			require.NoError(t, err)
			errR, errW, err := os.Pipe()
			require.NoError(t, err)
			origOut, origErr := os.Stdout, os.Stderr
			os.Stdout, os.Stderr = outW, errW
			func() {
				defer func() { os.Stdout, os.Stderr = origOut, origErr }()
				undo := filterStd(terminal)
				_, _ = fmt.Fprint(termsafe.Stdout(), "a\x1b[2J\n")
				_, _ = fmt.Fprint(termsafe.Stderr(), "b\x1b[2J\n")
				undo()
				assert.Same(t, outW, termsafe.Stdout(), "undone, stdout is the file")
				assert.Same(t, errW, termsafe.Stderr(), "undone, stderr is the file")
			}()
			require.NoError(t, outW.Close())
			require.NoError(t, errW.Close())
			stdout, err := io.ReadAll(outR)
			require.NoError(t, err)
			stderr, err := io.ReadAll(errR)
			require.NoError(t, err)

			if terminal {
				assert.Equal(t, `a\x1b[2J`+"\n", string(stdout), "a terminal's stdout is escaped")
			} else {
				assert.Equal(t, "a\x1b[2J\n", string(stdout), "piped, stdout is written as it is")
			}
			assert.Equal(t, `b\x1b[2J`+"\n", string(stderr), "stderr is always escaped")
		})
	}
}
