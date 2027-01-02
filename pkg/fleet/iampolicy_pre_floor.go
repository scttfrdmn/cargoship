package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// preFloorListSid is the Sid of the writer policy's statement that lists
// the rooted twin of the writer's subtree (preFloorList). IAM takes a Sid
// once in a policy, and no writer policy before v0.58.0 has this one, so
// the statement can be added to such a policy as it is.
const preFloorListSid = "WriterListPreFloorTrees"

// preFloorList is the statement of a writer policy that lets the writer
// list /p/, the rooted twin of its subtree p, in bucketARN (#3167 review).
// It holds the trees where a release before v0.58.0 stored the uploads of
// p and no release since writes, p//uploads/ aside, which the writer's own
// listing of p/* grants: the writer lists one key in each
// (manifest.CheckPreFloor), to refuse an upload stored there rather than
// take it for absent. A policy without it denied that look, and the agent
// warned of it every cycle. It is a listing alone: nothing grants a read or
// a write under /p/. For no p, the listing of the whole bucket, "/*".
func preFloorList(bucketARN, p string) statement {
	twin := "/*"
	if p != "" {
		twin = "/" + p + "/*"
	}
	return statement{
		Sid:       preFloorListSid,
		Effect:    "Allow",
		Action:    []string{"s3:ListBucket"},
		Resource:  resources{bucketARN},
		Condition: map[string]condKeys{"StringLike": {"s3:prefix": {twin}}},
	}
}

// otherSpellingsListSid is the Sid of the writer policy's statement that
// lists the uploads/ trees under the other spellings of the writer's
// subtree (otherSpellingsList).
const otherSpellingsListSid = "WriterListOtherSpellings"

// otherSpellingsList is the statement of a writer policy that lets the
// writer list, in bucketARN, the uploads/ tree under each spelling of its
// subtree p other than p itself (manifest.OtherSpellings) that its own
// listing of p/* doesn't grant, as ./p/uploads/ or x//y/uploads/ for p
// x/y (#3251 delta review). A release before v0.58.0 wrote an upload under
// whichever spelling of its prefix it was given, so the writer's check that
// a new version's ID is unused lists one key of the ID's root in each
// (manifest.RefuseUsedUploadID, the one look, manifest.CheckOldLayouts). A
// policy without it denies those listings, which the check passes without
// a word, so each cycle makes requests S3 refuses. It is a listing alone:
// nothing grants a read or a write there. p isn't "".
func otherSpellingsList(bucketARN, p string) statement {
	var prefixes []string
	for _, s := range manifest.OtherSpellings(p) {
		if tree := manifest.UploadsPrefix(s); !strings.HasPrefix(tree, p+"/") {
			prefixes = append(prefixes, tree+"*")
		}
	}
	return statement{
		Sid:       otherSpellingsListSid,
		Effect:    "Allow",
		Action:    []string{"s3:ListBucket"},
		Resource:  resources{bucketARN},
		Condition: map[string]condKeys{"StringLike": {"s3:prefix": prefixes}},
	}
}

// PreFloorListStatement returns, as one line of JSON, the statement of the
// policy WriterIAMPolicy emits for o that lets the writer list the rooted
// twin of its data prefix, /<prefix>/ (#3167 review), and whether the
// partition its ARN names is known. A writer policy made before v0.58.0
// lacks that statement alone: added to such a policy, with nothing else in
// it changed, it grants the writer the look it was denied, and nothing
// more. Its ARN is in the partition of o.KMSKeyARN or o.Region, as the
// policy's is; with neither, or a region in none of AWS's partitions, it is
// aws, and the partition isn't known. For o with no data prefix, whose
// policy lists the whole bucket and adds no such statement, it is the
// listing of "/*", which that policy grants. Options WriterIAMPolicy
// refuses are refused.
func PreFloorListStatement(o WriterPolicyOptions) (statementJSON string, partitionKnown bool, err error) {
	part, err := policyInputs(o)
	if err != nil {
		return "", false, err
	}
	_, known := regionPartition(o.Region)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(preFloorList("arn:"+part.id+":s3:::"+o.Bucket, strings.Trim(o.DataPrefix, "/"))); err != nil {
		return "", false, fmt.Errorf("marshal IAM statement: %w", err)
	}
	return strings.TrimSpace(b.String()), known || o.KMSKeyARN != "", nil
}
