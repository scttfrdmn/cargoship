package fleet

import (
	"context"
	"encoding/json"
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
// (manifest.RefuseUsedUploadID). A look its policy denies isn't answered,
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
