package manifestcache

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStore_AnEntryOfABuildBeforeViewStatesIsntTrustedWithADuplicateToBind
// pins the #2775 review, round 6, 1. A fleet writer's cached view saved by
// v0.54.0, or any build before #2704, has no view state: its schema is 2,
// as now, and its manifest is the merged view's JSON alone. Load took it
// with no state, so #2745's duplicate, which only the state binds in the
// root of the upload that recorded it, was read under the prefix as typed,
// where nothing is stored, and the upgraded writer got #2745's 404 still.
// Such an entry isn't trusted now when its view holds a duplicate the state
// would bind: one at a key in the root of another upload than the view's,
// under the prefix path.Join cleaned. It is read from S3 again, and
// LoadIdentity still names its dataset, so a write-only writer uploads a
// full version of it. An entry of such a build is trusted as before when
// no state could bind a duplicate in it: under a prefix path.Join leaves as
// it is, or a view of one upload, whose own duplicates bind without one.
func TestStore_AnEntryOfABuildBeforeViewStatesIsntTrustedWithADuplicateToBind(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	plain := dedupChain2775()
	for _, m := range plain {
		m.Prefix = "x/y"
	}
	for _, tc := range []struct {
		name    string
		view    *manifest.Manifest
		trusted bool
	}{
		{name: "a merged view under x//y", view: manifest.MergeView(dedupChain2775())},
		{name: "a merged view under x/y", view: manifest.MergeView(plain), trusted: true},
		{name: "one upload's view under x//y", view: manifest.MergeView(dedupChain2775()[1:]), trusted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			raw, err := tc.view.ToCompactJSON()
			require.NoError(t, err)
			// As v0.54.0 wrote one: schema 2, and no view or its digest. #3166:
			// with the format floor, which v0.54.0's lacks and is refused for.
			e := Entry{Floor: floor.Mark, SchemaVersion: 2, Key: k, CachedAt: time.Now().UTC(), CargoshipVersion: "0.54.0",
				UploadID: tc.view.UploadID, ManifestSHA256: sha256Hex(raw), Manifest: raw, Chain: []string{tc.view.UploadID}}
			data, err := json.Marshal(e)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(s.Dir(), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(s.Dir(), k.filename()), data, 0o600))

			m, err := s.Load(k, 0)
			if tc.trusted {
				require.NoError(t, err)
				require.NotNil(t, m)
				return
			}
			require.Error(t, err, "an entry with no state was trusted with a duplicate only a state binds")
			assert.Nil(t, m)
			assert.False(t, errors.Is(err, ErrWrittenByNewerCargoship) || errors.Is(err, ErrNotFound) ||
				errors.Is(err, ErrExpired), "%v", err)
			_, _, err = s.LoadExpired(k)
			require.Error(t, err)
			id, err := s.LoadIdentity(k)
			require.NoError(t, err)
			assert.Equal(t, "u", id.DatasetID, "the entry still names its dataset")

			replacedByAStamp3170(t, s, k, manifest.MergeView(dedupChain2775()))
			require.NoError(t, s.Save(k, manifest.MergeView(dedupChain2775()), "test"))
			got, err := s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, stored, manifest.NewObjectKeys(got, "x//y").Key(stored), "rebuilt, it reads it in its root")
		})
	}
}
