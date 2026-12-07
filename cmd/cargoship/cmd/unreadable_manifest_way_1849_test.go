package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestUnreadableManifestRefusals_NameNoFullVersion pins #1849's first item
// for both refusals, a ghostship cycle's and sync's: manifests under the
// prefix that can't be read, a damaged one alone or beside one S3 denies,
// name the way past them, and no full version, which doesn't get past them.
// Any other read failure still names one.
func TestUnreadableManifestRefusals_NameNoFullVersion(t *testing.T) {
	unreadable := func(errs ...error) error {
		u := &manifest.UnreadableManifestsError{Bucket: "fleet-bucket", ListPrefix: "writers/w1/uploads/"}
		for i, err := range errs {
			u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: fmt.Sprintf("v%d", i+1), Err: err})
		}
		return fmt.Errorf("failed to find latest manifest: %w", u)
	}
	damaged := errors.New("manifest s3://fleet-bucket/writers/w1/uploads/v1/manifest.json.gz exists but could not be parsed")
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	way := "A full version doesn't get past this: every %s lists the manifests under s3://fleet-bucket/writers/w1/uploads/ " +
		"and is refused while one can't be read, since it may be the newest version. Make each one readable: fix what " +
		"refuses the read, as the error above says, or put back a readable copy of a damaged one, such as an earlier " +
		"object version if the bucket keeps them. A manifest that can't be repaired can be removed by hand, which gives " +
		"up its version; `cargoship delete s3://fleet-bucket/writers/w1/uploads/<upload-id>` then removes the rest of " +
		"that upload's objects, found by listing them"
	for _, c := range []struct {
		name     string
		err      error
		fullWay  bool
		cycleWay string
	}{
		{"a damaged manifest", unreadable(damaged), false, "cycle of this writer"},
		{"a damaged one beside a denied one", unreadable(denied, damaged), false, "cycle of this writer"},
		{"another read failure", errors.New("cargoship-test-1849: SlowDown"), true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := watchPathParams(t, store)
			p.bucket, p.prefix = "fleet-bucket", "writers/w1"
			got := resolvePreviousManifest(p, s3Fails(c.err))
			require.Error(t, got.err)
			msg := got.err.Error()
			synced := previousManifestReadError("fleet-bucket", "writers/w1", c.err).Error()
			if c.fullWay {
				assert.Contains(t, msg, "Fix the cause, or run `docker compose exec ghostship cargoship sync --force ")
				assert.Contains(t, synced, "rerun with --force")
				return
			}
			assert.NotContains(t, msg, "sync --force")
			assert.Contains(t, msg, fmt.Sprintf(way, c.cycleWay))
			assert.NotContains(t, synced, "--force")
			assert.Contains(t, synced, fmt.Sprintf(way, "sync to this prefix"))
		})
	}
}
