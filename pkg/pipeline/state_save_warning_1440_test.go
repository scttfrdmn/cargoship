package pipeline

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureStdio runs fn with os.Stdout and os.Stderr on pipes, and returns
// what each got. saw, which fn is given, closes once a line on either holds
// want.
func captureStdio(t *testing.T, want string, fn func(saw <-chan struct{})) (stdout, stderr string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)
	origOut, origErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	defer func() { os.Stdout, os.Stderr = origOut, origErr }()

	saw := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	var out, errs strings.Builder
	read := func(r *os.File, b *strings.Builder) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			b.WriteString(sc.Text() + "\n")
			if strings.Contains(sc.Text(), want) {
				once.Do(func() { close(saw) })
			}
		}
	}
	wg.Add(2)
	go read(outR, &out)
	go read(errR, &errs)
	fn(saw)
	os.Stdout, os.Stderr = origOut, origErr
	require.NoError(t, outW.Close())
	require.NoError(t, errW.Close())
	wg.Wait()
	return out.String(), errs.String()
}

// TestSaveLocalState_FailureWarnsOnStderr pins #1440's review: a local resume
// state that couldn't be saved was warned of on stdout, with fmt.Printf, by
// the run's interrupt, by a failed run that keeps what it stored, and by the
// periodic save, so a script that reads a run's output read the warning as
// output. Each is on stderr now, as the pipeline's other warnings are.
func TestSaveLocalState_FailureWarnsOnStderr(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// The state directory's parent is a file, so no state can be saved.
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship"), nil, 0o600))
	const failed = "failed to save state to disk"

	for _, tc := range []struct {
		name string
		run  func(p *Pipeline, saw <-chan struct{})
	}{
		{"interrupted", func(p *Pipeline, _ <-chan struct{}) { p.saveInterruptedState(context.Background()) }},
		{"failed, keeping what it stored", func(p *Pipeline, _ <-chan struct{}) {
			p.config.EnablePartialManifest = true
			p.keepResumeState(context.Background(), false)
		}},
		{"periodic", func(p *Pipeline, saw <-chan struct{}) {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.saveLocalStatePeriodically(ctx)
			}()
			select {
			case <-saw:
			case <-time.After(10 * time.Second):
			}
			cancel()
			<-done
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{UploadID: "20261215-u1440-stderr", EnableLocalState: true,
				LocalStateSaveInterval: time.Millisecond}
			p := &Pipeline{config: cfg, uploadState: NewUploadState(cfg), progress: &ProgressTracker{}}
			stdout, stderr := captureStdio(t, failed, func(saw <-chan struct{}) { tc.run(p, saw) })
			assert.NotContains(t, stdout, failed, "the warning is on stdout")
			assert.Contains(t, stderr, failed, "no warning on stderr")
		})
	}
}
