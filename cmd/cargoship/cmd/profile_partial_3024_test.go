package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errDiskFull is the error failingFile's writes fail with.
var errDiskFull = errors.New("no space left on device")

// failingFile is a profile file whose writes fail once n bytes are in it,
// as a file on a disk that fills does.
type failingFile struct {
	*os.File
	n int
}

func (f *failingFile) Write(p []byte) (int, error) {
	if len(p) <= f.n {
		f.n -= len(p)
		return f.File.Write(p)
	}
	k, _ := f.File.Write(p[:f.n])
	f.n = 0
	return k, errDiskFull
}

// TestProfileCollect_APartialWriteFails_3024 pins #3024 review: a CPU
// profile or execution trace whose file failed partway, on a full disk say,
// was kept, cut short, and the command exited 0. pprof.StopCPUProfile and
// trace.Stop return nothing, and the runtime drops their write errors. The
// first write error is kept now, so the profile fails and its file is
// removed, as a heap profile's already did (WriteTo returns it).
func TestProfileCollect_APartialWriteFails_3024(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(io.Writer) error
	}{
		{"CPU profile", cpuProfileWrite(50 * time.Millisecond)},
		{"execution trace", executionTraceWrite(50 * time.Millisecond)},
		{"heap profile", pprof.WriteHeapProfile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "p.prof")
			f, err := os.Create(name)
			require.NoError(t, err)
			err = finishProfile(name, &failingFile{File: f, n: 8}, tc.write)
			if err != nil && strings.Contains(err.Error(), "failed to start") {
				t.Skipf("profiling is already on in this test process: %v", err)
			}
			require.Error(t, err, "a profile cut short by a failed write was taken for one")
			assert.ErrorIs(t, err, errDiskFull)
			assert.NoFileExists(t, name, "the partial profile is left behind")
		})
	}
}
