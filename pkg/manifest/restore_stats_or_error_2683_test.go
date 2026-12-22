package manifest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelHonoured2683 is an S3Downloader that fails a GET once its context
// is done, as the SDK does, and else answers as d does.
type cancelHonoured2683 struct{ d S3Downloader }

func (c cancelHonoured2683) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (
	*s3.GetObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("operation error S3: GetObject, %w", err)
	}
	return c.d.GetObject(ctx, in, opts...)
}

// TestBatchRestore_ReturnsItsStatsOrAnError pins the #2683 review's seventh
// round. A command warns, from a restore's stats, of the files a signal
// stopped (RestoreStats.Canceled), and a restore jobs download says its job
// stays ready; the download keeps its job ready by the same stats, and saves
// it failed on BatchRestore's error (downloadFailed). Were stats that count
// cancelled files to come back with an error, the warning would say the job
// stays ready while it was saved failed. BatchRestore returns one or the
// other: its error is the refusal of the whole restore, or a destination it
// can't write to, before it reads a file, and the files it failed after
// that, the cancellation's among them, are in its stats.
func TestBatchRestore_ReturnsItsStatsOrAnError(t *testing.T) {
	targets := []string{"src/a/config.txt", "src/b/config.txt"}
	refusals := map[string]func(t *testing.T) (*SelectiveExtractor, string){
		"two files at one path": func(t *testing.T) (*SelectiveExtractor, string) {
			m, client := sameBasenameManifest(t, targets[0], targets[1])
			return NewSelectiveExtractor(m, cancelHonoured2683{client}, 0).SetFlatten(true), t.TempDir()
		},
		"files already there": func(t *testing.T) (*SelectiveExtractor, string) {
			m, client := sameBasenameManifest(t, targets[0], targets[1])
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			require.Equal(t, int64(2), stats.Restored)
			return NewSelectiveExtractor(m, cancelHonoured2683{client}, 0).SetExisting(ExistingRefuse), dest
		},
		"a destination that is a file": func(t *testing.T) (*SelectiveExtractor, string) {
			m, client := sameBasenameManifest(t, targets[0], targets[1])
			dest := filepath.Join(t.TempDir(), "a-file")
			require.NoError(t, os.WriteFile(dest, []byte("cargoship-test 2683"), 0o600))
			return NewSelectiveExtractor(m, cancelHonoured2683{client}, 0), dest
		},
	}
	for name, refusal := range refusals {
		for _, signalled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/signalled %v", name, signalled), func(t *testing.T) {
				se, dest := refusal(t)
				ctx, cancel := context.WithCancel(restoreCtx(t))
				defer cancel()
				if signalled {
					cancel()
				}
				stats, err := se.BatchRestore(ctx, targets, dest)
				require.Error(t, err)
				assert.Nil(t, stats, "an error comes with no stats")
			})
		}
	}

	// The files a signal stopped are in the stats, with no error.
	m, client := sameBasenameManifest(t, targets[0], targets[1])
	ctx, cancel := context.WithCancel(restoreCtx(t))
	cancel()
	stats, err := NewSelectiveExtractor(m, cancelHonoured2683{client}, 0).BatchRestore(ctx, targets, t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Equal(t, int64(2), stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(2), stats.Canceled, "%v", stats.Errors)
}
