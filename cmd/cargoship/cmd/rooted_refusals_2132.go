package cmd

import (
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// strayPrefixRemovalGuide is the guide section that says how to remove, key
// by key, the objects an upload stored under a prefix that starts with "/"
// or ends in "//" (#2132).
const strayPrefixRemovalGuide = "https://cargoship.app/guides/resuming#removing-what-a-stopped-run-stored-under-a-stray-prefix"

// rootedChainError is guardedChain's refusal to build on a version chain in
// which a version, uploadID, records the prefix "/p" (manifest.IsRootedPrefix),
// as a release before v0.44.0 saved it for an upload to s3://b//p (#2132).
// The readers find that version's objects under /p/uploads/<id>/, but a
// version built on the chain merges it under its own prefix, where they
// aren't, so it wouldn't restore the files that version holds; nor does the
// check of the parent's data (#1638) look under /p/. #2141 tracks building
// on such a chain. latest and role name the version built on. Each caller
// says how to store a full version instead.
type rootedChainError struct {
	latest, role, uploadID, prefix string
}

func (e *rootedChainError) Error() string {
	which := fmt.Sprintf("upload %s, %s,", e.uploadID, e.role)
	if e.uploadID != e.latest {
		which = fmt.Sprintf("upload %s, which upload %s, %s, chains to,", e.uploadID, e.latest, e.role)
	}
	p := manifest.NormalizePrefix(e.prefix)
	return fmt.Sprintf("%s records the prefix %q, which a release before v0.44.0 saved for an upload to "+
		"s3://BUCKET//%s, and `create upload` before v0.45.0 for --prefix /%s (#2132), so its objects are under "+
		"%s/uploads/%s/. A version built on its chain wouldn't restore the files they hold: the chain is merged "+
		"under the new version's prefix, where they aren't (#2141). Nothing was written",
		which, e.prefix, p, p, e.prefix, e.uploadID)
}

// refuseRootedChain returns a *rootedChainError for the first version of
// chain, latest's version chain newest first, whose prefix is rooted
// (manifest.IsRootedPrefix), and nil when none is.
func refuseRootedChain(chain []*manifest.Manifest, latest *manifest.Manifest, role chainRole) error {
	for _, m := range chain {
		if m != nil && manifest.IsRootedPrefix(m.Prefix) {
			return &rootedChainError{latest: latest.UploadID, role: role.name, uploadID: m.UploadID, prefix: m.Prefix}
		}
	}
	return nil
}

// refuseRootedDelete refuses the delete of upload m, read under prefix in
// bucket, when its manifest records the prefix "/p" (manifest.IsRootedPrefix,
// #2132): one a v0.44.0–v0.51.1 resume of a state saved for s3://b//p
// completed, one `create upload --prefix /p` stored in v0.44.x, or a copy of
// one a release before v0.44.0 stored under /p/uploads/<id>/. Its objects can
// be under /p/uploads/<id>/, which delete doesn't list, so a delete left the
// rest of them billed and exited 0, and a delete of a copy at
// p/uploads/<id>/ removed the original's data (the #2139 review, M1 and L1).
// #2141 tracks deleting one; until then the guide says how to remove its
// objects by hand. nil for any other prefix.
func refuseRootedDelete(m *manifest.Manifest, bucket, prefix string) error {
	if !manifest.IsRootedPrefix(m.Prefix) {
		return nil
	}
	p := manifest.NormalizePrefix(m.Prefix)
	return fmt.Errorf("refusing to delete upload %[1]s: its manifest records the prefix %[2]q, which a release before "+
		"v0.44.0 saved for an upload to s3://BUCKET//%[3]s, and `create upload` before v0.45.0 for --prefix /%[3]s "+
		"(#2132). Its objects can be under s3://%[4]s/%[2]s/uploads/%[1]s/, which delete doesn't list, as well as "+
		"under s3://%[4]s/%[5]s, so a delete would leave some of them billed, or remove the objects of another copy "+
		"of the upload stored there (#2141). Nothing was deleted. To remove them by hand, key by key, see %[6]s",
		m.UploadID, m.Prefix, p, bucket, manifest.UploadsPrefix(prefix)+m.UploadID+"/", strayPrefixRemovalGuide)
}
