package cmd

import (
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// caseVariantWarning says, of a cycle with changes that starts a new dataset
// of p.sourcePath, when the dataset it would have continued records the same
// directory under another spelling but for case, on a volume that compares
// names without case (oneDirectoryButCase), and names that spelling (#1973).
// A sync matches a dataset by its root as recorded, with its case
// (manifest.LatestForRoot), and a write-only writer its manifest cache entry
// by the root it keys, so a sync or ghostship cycle of /Users/a/data, on a
// dataset of /Users/a/Data, uploaded every file again as a new dataset of
// the same directory, and a writer that reads its manifests said nothing.
//
// listed is every manifest the cycle listed under the prefix, when it read
// S3: a head among them whose root is p.sourcePath's directory but for case
// is that dataset's. A writer that can't read its manifests looks for a
// manifest cache entry of its bucket, prefix and writer keyed by such a
// root instead, in the cache's directory only. "" when there is neither,
// when the cycle continues a dataset, and for --force, which starts one by
// design. The next cycle of the new spelling continues the new dataset, so
// it says this once.
func caseVariantWarning(p syncRunParams, prev previousManifestResolution, listed []*manifest.Manifest) string {
	if p.force || prev.manifest != nil || prev.identity != nil {
		return ""
	}
	what, other := "", ""
	switch {
	case prev.newDataset != "" && p.manifestCache != nil:
		keys, err := p.manifestCache.Like(cacheKeyFor(p), func(root string) bool {
			return oneDirectoryButCase(root, p.sourcePath)
		})
		if err != nil || len(keys) == 0 {
			return ""
		}
		other = keys[0].SourcePath
		what = fmt.Sprintf("this writer's manifest cache holds an entry of the dataset of %s, under the same bucket, "+
			"prefix and writer", other)
	default:
		return listedCaseVariant(listed, p.bucket, p.prefix, p.sourcePath, "cycle")
	}
	return caseVariantNote(what, "cycle", p.sourcePath, other)
}

// listedCaseVariant is caseVariantWarning's note for a run of given, a
// ghostship "cycle" or a "sync", that read its manifests and found no
// version of given among listed, those under s3://bucket/prefix: a head
// among them whose root is given's directory but for case names the dataset
// it would have continued (#1973). "" when there is none.
func listedCaseVariant(listed []*manifest.Manifest, bucket, prefix, given, run string) string {
	head := caseVariantHead(listed, func(root string) bool { return oneDirectoryButCase(root, given) })
	if head == nil {
		return ""
	}
	return caseVariantNote(fmt.Sprintf("upload %s, the newest version of a dataset under s3://%s/%s, records its "+
		"source root as %s", head.UploadID, bucket, prefix, head.SourcePath), run, given, head.SourcePath)
}

// caseVariantNote says that what, a dataset of other, is of given's
// directory, which this run backs up as a new dataset, and names other as
// the source to give (#1973).
func caseVariantNote(what, run, given, other string) string {
	return fmt.Sprintf("%s, and this %s backs up %s. On this machine the two are one directory, on a volume that "+
		"compares names without case, as macOS's default does, but a dataset is matched by its root as recorded, with "+
		"its case (#1973). So this %s uploads every file again as a new dataset of %s, which doesn't build on that "+
		"one, and later %ss of %s continue the new one. Give the source as %s (the SOURCE_DIR of `sync` or "+
		"`ghostship run`, or a watch_paths path in the ghostship config) to continue that dataset", what, run, given,
		run, given, run, given, other)
}

// caseVariantHead returns, among listed, the head of the dataset written
// last of a root same reports true for, as manifest.LatestForRoot picks one
// for a root (#1973); nil when there is none.
func caseVariantHead(listed []*manifest.Manifest, same func(root string) bool) *manifest.Manifest {
	seen := make(map[string]bool)
	var best *manifest.Manifest
	for _, m := range listed {
		if m.SourcePath == "" || seen[m.SourcePath] {
			continue
		}
		seen[m.SourcePath] = true
		if !same(m.SourcePath) {
			continue
		}
		head := manifest.LatestForRoot(listed, manifest.SourceRoot{Given: m.SourcePath, Resolved: m.SourcePath}).Latest
		if head != nil && (best == nil || head.CreatedAt.After(best.CreatedAt)) {
			best = head
		}
	}
	return best
}
