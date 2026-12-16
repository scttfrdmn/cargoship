package cost

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestManifestOnlyAt pins #2110, item 4: an upload whose manifest alone is
// stored at a location whose prefix cleans to the bucket root is said to
// have its files at the bucket root, which reconcile doesn't count. Any
// other location keeps the reason it had.
func TestManifestOnlyAt(t *testing.T) {
	for _, tc := range []struct {
		key  string
		root bool
	}{
		{key: "s3://b/x/..", root: true},
		{key: "s3://b/.", root: true},
		{key: "s3://b/x/./..", root: true},
		{key: "s3://b"},
		{key: "s3://b/p"},
		{key: "s3://b/x/../y"},
		{key: "s3://b/x//y"},
		{key: "s3://b/.."},
	} {
		why := manifestOnlyAt(tc.key, "V")
		assert.True(t, strings.HasPrefix(why, `its manifest is stored but nothing else is under "uploads/V/": `), why)
		if tc.root {
			assert.Contains(t, why, `stored its files at the bucket root, under "s3://b/uploads/V/"`, tc.key)
			assert.NotContains(t, why, "v0.31.0", tc.key)
			continue
		}
		assert.Contains(t, why, "a direct upload before v0.31.0 stored its files at <prefix>/<path>", tc.key)
	}
}

// TestRootDetour pins the #2442 review, Important 1: V's data under a
// bucket root, with no final manifest there, is said to be the files of
// V's direct upload to a prefix that cleans to that root, where another
// listing of the run holds V's final manifest; else rootDetour says
// nothing, and the data keeps unready's reason.
func TestRootDetour(t *testing.T) {
	manifestOf := map[string]ListedUpload{"V": {Manifest: true}}
	dataOf := map[string]ListedUpload{"V": {Data: map[string]ListedClass{"STANDARD": {Bytes: 30, Objects: 2}}}}
	for _, tc := range []struct {
		name     string
		listings []ReconcileListing // the first is li
		at       string             // where the reason says V's manifest is, or "" for none
	}{
		{name: "a manifest under x/..", at: "s3://b/x/../uploads/V/", listings: []ReconcileListing{
			{Location: "s3://b", Uploads: dataOf}, {Location: "s3://b/x/..", Uploads: manifestOf}}},
		{name: "a manifest under .", at: "s3://b/./uploads/V/", listings: []ReconcileListing{
			{Location: "s3://b", Uploads: dataOf}, {Location: "s3://b/.", Uploads: manifestOf}}},
		{name: "a manifest in another bucket", listings: []ReconcileListing{
			{Location: "s3://b", Uploads: dataOf}, {Location: "s3://c/x/..", Uploads: manifestOf}}},
		{name: "a manifest under a prefix that cleans elsewhere", listings: []ReconcileListing{
			{Location: "s3://b", Uploads: dataOf}, {Location: "s3://b/x/../y", Uploads: manifestOf}}},
		{name: "no manifest under x/..", listings: []ReconcileListing{
			{Location: "s3://b", Uploads: dataOf}, {Location: "s3://b/x/..", Uploads: map[string]ListedUpload{"V": {Other: 1}}}}},
		{name: "data under a prefix, not the root", listings: []ReconcileListing{
			{Location: "s3://b/p", Uploads: dataOf}, {Location: "s3://b/x/..", Uploads: manifestOf}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &reconcilePlan{req: ReconcileRequest{Listings: tc.listings}}
			for _, l := range tc.listings {
				p.keys = append(p.keys, l.Location)
			}
			why := p.rootDetour(0, "V")
			if tc.at == "" {
				assert.Empty(t, why)
				return
			}
			assert.Contains(t, why, `it has no final manifest here, but its upload's is stored under "`+tc.at+`"`)
			assert.Contains(t, why, `stored its files here, under "s3://b/uploads/V/"; these may be its only copies`)
		})
	}
}
