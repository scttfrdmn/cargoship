package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOlderThan_AcceptsDays pins #998: `resume clean` and `restore jobs clean`
// advertise --older-than 7d, but time.ParseDuration has no day unit, so the
// example in their own help failed.
func TestOlderThan_AcceptsDays(t *testing.T) {
	for _, args := range [][]string{
		{"resume", "clean", "--older-than", "7d"},
		{"restore", "jobs", "clean", "--older-than", "7d"},
		{"resume", "clean", "--older-than", "1d12h"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			freshHome(t) // nothing to clean, and nothing real is touched
			var out bytes.Buffer
			root := NewRootCmd(&out)
			root.SetArgs(args)
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			require.NoError(t, err, "the help's own example must parse; output:\n%s", out.String())
		})
	}
}

// TestOlderThan_RejectsGarbage: a bad --older-than is a usage error.
func TestOlderThan_RejectsGarbage(t *testing.T) {
	for _, args := range [][]string{
		{"resume", "clean", "--older-than", "seven days"},
		{"restore", "jobs", "clean", "--older-than", "7x"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			freshHome(t)
			var out bytes.Buffer
			root := NewRootCmd(&out)
			root.SetArgs(args)
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "7d", "the error should show the accepted forms")
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		})
	}
}

// freshHome points HOME (and USERPROFILE, which Windows reads) at an empty
// directory, so these commands find no state, jobs or config of the
// developer's.
func freshHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// TestConfigGenerate_HintDoesNotOverwrite pins #998: `config --generate`
// suggested `cargoship config --generate > ~/.cargoship.yaml`, which truncates
// an existing config before the example is written (the #891 class of loss).
func TestConfigGenerate_HintDoesNotOverwrite(t *testing.T) {
	freshHome(t)
	prev := configGenerate
	t.Cleanup(func() { configGenerate = prev })
	out := captureStdout(t, func() {
		root := NewRootCmd(&bytes.Buffer{})
		root.SetArgs([]string{"config", "--generate"})
		require.NoError(t, root.Execute())
	})
	assert.NotContains(t, out, "> ~/.cargoship.yaml", "the hint must not redirect onto the live config")
	assert.NotContains(t, out, "Save this to ~/.cargoship.yaml", "the hint must not tell users to replace their config")
	assert.Contains(t, out, "cargoship config --generate > cargoship-example.yaml")
	assert.Contains(t, out, "cargoship setup")
}
