package manifest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// preFloorLister is an S3 listing of keys for CheckPreFloor that denies each
// prefix of deny and fails each of fail, and records what it was asked.
type preFloorLister struct {
	keys       []string
	deny, fail []string
	asked      []string
}

func (l *preFloorLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p := aws.ToString(in.Prefix)
	l.asked = append(l.asked, p)
	if aws.ToInt32(in.MaxKeys) != 1 {
		return nil, errors.New("a look lists one key")
	}
	if slices.ContainsFunc(l.deny, func(d string) bool { return strings.HasPrefix(p, d) }) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	if slices.ContainsFunc(l.fail, func(d string) bool { return strings.HasPrefix(p, d) }) {
		return nil, errors.New("connection reset")
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, p) && len(out.Contents) < 1 {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestPreFloorTrees pins the trees #3167 looks in: where a writer before
// #1012 joined the prefix as typed, then where a release before v0.44.0
// stored an upload to s3://b//p and its sync one to s3://b//p/, and at a
// bucket root the one a writer before #1012 stored there.
func TestPreFloorTrees(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"p", []string{"p//uploads/", "/p/uploads/", "/p//uploads/"}},
		{"p/", []string{"p//uploads/", "/p/uploads/", "/p//uploads/"}},
		{"a/b", []string{"a/b//uploads/", "/a/b/uploads/", "/a/b//uploads/"}},
		{"", []string{"/uploads/"}},
		{"/", []string{"/uploads/"}},
	} {
		if got := PreFloorTrees(tc.prefix); !slices.Equal(got, tc.want) {
			t.Errorf("PreFloorTrees(%q) = %q, want %q", tc.prefix, got, tc.want)
		}
	}
}

// wantPreFloorRefusal fails t unless err is the format floor's refusal of
// key in bucket b, with the way on from a removed layout.
func wantPreFloorRefusal(t *testing.T, err error, key string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no refusal, want the floor's of %s", key)
	}
	msg := err.Error()
	if !floor.Refused(err) || !strings.Contains(msg, floor.Message) || !strings.Contains(msg, "s3://b/"+key) ||
		floor.WayOn(err) != PreFloorLayoutWayOn || strings.Count(msg, PreFloorLayoutWayOn) != 1 {
		t.Fatalf("got %v, want the floor's refusal of s3://b/%s with its way on once", err, key)
	}
	if IsNotFound(err) {
		t.Fatalf("got %v, a not-found", err)
	}
}

// TestCheckPreFloor pins the look of #3167, CS-13(b): an object in any tree
// where a release before v0.58.0 stored a prefix's uploads is refused as
// the format floor refuses what such a release wrote, named; a tree S3
// denies is kept and the look goes on; one that fails another way stops it;
// and each look is one LIST of one key, of the upload's root there when one
// is named.
func TestCheckPreFloor(t *testing.T) {
	const id = "20261203-a1b2c3d4e5f60718"
	for _, tc := range []struct {
		name, prefix, id string
		keys, deny, fail []string
		found            string // the key refused, "" for none
		denied           []string
		err              bool
		asked            []string
	}{
		{name: "nothing there", prefix: "p", keys: []string{"p/uploads/" + id + "/manifest.json.gz"},
			asked: []string{"p//uploads/", "/p/uploads/", "/p//uploads/"}},
		{name: "where a writer before #1012 stored it", prefix: "p", keys: []string{"p//uploads/" + id + "/manifest.json.gz"},
			found: "p//uploads/" + id + "/manifest.json.gz", asked: []string{"p//uploads/"}},
		{name: "where a release before v0.44.0 stored it", prefix: "p", keys: []string{"/p/uploads/" + id + "/shard-0/chunk-0.tar.zst"},
			found: "/p/uploads/" + id + "/shard-0/chunk-0.tar.zst", asked: []string{"p//uploads/", "/p/uploads/"}},
		{name: "where its sync stored it", prefix: "p", keys: []string{"/p//uploads/" + id + "/manifest.json.gz"},
			found: "/p//uploads/" + id + "/manifest.json.gz", asked: []string{"p//uploads/", "/p/uploads/", "/p//uploads/"}},
		{name: "at a bucket root", keys: []string{"/uploads/" + id + "/manifest.json.gz"},
			found: "/uploads/" + id + "/manifest.json.gz", asked: []string{"/uploads/"}},
		{name: "a bucket root's canonical upload", keys: []string{"uploads/" + id + "/manifest.json.gz"},
			asked: []string{"/uploads/"}},
		{name: "an upload's root, scoped", prefix: "p", id: id, keys: []string{"/p/uploads/" + id + "/files/a.txt"},
			found: "/p/uploads/" + id + "/files/a.txt", asked: []string{"p//uploads/" + id + "/", "/p/uploads/" + id + "/"}},
		{name: "another upload's root, scoped", prefix: "p", id: id, keys: []string{"/p/uploads/20261203-ffff/files/a.txt"},
			asked: []string{"p//uploads/" + id + "/", "/p/uploads/" + id + "/", "/p//uploads/" + id + "/"}},
		{name: "a tree S3 denies, then one that holds an object", prefix: "p", deny: []string{"/p/"},
			keys:  []string{"p//uploads/x/manifest.json.gz"},
			found: "p//uploads/x/manifest.json.gz", asked: []string{"p//uploads/"}},
		{name: "the trees S3 denies", prefix: "p", deny: []string{"/p/"},
			denied: []string{"/p/uploads/", "/p//uploads/"}, asked: []string{"p//uploads/", "/p/uploads/", "/p//uploads/"}},
		{name: "a look that fails", prefix: "p", fail: []string{"/p/uploads/"}, keys: []string{"/p//uploads/x/m"},
			err: true, asked: []string{"p//uploads/", "/p/uploads/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &preFloorLister{keys: tc.keys, deny: tc.deny, fail: tc.fail}
			r := CheckPreFloor(context.Background(), l, "b", tc.prefix, tc.id)
			if tc.found != "" {
				wantPreFloorRefusal(t, r.Found, tc.found)
			} else if r.Found != nil {
				t.Fatalf("Found = %v, want none", r.Found)
			}
			var denied []string
			for _, d := range r.Denied {
				denied = append(denied, d.Prefix)
			}
			if !slices.Equal(denied, tc.denied) {
				t.Errorf("Denied = %q, want %q", denied, tc.denied)
			}
			if (r.Err != nil) != tc.err {
				t.Errorf("Err = %v, want an error: %v", r.Err, tc.err)
			}
			if !slices.Equal(l.asked, tc.asked) {
				t.Errorf("listed %q, want %q", l.asked, tc.asked)
			}
		})
	}
	if r := CheckPreFloor(context.Background(), nil, "b", "p", ""); r.Found != nil || r.Err != nil || r.Denied != nil {
		t.Errorf("CheckPreFloor with no client = %+v, want nothing", r)
	}
}

// TestPreFloorCheck_Judge pins what each kind of command does with the look
// (#3167, the design approved on the issue): a failed look refuses every
// command; what is found refuses a command that destroys or writes, and is
// a warning to one that passes over it; and a look S3 denied refuses a
// command that destroys, naming the grant, unless it may leave the trees
// unchecked, when it says it left them, and is a warning to any other. The
// unknown never authorizes a deletion (#3211's rule J).
func TestPreFloorCheck_Judge(t *testing.T) {
	found := CheckPreFloor(context.Background(), &preFloorLister{keys: []string{"/p/uploads/u/manifest.json.gz"}}, "b", "p", "")
	denied := CheckPreFloor(context.Background(), &preFloorLister{deny: []string{"/p/"}}, "b", "p", "")
	failed := PreFloorCheck{Err: errors.New("list failed")}
	for _, tc := range []struct {
		name    string
		r       PreFloorCheck
		mode    PreFloorMode
		flag    string
		allowed bool
		refusal string // a substring of the refusal, "" for none
		warning string // a substring of the one warning, "" for none
	}{
		{name: "nothing, destroys", mode: PreFloorDestroys},
		{name: "nothing, passes over", mode: PreFloorPassesOver},
		{name: "failed, destroys", r: failed, mode: PreFloorDestroys, refusal: "list failed"},
		{name: "failed, writes", r: failed, mode: PreFloorWrites, refusal: "list failed"},
		{name: "failed, passes over", r: failed, mode: PreFloorPassesOver, refusal: "list failed"},
		{name: "found, destroys", r: found, mode: PreFloorDestroys, refusal: floor.Message},
		{name: "found, destroys with the flag", r: found, mode: PreFloorDestroys, flag: "--allow-unreadable", allowed: true,
			refusal: floor.Message},
		{name: "found, writes", r: found, mode: PreFloorWrites, refusal: floor.Message},
		{name: "found, passes over", r: found, mode: PreFloorPassesOver, warning: floor.Message},
		{name: "denied, destroys", r: denied, mode: PreFloorDestroys,
			refusal: "Nothing was changed. Allow s3:ListBucket on s3://b for the prefixes /p/uploads/ and /p//uploads/"},
		{name: "denied, destroys, the flag not given", r: denied, mode: PreFloorDestroys, flag: "--allow-unreadable",
			refusal: "or re-run with --allow-unreadable to leave them unchecked"},
		{name: "denied, destroys with the flag", r: denied, mode: PreFloorDestroys, flag: "--allow-unreadable", allowed: true,
			warning: "s3://b//p/uploads/ and s3://b//p//uploads/ were not checked for an upload a release before v0.58.0 " +
				"stored there (--allow-unreadable)"},
		{name: "denied, writes", r: denied, mode: PreFloorWrites, warning: "couldn't be checked: S3 denied the listing"},
		{name: "denied, passes over", r: denied, mode: PreFloorPassesOver, warning: "couldn't be checked: S3 denied the listing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings, err := tc.r.Judge(tc.mode, tc.flag, tc.allowed)
			switch {
			case tc.refusal == "" && err != nil:
				t.Fatalf("Judge = %v, want no refusal", err)
			case tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
				t.Fatalf("Judge = %v, want a refusal containing %q", err, tc.refusal)
			}
			if tc.refusal != "" && len(warnings) > 0 {
				t.Errorf("a refusal warned %q too", warnings)
			}
			switch {
			case tc.warning == "" && len(warnings) > 0:
				t.Errorf("warnings = %q, want none", warnings)
			case tc.warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warning) ||
				!strings.HasPrefix(warnings[0], "⚠️  ")):
				t.Errorf("warnings = %q, want one containing %q", warnings, tc.warning)
			}
			var d *PreFloorDeniedError
			if errors.As(err, &d) && (IsNotFound(err) || floor.Refused(err)) {
				t.Errorf("a denied look's refusal %v is a not-found or the floor's", err)
			}
		})
	}
}

// TestPreFloorListed pins the refusal of a key a listing found in a tree
// where a release before v0.58.0 stored uploads, as scuttle lists all of a
// prefix: under the prefix, below it, or at a bucket root. A canonical key,
// and one an upload's file path spells with an uploads segment, aren't.
func TestPreFloorListed(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		want string
	}{
		{keys: []string{"p/uploads/u/manifest.json.gz", "p/uploads/u/files/uploads/a"}},
		{keys: []string{"p/uploads/u/manifest.json.gz", "p//uploads/v/manifest.json.gz"}, want: "p//uploads/v/manifest.json.gz"},
		{keys: []string{"p/q//uploads/v/shard-0/chunk-0.tar.zst"}, want: "p/q//uploads/v/shard-0/chunk-0.tar.zst"},
		{keys: []string{"/uploads/v/manifest.json.gz"}, want: "/uploads/v/manifest.json.gz"},
		{keys: []string{"/p/uploads/v/manifest.json.gz"}, want: "/p/uploads/v/manifest.json.gz"},
		{keys: []string{"/p//uploads/v/files/a"}, want: "/p//uploads/v/files/a"},
		{keys: []string{"/p/notes.txt"}},
		// #3168: under a spelling of a prefix that isn't its canonical one,
		// where a release before v0.58.0 stored the uploads of the prefix as
		// it was given.
		{keys: []string{"x/uploads/u/files/a", "x//y/uploads/v/manifest.json.gz"}, want: "x//y/uploads/v/manifest.json.gz"},
		{keys: []string{"x/./y/uploads/v/files/a"}, want: "x/./y/uploads/v/files/a"},
		{keys: []string{"./uploads/v/manifest.json.gz"}, want: "./uploads/v/manifest.json.gz"},
		{keys: []string{"p/../q/uploads/v/shard-0/chunk-0.tar.zst"}, want: "p/../q/uploads/v/shard-0/chunk-0.tar.zst"},
		{keys: []string{"x/uploads/u/files/a/./uploads/b"}, want: "x/uploads/u/files/a/./uploads/b"},
		{keys: []string{"x/y/uploads", "x/./y/notes.txt"}},
		{},
	} {
		err := PreFloorListed("b", tc.keys)
		if tc.want == "" {
			if err != nil {
				t.Errorf("PreFloorListed(%q) = %v, want nil", tc.keys, err)
			}
			continue
		}
		wantPreFloorRefusal(t, err, tc.want)
	}
}

// TestPreFloorUpload pins a read by ID whose canonical keys all missed
// (#3167): nothing in the upload's roots in the trees leaves the not-found
// it was; what is there is the floor's refusal; a failed look is its error;
// and a look S3 denied is neither a not-found nor the floor's refusal, but
// says the upload isn't where this release reads it and names the grant.
func TestPreFloorUpload(t *testing.T) {
	const id = "20261203-a1b2c3d4e5f60718"
	notFound := &types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
	ctx := context.Background()
	if err := PreFloorUpload(ctx, &preFloorLister{}, "b", "p", id, notFound); err != nil {
		t.Errorf("PreFloorUpload of nothing there = %v, want nil", err)
	}
	wantPreFloorRefusal(t, PreFloorUpload(ctx, &preFloorLister{keys: []string{"p//uploads/" + id + "/manifest.json.gz"}}, "b", "p", id,
		notFound), "p//uploads/"+id+"/manifest.json.gz")
	if err := PreFloorUpload(ctx, &preFloorLister{fail: []string{"p//"}}, "b", "p", id, notFound); err == nil ||
		!strings.Contains(err.Error(), "connection reset") || IsNotFound(err) {
		t.Errorf("PreFloorUpload of a failed look = %v, want its error", err)
	}
	err := PreFloorUpload(ctx, &preFloorLister{deny: []string{"/p/"}}, "b", "p", id, notFound)
	var u *PreFloorUnreadError
	if !errors.As(err, &u) || !IsPreFloorUnread(err) || IsNotFound(err) || floor.Refused(err) {
		t.Fatalf("PreFloorUpload of a denied look = %v, want a *PreFloorUnreadError that is no not-found", err)
	}
	for _, want := range []string{"upload " + id + " isn't stored where this release reads it", "couldn't be checked",
		"Allow s3:ListBucket on s3://b for the prefixes /p/uploads/" + id + "/ and /p//uploads/" + id + "/"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("PreFloorUpload = %v, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "not found") {
		t.Errorf("PreFloorUpload = %v, which says not found", err)
	}
	if line := u.Unchecked("--allow-unreadable"); !strings.Contains(line, "were not checked") ||
		!strings.Contains(line, "(--allow-unreadable). Allow s3:ListBucket") {
		t.Errorf("Unchecked = %q", line)
	}
}

// TestPreFloorCheck_Held pins the reason a command that keeps what it would
// act on gives (budget reconcile, #3167).
func TestPreFloorCheck_Held(t *testing.T) {
	ctx := context.Background()
	if got := CheckPreFloor(ctx, &preFloorLister{}, "b", "p", "").Held(); got != "" {
		t.Errorf("Held of nothing = %q", got)
	}
	if got := (PreFloorCheck{Err: errors.New("x")}).Held(); got != "" {
		t.Errorf("Held of a failed look = %q", got)
	}
	if got := CheckPreFloor(ctx, &preFloorLister{keys: []string{"/p/uploads/u/m"}}, "b", "p", "").Held(); !strings.Contains(got,
		floor.Message) || !strings.Contains(got, "s3://b//p/uploads/u/m") {
		t.Errorf("Held of what is found = %q", got)
	}
	if got := CheckPreFloor(ctx, &preFloorLister{deny: []string{"/p/"}}, "b", "p", "").Held(); !strings.Contains(got,
		"couldn't be checked") || !strings.Contains(got, "Allow s3:ListBucket") {
		t.Errorf("Held of a denied look = %q", got)
	}
}

// TestPreFloorCheck_EveryDenialNamesTheGrant pins the #3167 review: a look
// S3 denied names the grant that answers it, s3:ListBucket on the exact
// prefixes, in every mode and in every message, the warning of a command
// that goes on included. Only a destroyer's refusal and a read's did, so a
// fleet writer's cycle warned every cycle of a denial its operator couldn't
// tell how to end.
func TestPreFloorCheck_EveryDenialNamesTheGrant(t *testing.T) {
	ctx := context.Background()
	const grant = "Allow s3:ListBucket on s3://b for the prefixes /p/uploads/ and /p//uploads/"
	denied := CheckPreFloor(ctx, &preFloorLister{deny: []string{"/p/"}}, "b", "p", "")
	var lines []string
	for _, tc := range []struct {
		mode    PreFloorMode
		flag    string
		allowed bool
	}{
		{PreFloorDestroys, "", false}, {PreFloorDestroys, "--allow-unreadable", false},
		{PreFloorDestroys, "--allow-unreadable", true}, {PreFloorWrites, "", false}, {PreFloorPassesOver, "", false},
	} {
		warnings, err := denied.Judge(tc.mode, tc.flag, tc.allowed)
		if err != nil {
			warnings = append(warnings, err.Error())
		}
		if len(warnings) != 1 {
			t.Fatalf("Judge(%v, %q, %v) = %q, %v: want one message", tc.mode, tc.flag, tc.allowed, warnings, err)
		}
		lines = append(lines, warnings[0])
	}
	lines = append(lines, denied.Held())
	const id = "20270101-3167a1b2c3d4e5f6"
	err := PreFloorUpload(ctx, &preFloorLister{deny: []string{"/p/"}}, "b", "p", id, errors.New("NoSuchKey"))
	var u *PreFloorUnreadError
	if !errors.As(err, &u) {
		t.Fatalf("PreFloorUpload = %v", err)
	}
	idGrant := "Allow s3:ListBucket on s3://b for the prefixes /p/uploads/" + id + "/ and /p//uploads/" + id + "/"
	for _, line := range lines {
		if !strings.Contains(line, grant) {
			t.Errorf("%q doesn't name the grant %q", line, grant)
		}
	}
	for _, line := range []string{err.Error(), u.Unchecked("--allow-unreadable")} {
		if !strings.Contains(line, idGrant) {
			t.Errorf("%q doesn't name the grant %q", line, idGrant)
		}
	}
}

// TestCheckOtherSpellings pins CheckOldLayouts' look under the other
// spellings (checkOtherSpellings, #3168 D2): one LIST of one key in the
// upload's root under each other spelling of the prefix (OtherSpellings),
// or in the uploads/ tree under each for no ID. What it finds is the floor's
// refusal, naming it, which a destroyer refuses on; a look S3 denies is kept,
// which a destroyer refuses on unless it may leave it unchecked; a failed
// one stops it; and nothing found is nothing refused.
func TestCheckOtherSpellings(t *testing.T) {
	const id = "20261203-a1b2c3d4e5f60718"
	ctx := context.Background()
	l := &preFloorLister{keys: []string{"x/y/uploads/" + id + "/files/a"}}
	r := checkOtherSpellings(ctx, l, "b", "x/y", id)
	if r.Found != nil || r.Err != nil || len(r.Denied) != 0 {
		t.Fatalf("a look with nothing under another spelling = %+v, want nothing", r)
	}
	want := []string{"./x/y/uploads/" + id + "/", "x/y/./uploads/" + id + "/", "x//y/uploads/" + id + "/",
		"x/./y/uploads/" + id + "/"}
	if !slices.Equal(l.asked, want) {
		t.Errorf("asked %q, want %q", l.asked, want)
	}
	l = &preFloorLister{}
	checkOtherSpellings(ctx, l, "b", "", "")
	if want := []string{"./uploads/"}; !slices.Equal(l.asked, want) {
		t.Errorf("at the bucket root, asked %q, want %q", l.asked, want)
	}

	for _, key := range []string{"x//y/uploads/" + id + "/manifest.json.gz", "x/./y/uploads/" + id + "/files/a",
		"./x/y/uploads/" + id + "/shard-0/chunk-0.tar.zst"} {
		r := checkOtherSpellings(ctx, &preFloorLister{keys: []string{key}}, "b", "x/y", id)
		wantPreFloorRefusal(t, r.Found, key)
		_, err := r.Judge(PreFloorDestroys, "--allow-unreadable", true)
		wantPreFloorRefusal(t, err, key)
	}
	r = checkOtherSpellings(ctx, &preFloorLister{keys: []string{"x//y/uploads/other/manifest.json.gz"}}, "b", "x/y", id)
	if r.Found != nil {
		t.Errorf("another upload's root under another spelling = %v, want nothing of this one", r.Found)
	}

	r = checkOtherSpellings(ctx, &preFloorLister{deny: []string{"x//y/"}}, "b", "x/y", id)
	if r.Found != nil || r.Err != nil || len(r.Denied) != 1 || r.Denied[0].Prefix != "x//y/uploads/"+id+"/" {
		t.Fatalf("a denied look = %+v, want its one root denied", r)
	}
	if _, err := r.Judge(PreFloorDestroys, "--allow-unreadable", false); err == nil {
		t.Error("a destroyer went on past a look S3 denied")
	}
	if _, err := r.Judge(PreFloorDestroys, "--allow-unreadable", true); err != nil {
		t.Errorf("a destroyer allowed to leave it unchecked refused: %v", err)
	}
	r = checkOtherSpellings(ctx, &preFloorLister{fail: []string{"x//y/"}}, "b", "x/y", id)
	if r.Err == nil || !strings.Contains(r.Err.Error(), "connection reset") {
		t.Errorf("a failed look = %+v, want its error", r)
	}
	if r := checkOtherSpellings(ctx, nil, "b", "x/y", id); r.Found != nil || r.Err != nil || len(r.Denied) != 0 {
		t.Errorf("a nil client looked: %+v", r)
	}
}

// TestCheckOldLayouts pins the one look a command makes before it acts on an
// upload root that no manifest there accounts for (#3251 delta review): in
// the upload's root in each pre-floor tree (CheckPreFloor) and under each
// other spelling of the prefix (checkOtherSpellings), so what either finds,
// or a failed look in either, ends it, and the roots S3 denies in both are
// kept. The resume looked under the other spellings alone, so a manifest in
// p//uploads/<id>/ didn't stop it.
func TestCheckOldLayouts(t *testing.T) {
	const id = "20261203-a1b2c3d4e5f60718"
	ctx := context.Background()
	l := &preFloorLister{}
	if r := CheckOldLayouts(ctx, l, "b", "x/y", id); r.Found != nil || r.Err != nil || len(r.Denied) != 0 {
		t.Fatalf("a look with nothing anywhere = %+v, want nothing", r)
	}
	want := []string{"x/y//uploads/" + id + "/", "/x/y/uploads/" + id + "/", "/x/y//uploads/" + id + "/",
		"./x/y/uploads/" + id + "/", "x/y/./uploads/" + id + "/", "x//y/uploads/" + id + "/", "x/./y/uploads/" + id + "/"}
	if !slices.Equal(l.asked, want) {
		t.Errorf("asked %q, want %q", l.asked, want)
	}

	for _, key := range []string{"x/y//uploads/" + id + "/manifest.json.gz", "/x/y/uploads/" + id + "/files/a",
		"x//y/uploads/" + id + "/manifest.json.gz", "./x/y/uploads/" + id + "/shard-0/chunk-0.tar.zst"} {
		r := CheckOldLayouts(ctx, &preFloorLister{keys: []string{key}}, "b", "x/y", id)
		wantPreFloorRefusal(t, r.Found, key)
	}
	r := CheckOldLayouts(ctx, &preFloorLister{deny: []string{"x/y//", "x//y/"}}, "b", "x/y", id)
	if r.Found != nil || r.Err != nil || len(r.Denied) != 2 || r.Denied[0].Prefix != "x/y//uploads/"+id+"/" ||
		r.Denied[1].Prefix != "x//y/uploads/"+id+"/" {
		t.Fatalf("a look S3 denied in a tree and under a spelling = %+v, want both roots denied", r)
	}
	for _, fail := range []string{"/x/y/", "x/./y/"} {
		if r := CheckOldLayouts(ctx, &preFloorLister{fail: []string{fail}}, "b", "x/y", id); r.Err == nil {
			t.Errorf("a failed look under %s = %+v, want its error", fail, r)
		}
	}
	if r := CheckOldLayouts(ctx, nil, "b", "x/y", id); r.Found != nil || r.Err != nil || len(r.Denied) != 0 {
		t.Errorf("a nil client looked: %+v", r)
	}
}
