package fleet

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// listRecorder answers every listing with no key, and records the prefix
// of each.
type listRecorder struct{ prefixes []string }

func (l *listRecorder) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output,
	error) {
	l.prefixes = append(l.prefixes, aws.ToString(in.Prefix))
	return &s3.ListObjectsV2Output{}, nil
}

// TestWriterIAMPolicy_ListsEveryTreeTheWriterLooksIn is the guard that a
// writer's looks and its policy's grant can't drift apart (#3167 review).
// A writer looks in the trees where a release before v0.58.0 stored the
// uploads of its prefix (manifest.CheckPreFloor, of the prefix and of an
// upload's roots there), and in its upload's root before it writes
// (manifest.RefuseUsedUploadID), there and, #3251 delta review, under the
// other spellings of its prefix (manifest.CheckOldLayouts). A look its policy denies isn't answered,
// and the agent warns of it every cycle, so the ListBucket grant must
// match every prefix they list, as IAM's StringLike matches s3:prefix:
// "*" matches any run of characters, "/" included.
func TestWriterIAMPolicy_ListsEveryTreeTheWriterLooksIn(t *testing.T) {
	const bucket, id = "fleet-bucket", "20270101-3167a1b2c3d4e5f6"
	for _, tc := range []struct{ name, prefix string }{
		{"a fleet at the bucket root", "writers/w1"},
		{"a writer under its base", "backups/writers/w1"},
		{"a nested base", "org/team/backups/writers/w1"},
		{"the whole bucket", ""},
	} {
		for _, writeOnly := range []bool{true, false} {
			policy, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket, DataPrefix: tc.prefix, WriteOnly: writeOnly})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			ctx := context.Background()
			l := &listRecorder{}
			if r := manifest.CheckPreFloor(ctx, l, bucket, tc.prefix, ""); r.Err != nil {
				t.Fatal(r.Err)
			}
			if r := manifest.CheckPreFloor(ctx, l, bucket, tc.prefix, id); r.Err != nil {
				t.Fatal(r.Err)
			}
			if err := manifest.RefuseUsedUploadID(ctx, l, bucket, tc.prefix, id); err != nil {
				t.Fatal(err)
			}
			if len(l.prefixes) < 2*len(manifest.PreFloorTrees(tc.prefix))+1 {
				t.Fatalf("%s: the looks listed %q, fewer than the trees", tc.name, l.prefixes)
			}
			for _, p := range l.prefixes {
				if !mayList(t, policy, "arn:aws:s3:::"+bucket, p) {
					t.Errorf("%s (write-only %v): the writer's policy doesn't let it list %q, which its look lists",
						tc.name, writeOnly, p)
				}
			}
		}
	}
}

// mayList reports whether policy lets its holder s3:ListBucket bucketARN
// with the prefix prefix, as IAM decides it: some Allow names the action
// and the bucket, and its s3:prefix StringLike condition, if any, matches
// prefix, and no Deny does. A condition of another kind fails t, as it
// needs a real evaluator.
func mayList(t *testing.T, policy, bucketARN, prefix string) bool {
	t.Helper()
	var doc struct {
		Statement []struct {
			Effect    string
			Action    []string
			Resource  policyResource
			Condition map[string]map[string][]string
		}
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	allowed := false
	for _, s := range doc.Statement {
		if !hasAll(s.Action, "s3:ListBucket") || !matchesAny(s.Resource, bucketARN) {
			continue
		}
		if !conditionMet(t, s.Condition, prefix) {
			continue
		}
		if s.Effect == "Deny" {
			return false
		}
		allowed = true
	}
	return allowed
}

// matchesAny reports whether one of patterns matches resource (iamGlob).
func matchesAny(patterns []string, resource string) bool {
	for _, p := range patterns {
		if iamGlob(p, resource) {
			return true
		}
	}
	return false
}

// conditionMet reports whether a ListBucket statement's condition, cond,
// holds for a listing of prefix: none always does, and a StringLike on
// s3:prefix does when one of its values matches.
func conditionMet(t *testing.T, cond map[string]map[string][]string, prefix string) bool {
	t.Helper()
	if len(cond) == 0 {
		return true
	}
	if len(cond) != 1 || len(cond["StringLike"]) != 1 || cond["StringLike"]["s3:prefix"] == nil {
		t.Fatalf("a ListBucket condition other than StringLike on s3:prefix needs a real evaluator: %v", cond)
	}
	return matchesAny(cond["StringLike"]["s3:prefix"], prefix)
}

// TestWriterIAMPolicy_TheRootedTwinIsAStatementOfItsOwn pins the grant of
// the listing of the writer's subtree's rooted twin (#3250 review) as a
// statement of its own, WriterListPreFloorTrees, right after the writer's
// own listing, WriterListOwnPrefix, which is as it was before v0.58.0. A
// policy made before lacks that statement alone, so the warning of a look
// it denies names it, to add with nothing else changed. It grants
// s3:ListBucket on the bucket, of the rooted twin alone, and the policy
// without it lets the writer list none of the rooted trees it looks in.
func TestWriterIAMPolicy_TheRootedTwinIsAStatementOfItsOwn(t *testing.T) {
	const bucket, id = "fleet-bucket", "20270101-3167a1b2c3d4e5f6"
	type stmt struct {
		Sid       string
		Effect    string
		Action    []string
		Resource  policyResource
		Condition map[string]map[string][]string
	}
	for _, p := range []string{"writers/w1", "backups/writers/w1", "org/team/backups/writers/w1", ""} {
		for _, kms := range []string{"", "arn:aws:kms:us-west-2:111122223333:key/abcd"} {
			for _, writeOnly := range []bool{true, false} {
				policy, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket, DataPrefix: p, KMSKeyARN: kms,
					WriteOnly: writeOnly})
				if err != nil {
					t.Fatal(err)
				}
				var doc struct {
					Version   string
					Statement []stmt
				}
				if err := json.Unmarshal([]byte(policy), &doc); err != nil {
					t.Fatal(err)
				}
				own, twin := -1, -1
				for i, s := range doc.Statement {
					switch s.Sid {
					case "WriterListOwnPrefix":
						own = i
					case "WriterListPreFloorTrees":
						twin = i
					}
				}
				if own < 0 {
					t.Fatalf("%q: no WriterListOwnPrefix:\n%s", p, policy)
				}
				if p == "" {
					if twin >= 0 || len(doc.Statement[own].Condition) != 0 {
						t.Errorf("the whole bucket's policy lists it all, with no statement of the twin:\n%s", policy)
					}
					continue
				}
				if got := doc.Statement[own].Condition; len(got) != 1 || len(got["StringLike"]) != 1 ||
					!slices.Equal(got["StringLike"]["s3:prefix"], []string{p + "/*"}) {
					t.Errorf("%q: the writer's own listing is of %v, not of %s/* alone, as before v0.58.0", p, got, p)
				}
				if twin != own+1 {
					t.Fatalf("%q (write-only %v, kms %q): the twin's statement is at %d, not right after the "+
						"writer's own listing, at %d:\n%s", p, writeOnly, kms, twin, own, policy)
				}
				want := stmt{Sid: "WriterListPreFloorTrees", Effect: "Allow", Action: []string{"s3:ListBucket"},
					Resource:  policyResource{"arn:aws:s3:::" + bucket},
					Condition: map[string]map[string][]string{"StringLike": {"s3:prefix": {"/" + p + "/*"}}}}
				if got := doc.Statement[twin]; !reflect.DeepEqual(got, want) {
					t.Errorf("%q: the twin's statement is %+v, want %+v", p, got, want)
				}

				doc.Statement = slices.Delete(doc.Statement, twin, twin+1)
				without, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				for _, tree := range manifest.PreFloorTrees(p) {
					for _, look := range []string{tree, tree + id + "/"} {
						if strings.HasPrefix(look, "/") && mayList(t, string(without), "arn:aws:s3:::"+bucket, look) {
							t.Errorf("%q: without the twin's statement the policy still lists %q: it isn't the "+
								"one grant of it", p, look)
						}
					}
				}
			}
		}
	}
}
