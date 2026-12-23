package cmd

import (
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyPlace is where a key a manifest names lies among the uploads of a
// prefix (placeKey, #2735). Dataset prune (prunedOutside) and delete
// (containedKeys) each placed the data objects they remove with a copy of
// this rule of their own, and each review round of either found a case the
// other handled or missed. What each does with an object so placed is its
// own policy: prune keeps another upload's object and goes on, delete
// refuses it without --allow-outside-objects, and each takes one in no
// upload's root only with that flag.
type keyPlace struct {
	// own is set for a key under one of the roots of the uploads the
	// command removes.
	own bool
	// id is, for a key in the root "<tree><id>/" of another upload, under
	// one of the prefix's uploads/ trees, with <id> an upload ID's shape
	// (manifest.IsUploadIDSegment), that upload's ID; root is that root and
	// name the key's name in it. All "" for a key in no such root.
	id, root, name string
}

// manifestObject reports whether p is another upload's manifest object, in
// its root under a manifest object's name, which no manifest names as data.
func (p keyPlace) manifestObject() bool {
	return p.id != "" && manifest.IsManifestObjectName(p.name)
}

// inRoot reports whether p is in another upload's root under a name no
// manifest object has: that upload's data, or a pruned ancestor's that a
// version a prune compacted names (#1022).
func (p keyPlace) inRoot() bool {
	return p.id != "" && !manifest.IsManifestObjectName(p.name)
}

// placeKey returns where key lies: under one of own, the roots of the
// uploads a command removes (uploadRoots, and what else each command counts
// as their own); else in the root of another upload under one of trees,
// the prefix's uploads/ trees (manifest.UploadsPrefixes, and for delete of
// an upload held rooted /p/uploads/, uploadTrees), the first that holds it;
// else in neither. It takes no request.
func placeKey(own, trees []string, key string) keyPlace {
	if len(underRoots([]string{key}, own)) > 0 {
		return keyPlace{own: true}
	}
	for _, t := range trees {
		if id, name, ok := manifest.UploadIDFromKey(t, key); ok && manifest.IsUploadIDSegment(id) {
			return keyPlace{id: id, root: t + id + "/", name: name}
		}
	}
	return keyPlace{}
}
