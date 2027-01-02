//go:build integration

package cmd

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCreateUploadResume_AStrayPrefixIsRefused pins the #2132 review's B2 and
// B1 for `create upload --resume`, which normalizes --prefix, so a run with
// --prefix x matched an upload saved with "/x" or "x//":
//
//   - --upload-id reached the local state through localResumeState, whose
//     check compares normalized prefixes, and kept it.
//   - Without one, or once the local state was removed, the partial manifest
//     that v0.44.0 and v0.44.1 stored under x/uploads/<id>/, recording "/x",
//     was taken: the run skipped the chunk it records, which is under
//     /x/uploads/<id>/, and completed the upload under x/, exit 0. A restore
//     then failed on that chunk.
//   - For an upload v0.43.1 stopped, whose partial manifest is under
//     /x/uploads/<id>/ too, the run found no saved progress, stored the
//     upload again under x/uploads/<id>/, and removed the local state, the
//     last record of the billed objects under /x/uploads/<id>/.
//
// Each route is refused now, exit 1, before any write, by the local state's
// prefix or the partial manifest's. The v0.43.1 states carry the format
// floor (stoppedV0431, #3166), so the prefix is what is refused.
func TestCreateUploadResume_AStrayPrefixIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		v044         bool // stopped by v0.44.x's create upload --prefix /x, not v0.43.1's upload
		keepState    bool // the local state is there, not removed (`resume clean`)
		byID         bool // --upload-id names the upload
	}{
		{name: "v0.44.x, --upload-id", prefix: "/x", v044: true, keepState: true, byID: true},
		{name: "v0.44.x, --upload-id, the local state removed", prefix: "/x", v044: true, byID: true},
		{name: "v0.44.x, found by its partial manifest", prefix: "/x", v044: true, keepState: true},
		{name: "v0.44.x, found by its partial manifest, the local state removed", prefix: "/x", v044: true},
		{name: "v0.43.1's s3://b//x, --upload-id", prefix: "/x", keepState: true, byID: true},
		{name: "v0.43.1's s3://b/x///, --upload-id", prefix: "x//", keepState: true, byID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src, err := filepath.Abs(interruptedSource(t))
			require.NoError(t, err)
			id := fmt.Sprintf("20261209-%016x", time.Now().UnixNano())
			var path string
			if tc.v044 {
				path = e.stoppedV044(t, src, id)
			} else {
				path = e.stoppedV0431(t, src, tc.prefix, id)
			}
			r := strayRefusal{id: id, prefix: tc.prefix, src: src}
			if tc.keepState {
				r.state, r.saved = path, readState(t, path)
			} else {
				require.NoError(t, resume.DeleteState(id))
			}
			r.before = e.bucketObjects(t)

			args := []string{src, "--prefix", "x", "--resume"}
			if tc.byID {
				args = append(args, "--upload-id", id)
			}
			out, err := runCreateUploadDirs(t, e, args...)
			r.assertRefused(t, e, out, err)
		})
	}
}
