package manifest

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
)

// OtherSpellings returns the spellings of prefix, other than as it is typed,
// that path.Join cleans to the same path (#2381): the prefix as it cleans
// it, x/y for x//y; that path with a "./" before it or a "/." after it,
// ./x/y and x/y/.; and that path with one "//" or "/./" between two of its
// segments, x//y and x/./y, but for the one typed. A prefix that cleans to
// the bucket root, as x/.. does, has the root's two: "" and ".". A spelling
// with more than one such segment, or a ".." one, isn't among them. A prefix
// that cleans above the bucket root has none.
//
// Since v0.58.0 CargoShip writes under the canonical spelling alone
// (CanonicalPrefix, #3167), and a release before it wrote under whichever
// one it was given. A destroyer that acts on an upload root under the
// canonical spelling that holds no manifest looks at these spellings of its
// prefix first (CheckOldLayouts, #3168 D2): the upload whose objects are
// there may have stored its manifest under one of them, which S3 keys apart,
// and a store that maps keys onto a filesystem holds the objects of two
// spellings as one.
//
// #2381 review: for a prefix typed unclean, only the cleaned one was
// returned, so an upload under x/./y was resumed under x//y, and its files
// were swept. Review round 2: none had a "./" before it or a "/." after it,
// so a prefix of one segment, and the bucket root, had none at all: an
// upload under top/y/. resumed under top/y had its files deleted and
// overwritten, and its manifest no longer read.
func OtherSpellings(prefix string) []string {
	p := NormalizePrefix(prefix)
	c := path.Clean(p) // "." for the bucket root, "" (#2107)
	var all []string
	switch {
	case c == "..", strings.HasPrefix(c, "../"):
		return nil // above the bucket root, where nothing is stored
	case c == ".":
		all = []string{"", "."}
	default:
		all = []string{c, "./" + c, c + "/."} // c is the prefix cleaned
		segs := strings.Split(c, "/")
		for i := 1; i < len(segs); i++ {
			head, tail := strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")
			all = append(all, head+"//"+tail, head+"/./"+tail)
		}
	}
	var out []string
	for _, sp := range all {
		if sp != p {
			out = append(out, sp)
		}
	}
	return out
}

// CheckOldLayouts is the look a command makes before it acts on an upload
// root under prefix, or the uploads/ tree under it, that no manifest there
// accounts for (#3168 D2): in upload id's root, or in the uploads/ tree for
// an id of "", wherever a release before v0.58.0 stored an upload of prefix
// and no release since reads one. It looks in each tree of PreFloorTrees
// (CheckPreFloor), where a release before v0.58.0 joined the prefix as it
// was typed, and then under each spelling of OtherSpellings(prefix)
// (checkOtherSpellings), as a release before v0.58.0 wrote under whichever
// spelling it was given: one LIST of one key in each. Nothing there is read.
// What it finds first, or a look that fails, ends it; the roots S3 denies
// are kept from both. Judge judges it.
//
// It is the one look, so no two commands look in different places (#3251
// delta review: the resume looked under the other spellings alone, so a
// manifest in p//uploads/<id>/ didn't stop it storing over, and sweeping,
// the files the upload kept under p/uploads/<id>/files/). It is made by
// delete of an upload whose root holds no manifest (an orphan's, or one that
// holds nothing), by scuttle once for each upload root it lists that holds
// no manifest, by ghostship scuttle --purge-data once for the writer's
// prefix, by a resume of an upload whose ID nothing of this release proves
// came from it (pipeline), and by a fresh upload's check that its ID is
// unused (RefuseUsedUploadID). The other-spelling look has no way in but
// this one. A nil client looks nowhere.
func CheckOldLayouts(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) PreFloorCheck {
	r := CheckPreFloor(ctx, c, bucket, prefix, id)
	if r.Found != nil || r.Err != nil {
		return r
	}
	o := checkOtherSpellings(ctx, c, bucket, prefix, id)
	o.Denied = append(r.Denied, o.Denied...)
	return o
}

// checkOtherSpellings is CheckOldLayouts' look under the other spellings of
// prefix (#3168 D2): in upload id's root, <s>/uploads/<id>/, under each
// spelling s of OtherSpellings(prefix), or in the uploads/ tree under each,
// <s>/uploads/, when id is "", with one LIST of one key in each. What it
// finds is refused as the format floor refuses what a release before
// v0.58.0 wrote (Found), named, with the way on from it
// (PreFloorLayoutWayOn): that release wrote under whichever spelling it was
// given, and the manifest there may name the objects a command would take
// for no upload's. A LIST S3 denies is kept (Denied), and the look goes on;
// one that fails another way stops it (Err).
//
// The look is bounded: a spelling with more than one "//" or "/./" between
// its segments, x///y or x/././y, isn't among those it makes.
func checkOtherSpellings(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) PreFloorCheck {
	var r PreFloorCheck
	if c == nil {
		return r
	}
	for _, s := range OtherSpellings(prefix) {
		under := UploadsPrefix(s) // "x//y/uploads/", "./x/y/uploads/", "./uploads/" at the root
		if id != "" {
			under += id + "/"
		}
		out, err := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(under), MaxKeys: aws.Int32(1)})
		switch {
		case err != nil && isAccessDenied(err):
			r.Denied = append(r.Denied, PreFloorDenied{Bucket: bucket, Prefix: under, Err: err})
		case err != nil:
			r.Err = fmt.Errorf("list %s, under a spelling of %s a release before %s wrote uploads under (#3168): %w",
				ShownURL(bucket, under), ShownURL(bucket, NormalizePrefix(prefix)), floor.Release, err)
			return r
		case len(out.Contents) > 0:
			r.Found = otherSpellingFound(bucket, prefix, s, aws.ToString(out.Contents[0].Key))
			return r
		}
	}
	return r
}

// otherSpellingFound is the refusal of key, an object found under
// spelling, another spelling of prefix in bucket (checkOtherSpellings): the
// format floor's, naming it, with the way on from it.
func otherSpellingFound(bucket, prefix, spelling, key string) error {
	what := fmt.Sprintf("%s, under %s, another spelling of %s, where a release before %s stored uploads and no "+
		"release since writes or reads them (#3168): its manifest may name what is stored under %s",
		ShownURL(bucket, key), ShownURL(bucket, spelling), ShownURL(bucket, NormalizePrefix(prefix)), floor.Release,
		ShownURL(bucket, NormalizePrefix(prefix)))
	return floor.WithWay(floor.Refusal(what), PreFloorLayoutWayOn)
}
