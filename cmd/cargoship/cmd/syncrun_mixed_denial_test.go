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

// TestResolvePreviousManifest_OnlyAnAccessDenialUsesTheCache pins #1455 (the
// #1024 concern): an UnreadableManifestsError unwraps to every manifest's
// error, so errors.As found an AccessDenied among them even when another
// manifest was corrupt. The cache then stood in, and the cycle chained onto
// it while S3 held a broken manifest. The cache stands in only when every
// read S3 refused was an access denial.
func TestResolvePreviousManifest_OnlyAnAccessDenialUsesTheCache(t *testing.T) {
	denied := func() error { return &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"} }
	corrupt := func() error {
		return errors.New("manifest s3://b/p/uploads/v2/manifest.json.gz exists but could not be parsed")
	}
	unreadable := func(errs ...error) error {
		u := &manifest.UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/"}
		for i, err := range errs {
			u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: fmt.Sprintf("v%d", i+1), Err: err})
		}
		return u
	}
	wrap := func(err error) error { return fmt.Errorf("failed to find latest manifest: %w", err) }

	tests := []struct {
		name      string
		err       error
		wantCache bool
	}{
		{"one denied, one corrupt", unreadable(denied(), corrupt()), false},
		{"one denied, one corrupt, wrapped", wrap(unreadable(denied(), corrupt())), false},
		{"corrupt first, then denied", wrap(unreadable(corrupt(), denied())), false},
		{"a denial joined with another failure", errors.Join(denied(), corrupt()), false},
		{"every read denied, wrapped", wrap(unreadable(denied(), denied())), true},
		{"a single denial", wrap(denied()), true},
		{"no manifests in the error", wrap(unreadable()), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := cacheTestParams(t, store)
			require.NoError(t, store.Save(cacheKeyFor(p), cachedManifest("from-cache"), "test"))

			got := resolvePreviousManifest(p, s3Fails(tc.err))
			if tc.wantCache {
				require.NoError(t, got.err)
				assert.Equal(t, deltaSourceCache, got.source)
				require.NotNil(t, got.manifest)
				assert.Equal(t, "from-cache", got.manifest.UploadID)
				return
			}
			require.Error(t, got.err, "a read that failed for another reason than access must fail the cycle")
			assert.Nil(t, got.manifest, "the cache must not stand in for a manifest S3 holds but can't read")
			assert.Equal(t, deltaSourceNone, got.source)
		})
	}
}
