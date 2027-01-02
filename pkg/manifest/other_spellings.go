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
// prefix first (#3168 D2): the upload whose objects are there may have
// stored its manifest under one of them, which S3 keys apart, and a store
// that maps keys onto a filesystem holds the objects of two spellings as
// one.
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

// CheckOtherSpellings is the look a destroyer makes before it acts on an
// upload root under prefix, as it is written, that holds no manifest (#3168
// D2): in upload id's root, <s>/uploads/<id>/, under each spelling s of
// OtherSpellings(prefix), or in the uploads/ tree under each, <s>/uploads/,
// when id is "", with one LIST of one key in each. Nothing there is read.
// What it finds is refused as the format floor refuses what a release
// before v0.58.0 wrote (Found), named, with the way on from it
// (PreFloorLayoutWayOn): that release wrote under whichever spelling it was
// given, and the manifest there may name the objects the destroyer would
// take for no upload's. A LIST S3 denies is kept (Denied), and the look goes
// on; one that fails another way stops it (Err). Judge judges it as it does
// CheckPreFloor's. A nil client looks nowhere.
//
// The look is bounded: a spelling with more than one "//" or "/./" between
// its segments, x///y or x/././y, isn't among those it makes.
//
// It is made by the destroyers that act on what no manifest at the
// canonical spelling names: delete of an upload whose root holds no
// manifest (an orphan's, or one that holds nothing), scuttle once for each
// upload root it lists that holds no manifest, and ghostship scuttle
// --purge-data once for the writer's prefix.
func CheckOtherSpellings(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) PreFloorCheck {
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
// spelling, another spelling of prefix in bucket (CheckOtherSpellings): the
// format floor's, naming it, with the way on from it.
func otherSpellingFound(bucket, prefix, spelling, key string) error {
	what := fmt.Sprintf("%s, under %s, another spelling of %s, where a release before %s stored uploads and no "+
		"release since writes or reads them (#3168): its manifest may name what is stored under %s",
		ShownURL(bucket, key), ShownURL(bucket, spelling), ShownURL(bucket, NormalizePrefix(prefix)), floor.Release,
		ShownURL(bucket, NormalizePrefix(prefix)))
	return floor.WithWay(floor.Refusal(what), PreFloorLayoutWayOn)
}
