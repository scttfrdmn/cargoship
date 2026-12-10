package cmd

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSetupLogging_DerivedLoggersWriteUnderOneLock pins #2129. A logger
// charmbracelet/log derives with With has its own lock but the writer of
// the one it came from, so two derived loggers, as two cost Managers' each
// are (logger.With("component", …)), wrote to it at once. Over a
// bytes.Buffer, a command's err writer in a test, that is a data race. Each
// install's writer is serialized now, under one lock for every install, so
// loggers derived from two installs over one writer, as the root's
// (errWriter) and a command's pre-run's are, don't race either.
func TestSetupLogging_DerivedLoggersWriteUnderOneLock(t *testing.T) {
	for _, installs := range []int{1, 2} {
		t.Run(map[int]string{1: "one install", 2: "two installs over one writer"}[installs], func(t *testing.T) {
			keepDefaultLogger(t)
			prev := logger
			t.Cleanup(func() { logger = prev })
			var buf bytes.Buffer
			var derived []*slog.Logger
			for i := range installs {
				setupLogging(&buf)
				derived = append(derived, slog.Default().With("component", "a", "install", i),
					slog.Default().With("component", "b", "install", i))
			}
			const each = 50
			var wg sync.WaitGroup
			for _, l := range derived {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range each {
						l.Info("concurrent 2129", "i", i)
					}
				}()
			}
			wg.Wait()
			assert.Equal(t, each*len(derived), strings.Count(buf.String(), "concurrent 2129"), "every line, whole")
		})
	}
}
