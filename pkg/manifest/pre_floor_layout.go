package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// #3167 removed the layouts of the uploads a release before v0.58.0 stored
// where no release since writes: each reader reads one prefix. A removed
// layout keeps its detection, and loses only its interpretation (CS-13(b)):
// a command that meets an upload stored in one refuses it as the format
// floor refuses what such a release wrote, naming it, and never takes it for
// absent, for another upload's, or for deletable. Nothing there is read,
// resolved or acted on: the look is one LIST of one key in each tree
// (CheckPreFloor).

// PreFloorLayoutWayOn is the way on from an upload a release before v0.58.0
// stored in a tree of PreFloorTrees: that release reads it, and removes it.
const PreFloorLayoutWayOn = "restore it with that release's signed binary (still downloadable) and upload it " +
	"again, then remove it with that release's `cargoship delete`"

// PreFloorTrees returns the uploads/ trees where a release before v0.58.0
// stored the uploads of prefix, and which no release since writes, lists or
// reads (#3167), in the order CheckPreFloor looks in them: "p//uploads/",
// where a writer before #1012 joined the prefix "p/" as typed, then
// "/p/uploads/" and "/p//uploads/", where a release before v0.44.0 stored
// an upload to s3://b//p and its sync one to s3://b//p/ (#2132, #2545). At
// the bucket root, "/uploads/" alone, where a writer before #1012 joined
// the empty prefix: no release stored an upload to s3://b// with its slash.
func PreFloorTrees(prefix string) []string {
	p := NormalizePrefix(prefix)
	if p == "" {
		return []string{"/" + uploadsDir}
	}
	return []string{p + "//" + uploadsDir, "/" + p + "/" + uploadsDir, "/" + p + "//" + uploadsDir}
}

// PreFloorCheck is what CheckPreFloor found in the trees of PreFloorTrees.
type PreFloorCheck struct {
	// Found refuses the first object found there, as the format floor
	// refuses what a release before v0.58.0 wrote; nil when none is.
	Found error
	// Denied are the trees, or an upload's roots in them, that S3 refused
	// to list: whether one holds such an upload is unknown.
	Denied []PreFloorDenied
	// Err is a listing that failed another way.
	Err error
}

// PreFloorDenied is a tree of PreFloorTrees, or an upload's root in one,
// Prefix in Bucket, that S3 refused to list, with its refusal, Err.
type PreFloorDenied struct {
	Bucket, Prefix string
	Err            error
}

// CheckPreFloor looks in each tree of PreFloorTrees(prefix) in bucket, or in
// upload id's root in each, <tree><id>/, when id isn't "", for one object,
// with one LIST of one key (#3167). Nothing there is read: what it finds is
// refused as the format floor refuses what a release before v0.58.0 wrote
// (Found), named, with the way on from it (PreFloorLayoutWayOn). A LIST S3
// denies is kept (Denied), and the look goes on; one that fails another way
// stops it (Err). A nil client looks nowhere.
func CheckPreFloor(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) PreFloorCheck {
	var r PreFloorCheck
	if c == nil {
		return r
	}
	for _, tree := range PreFloorTrees(prefix) {
		under := tree
		if id != "" {
			under += id + "/"
		}
		out, err := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(under), MaxKeys: aws.Int32(1)})
		switch {
		case err != nil && isAccessDenied(err):
			r.Denied = append(r.Denied, PreFloorDenied{Bucket: bucket, Prefix: under, Err: err})
		case err != nil:
			r.Err = fmt.Errorf("list %s, where a release before %s stored uploads that no release since reads "+
				"(#3167): %w", ShownURL(bucket, under), floor.Release, err)
			return r
		case len(out.Contents) > 0:
			r.Found = preFloorFound(bucket, prefix, tree, aws.ToString(out.Contents[0].Key))
			return r
		}
	}
	return r
}

// preFloorFound is the refusal of key, an object found in tree, one of the
// PreFloorTrees of prefix in bucket: the format floor's, naming it, with
// the way on from it.
func preFloorFound(bucket, prefix, tree, key string) error {
	what := fmt.Sprintf("%s, under %s, where a release before %s stored the uploads of %s and no release since "+
		"reads them (#3167)", ShownURL(bucket, key), ShownURL(bucket, tree), floor.Release,
		ShownURL(bucket, NormalizePrefix(prefix)))
	return floor.WithWay(floor.Refusal(what), PreFloorLayoutWayOn)
}

// PreFloorListed returns the floor's refusal of the first of keys, as a
// listing in bucket found them, that is in a tree where a release before
// v0.58.0 stored uploads and no release since reads them (PreFloorTrees of
// some prefix): one with an empty segment before an uploads/ one,
// "p//uploads/…", or a leading slash and an uploads/ segment,
// "/p/uploads/…"; or, #3168, one whose part before an uploads/ segment
// isn't its canonical spelling (CanonicalPrefix), "x//y/uploads/…" or
// "x/./y/uploads/…", where a release before v0.58.0 stored the uploads of
// the prefix as it was given. It returns nil for none. A command that lists
// everything under a prefix to act on all of it, as scuttle does, finds
// those of the prefixes below it so, with no request of its own (#3167).
func PreFloorListed(bucket string, keys []string) error {
	for _, key := range keys {
		if i := strings.Index(key, "//"+uploadsDir); i >= 0 {
			return preFloorFound(bucket, key[:i], key[:i+len("//"+uploadsDir)], key)
		}
		if i := strings.Index(key, "/"+uploadsDir); strings.HasPrefix(key, "/") && i >= 0 {
			return preFloorFound(bucket, key[:i], key[:i+len("/"+uploadsDir)], key)
		}
		if before, c, ok := uncanonicalUploads(key); ok {
			return otherSpellingFound(bucket, c, before, key)
		}
	}
	return nil
}

// uncanonicalUploads returns the part of key before an uploads/ segment
// that some segment follows, when that part isn't a prefix's canonical
// spelling, with that spelling (CanonicalPrefix), and whether there is one.
// Each such segment counts, as the checks of PreFloorListed before it look
// at every "//" before one.
func uncanonicalUploads(key string) (before, canonical string, ok bool) {
	segs := strings.Split(key, "/")
	for i := 0; i+1 < len(segs); i++ {
		if segs[i] != "uploads" {
			continue
		}
		before = strings.Join(segs[:i], "/")
		if c, _ := CanonicalPrefix(before); c != before {
			return before, c, true
		}
	}
	return "", "", false
}

// PreFloorMode is what a command does that meets the trees of PreFloorTrees
// (Judge), by what it does to what it acts on (#3211's rule J: the unknown
// never authorizes a deletion).
type PreFloorMode int

const (
	// PreFloorDestroys is a command that deletes, rewrites or tags what it
	// acts on, a tag that drives expiry included: it refuses what is
	// found, and a tree S3 denied unless it may leave it unchecked.
	PreFloorDestroys PreFloorMode = iota
	// PreFloorWrites is a command that writes and destroys nothing, as a
	// sync starting a dataset does: it refuses what is found, and warns of
	// a tree S3 denied.
	PreFloorWrites
	// PreFloorPassesOver is a command that only passes over the trees, as
	// list does: it warns of what is found, and of a tree S3 denied.
	PreFloorPassesOver
)

// Judge returns what a command in mode prints of r, each warning a line,
// and its refusal. A listing that failed refuses every command. A
// PreFloorDestroys command refuses a tree S3 denied unless allowed:
// allowFlag is its flag that leaves such a tree unchecked
// (--allow-unreadable), "" for none, and allowed whether it is set. It then
// says the tree wasn't checked. Every message of a tree S3 denied names
// the grant that answers it (#3167 review): a command that warns of it and
// goes on, as a fleet writer's cycle does, did so every run with no word
// of how to end it.
func (r PreFloorCheck) Judge(mode PreFloorMode, allowFlag string, allowed bool) (warnings []string, err error) {
	if r.Err != nil {
		return nil, r.Err
	}
	if r.Found != nil {
		if mode != PreFloorPassesOver {
			return nil, r.Found
		}
		warnings = append(warnings, "⚠️  "+r.Found.Error())
	}
	if len(r.Denied) == 0 {
		return warnings, nil
	}
	if mode == PreFloorDestroys {
		if allowFlag == "" || !allowed {
			return nil, &PreFloorDeniedError{Denied: r.Denied, AllowFlag: allowFlag}
		}
		return append(warnings, uncheckedLine(r.Denied, allowFlag)), nil
	}
	return append(warnings, "⚠️  "+deniedLook(r.Denied)+". "+deniedGrant(r.Denied)), nil
}

// Held returns why a command that keeps what it would act on under prefix
// as it is keeps it, for r: the floor's refusal of what r found, or that S3
// denied the look, with the grant it needs. It is "" when r found nothing
// and S3 denied nothing, and when its listing failed (Err), which refuses.
func (r PreFloorCheck) Held() string {
	switch {
	case r.Err != nil:
		return ""
	case r.Found != nil:
		return r.Found.Error()
	case len(r.Denied) > 0:
		return deniedLook(r.Denied) + ". " + deniedGrant(r.Denied)
	}
	return ""
}

// uncheckedLine is what a command prints that goes on past denied, a look
// S3 denied, with allowFlag: the trees weren't checked, and the grant that
// checks them.
func uncheckedLine(denied []PreFloorDenied, allowFlag string) string {
	return fmt.Sprintf("⚠️  %s %s not checked for an upload a release before %s stored there (%s). %s",
		deniedTrees(denied), plural(len(denied), "was", "were"), floor.Release, allowFlag, deniedGrant(denied))
}

// PreFloorDeniedError is the refusal of a PreFloorDestroys command whose
// look in the trees of PreFloorTrees S3 denied (Judge): whether an upload a
// release before v0.58.0 stored is there is unknown, and the command may
// delete what it owns.
type PreFloorDeniedError struct {
	Denied []PreFloorDenied
	// AllowFlag is the command's flag that leaves the trees unchecked, ""
	// for none.
	AllowFlag string
}

func (e *PreFloorDeniedError) Error() string {
	way := ""
	if e.AllowFlag != "" {
		way = fmt.Sprintf(", or re-run with %s to leave %s unchecked", e.AllowFlag,
			plural(len(e.Denied), "it", "them"))
	}
	return fmt.Sprintf("refusing to go on: %s. Nothing was changed. %s%s", deniedLook(e.Denied), deniedGrant(e.Denied), way)
}

// PreFloorUnreadError is a read of upload UploadID by its ID whose
// canonical keys all missed, NotFound, and whose look in the upload's roots
// in the trees of PreFloorTrees S3 denied (PreFloorUpload): the upload isn't
// where this release reads it, and whether a release before v0.58.0 stored
// it where no release since reads is unknown. It isn't a not-found
// (IsNotFound): a command never takes the upload for absent on it.
type PreFloorUnreadError struct {
	UploadID string
	NotFound error
	Denied   []PreFloorDenied
}

// Unchecked is the line a command prints that reads on past e with
// allowFlag (--allow-unreadable), taking the read for the not-found it was:
// the roots weren't checked.
func (e *PreFloorUnreadError) Unchecked(allowFlag string) string {
	return uncheckedLine(e.Denied, allowFlag)
}

func (e *PreFloorUnreadError) Error() string {
	return fmt.Sprintf("upload %s isn't stored where this release reads it (%v), and %s. %s", termsafe.Line(e.UploadID),
		e.NotFound, deniedLook(e.Denied), deniedGrant(e.Denied))
}

// PreFloorUpload is CheckPreFloor of upload id's roots under prefix in
// bucket, for a read of it by its ID whose canonical keys all missed with
// notFound (#3167). It returns nil when the upload's roots were all listed
// and hold nothing, so the read is the not-found it was; the floor's refusal
// of what it finds; the listing that failed; or a *PreFloorUnreadError when
// S3 denied a root's listing. None of those is a not-found.
func PreFloorUpload(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string, notFound error) error {
	r := CheckPreFloor(ctx, c, bucket, prefix, id)
	switch {
	case r.Err != nil:
		return r.Err
	case r.Found != nil:
		return r.Found
	case len(r.Denied) > 0:
		return &PreFloorUnreadError{UploadID: id, NotFound: notFound, Denied: r.Denied}
	}
	return nil
}

// IsPreFloorUnread reports whether err is a *PreFloorUnreadError.
func IsPreFloorUnread(err error) bool {
	var u *PreFloorUnreadError
	return errors.As(err, &u)
}

// deniedTrees names the prefixes of denied, "s3://b/x" or "s3://b/x, s3://b/y
// and s3://b/z".
func deniedTrees(denied []PreFloorDenied) string {
	urls := make([]string, len(denied))
	for i, d := range denied {
		urls[i] = ShownURL(d.Bucket, d.Prefix)
	}
	return andList(urls)
}

// deniedLook says that S3 denied the look in denied, and why: the first
// refusal stands for all, as one policy denies them alike.
func deniedLook(denied []PreFloorDenied) string {
	return fmt.Sprintf("whether a release before %s stored an upload in %s, where no release since reads one "+
		"(#3167), couldn't be checked: S3 denied the listing (%v)", floor.Release, deniedTrees(denied), denied[0].Err)
}

// deniedGrant is the grant the look in denied needs.
func deniedGrant(denied []PreFloorDenied) string {
	prefixes := make([]string, len(denied))
	for i, d := range denied {
		prefixes[i] = termsafe.Line(d.Prefix)
	}
	return fmt.Sprintf("Allow s3:ListBucket on s3://%s for the %s %s", denied[0].Bucket,
		plural(len(denied), "prefix", "prefixes"), andList(prefixes))
}

// andList joins items as a sentence does: "a", "a and b", "a, b and c".
func andList(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// plural returns one when n is 1, and many otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
