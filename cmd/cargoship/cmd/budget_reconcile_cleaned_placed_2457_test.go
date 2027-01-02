package cmd

import (
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestLeaveCleanedCounted_WhereTheEntryIs pins which listing keeps what the
// listing of x//y counted of V under x/y (#2457): x/y's, when an open entry
// of V is recorded there and none at x//y that stands for them (#2480), and
// otherwise x//y's (#2110). With entries at both that stand for them, x/y's
// listing says where they are counted (CountedAt). Where x/y's keeps them,
// x//y's says so (FilesAt), and a run whose listing record says so keeps
// them there while the entry at x/y is open, whatever the entries at x//y
// count (#2539).
func TestLeaveCleanedCounted_WhereTheEntryIs(t *testing.T) {
	std := string(s3types.ObjectStorageClassStandard)
	files := map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}
	counted := cleanedCounts{"V": {Data: files}}
	// With each object's size listed (#2275): V's two files, and one object
	// of V's own under x//y, of 7 B.
	smallFiles := map[string]cost.ListedSmall{std: {Objects: 2, Bytes: 30, Small: pricingfallback.SmallObjectsOf(10, 20)}}
	ia := string(s3types.ObjectStorageClassStandardIa)
	own := map[string]cost.ListedClass{std: {Bytes: 5, Objects: 1}}  // V's own data at x//y, in STANDARD
	ownIA := map[string]cost.ListedClass{ia: {Bytes: 5, Objects: 1}} // or in STANDARD_IA
	for _, tc := range []struct {
		name string
		// open is what V's open entries at each location count there.
		open        openSizes
		atXY, atXXY *cost.ListedUpload // what each listing holds of V after, nil for none
		// xxy and xy are V as each listing holds it before, and counts what
		// x//y's counted of it under x/y; as above when unset.
		xxy, xy *cost.ListedUpload
		counts  cleanedCounts
		// filesAt is where the listing record says the latest run counted
		// V's files, for x//y's listing; "" for nowhere.
		filesAt string
		// unlisted is x/y not listed, as when S3 denies its listing to a
		// run of another project.
		unlisted bool
	}{
		{name: "an entry at x/y alone", open: openSizes{"s3://b/x/y": {"V": files}},
			atXY: &cost.ListedUpload{Data: files}, atXXY: &cost.ListedUpload{Manifest: true, FilesAt: "s3://b/x/y"}},
		{name: "no entry recorded at either", atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "an entry at x//y", open: openSizes{"s3://b/x//y": {"V": files}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "entries at both", open: openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			atXY:  &cost.ListedUpload{CountedAt: "s3://b/x//y", Counted: files},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		// #2480: the entry at x//y is of V's own data there, which a run
		// with --adopt opened, not of the files.
		{name: "entries at both, the one at x//y of the upload's own data there",
			open: openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": own}},
			xxy:  &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}}},
			xy:   &cost.ListedUpload{Data: files}, counts: counted,
			atXY: &cost.ListedUpload{Data: files}, atXXY: &cost.ListedUpload{Manifest: true, Data: own, FilesAt: "s3://b/x/y"}},
		{name: "entries at both, the one at x//y of the upload's own data there in another class",
			open: openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": ownIA}},
			xxy:  &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}, ia: {Bytes: 5, Objects: 1}}},
			xy:   &cost.ListedUpload{Data: files}, counts: counted,
			atXY: &cost.ListedUpload{Data: files}, atXXY: &cost.ListedUpload{Manifest: true, Data: ownIA, FilesAt: "s3://b/x/y"}},
		{name: "another upload's entry at x/y", open: openSizes{"s3://b/x/y": {"W": files}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		// The #2474 review, Nit 3: what is counted comes off x//y's Small
		// too, class by class, so what is left there counts its own 7 B.
		{name: "an entry at x/y alone, the sizes listed", open: openSizes{"s3://b/x/y": {"V": files}},
			xxy: &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 37, Objects: 3}},
				Small: map[string]cost.ListedSmall{std: {Objects: 3, Bytes: 37, Small: pricingfallback.SmallObjectsOf(10, 20, 7)}}},
			xy:     &cost.ListedUpload{Data: files, Small: smallFiles},
			counts: cleanedCounts{"V": {Data: files, Small: smallFiles}},
			atXY:   &cost.ListedUpload{Data: files, Small: smallFiles},
			atXXY: &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 7, Objects: 1}},
				Small: map[string]cost.ListedSmall{std: {Objects: 1, Bytes: 7, Small: pricingfallback.SmallObjectsOf(7)}}, FilesAt: "s3://b/x/y"}},
		// #2539: the entry at x//y was opened for V's own data there, which
		// was deleted since, so it holds as much as the files. The record
		// says the files were kept at x/y, so they still are.
		{name: "entries at both, the record keeping the files at x/y",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			atXY:    &cost.ListedUpload{Data: files}, atXXY: &cost.ListedUpload{Manifest: true, FilesAt: "s3://b/x/y"}},
		{name: "an entry at x//y alone, the record keeping the files at x/y",
			open: openSizes{"s3://b/x//y": {"V": files}}, filesAt: "s3://b/x/y",
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "entries at both, the record naming another location",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/z",
			atXY:    &cost.ListedUpload{CountedAt: "s3://b/x//y", Counted: files},
			atXXY:   &cost.ListedUpload{Manifest: true, Data: files}},
		// #2558 review, M1: a run that can't decide keeps the record's
		// decision while an entry of V is open at x/y, moving no data.
		{name: "the record keeping the files at x/y, V's manifest at x//y unreadable",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			xxy:     &cost.ListedUpload{Manifest: true, Unmeasured: "unreadable"}, xy: &cost.ListedUpload{Data: files},
			atXY:  &cost.ListedUpload{Data: files},
			atXXY: &cost.ListedUpload{Manifest: true, Unmeasured: "unreadable", FilesAt: "s3://b/x/y"}},
		{name: "the record keeping the files at x/y, V unmeasured at x/y",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			xxy:     &cost.ListedUpload{Manifest: true, Data: files}, xy: &cost.ListedUpload{Unmeasured: "unreadable"}, counts: counted,
			atXY:  &cost.ListedUpload{Unmeasured: "unreadable"},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files, FilesAt: "s3://b/x/y"}},
		{name: "the record keeping the files at x/y, a balance's chunk of V at x/y",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			xxy:     &cost.ListedUpload{Manifest: true, Data: files},
			xy:      &cost.ListedUpload{Data: files, Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 10}}}, counts: counted,
			atXY:  &cost.ListedUpload{Data: files, Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 10}}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files, FilesAt: "s3://b/x/y"}},
		{name: "the record keeping the files at x/y, x/y listing less than x//y counted there",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			xxy:     &cost.ListedUpload{Manifest: true, Data: files},
			xy:      &cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 10, Objects: 1}}}, counts: counted,
			atXY:  &cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 10, Objects: 1}}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files, FilesAt: "s3://b/x/y"}},
		{name: "the record keeping the files at x/y, x/y not listed",
			open:    openSizes{"s3://b/x/y": {"V": files}, "s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y", unlisted: true,
			atXXY: &cost.ListedUpload{Manifest: true, Data: files, FilesAt: "s3://b/x/y"}},
		{name: "the record keeping the files at x/y, V's manifest at x//y unreadable, no entry of V at x/y",
			open:    openSizes{"s3://b/x//y": {"V": files}},
			filesAt: "s3://b/x/y",
			xxy:     &cost.ListedUpload{Manifest: true, Unmeasured: "unreadable"}, xy: &cost.ListedUpload{Data: files},
			atXY:  &cost.ListedUpload{Data: files},
			atXXY: &cost.ListedUpload{Manifest: true, Unmeasured: "unreadable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xxy, xy, counts := cost.ListedUpload{Manifest: true, Data: files}, cost.ListedUpload{Data: files}, counted
			if tc.xxy != nil {
				xxy, xy, counts = *tc.xxy, *tc.xy, tc.counts
			}
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": xxy}},
				{Location: "s3://b/x/y", Uploads: map[string]cost.ListedUpload{"V": xy}},
			}
			if tc.unlisted {
				listings = listings[:1]
			}
			filesAt := func(location, upload string) string {
				if location == "s3://b/x//y" && upload == "V" {
					return tc.filesAt
				}
				return ""
			}
			leaveCleanedCounted(listings, []cleanedCounts{counts, nil}[:len(listings)], sameRoots2793(len(listings), "V"), tc.open, filesAt, nil)
			for _, want := range []struct {
				l    int
				want *cost.ListedUpload
			}{{0, tc.atXXY}, {1, tc.atXY}}[:len(listings)] {
				got, held := listings[want.l].Uploads["V"]
				if want.want == nil {
					assert.False(t, held, "%s: %+v", listings[want.l].Location, got)
					continue
				}
				assert.Equal(t, *want.want, got, listings[want.l].Location)
			}
		})
	}
}
