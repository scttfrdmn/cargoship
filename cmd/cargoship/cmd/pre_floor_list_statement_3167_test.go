package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// The #3250 review: the way on from a look S3 denied a fleet writer in the
// trees where a release before v0.58.0 stored its uploads rebuilt the
// whole writer policy, with a `ghostship iam-policy` command, from what the
// cycle knows. It doesn't know the writer's --write-only, KMS key or
// region, so the policy it named widened a write-only writer to read its
// data, and dropped the KMS grants. The way now names the one statement
// the writer's policy lacks, to add with nothing else changed.

// addTheStatement is what the way on tells the operator to do.
const addTheStatement = "add this statement to the writer's policy, and change nothing else in it"

// iamStatement is an IAM policy statement as JSON writes it, every element
// the grammar has for a grant, so a statement with one more is seen.
type iamStatement struct {
	Sid         string                         `json:"Sid"`
	Effect      string                         `json:"Effect"`
	Action      []string                       `json:"Action"`
	NotAction   []string                       `json:"NotAction,omitempty"`
	Resource    any                            `json:"Resource"`
	NotResource any                            `json:"NotResource,omitempty"`
	Principal   any                            `json:"Principal,omitempty"`
	Condition   map[string]map[string][]string `json:"Condition,omitempty"`
}

// preFloorPolicyS3 is a client whose role may list what a writer policy
// made before v0.58.0 lets it list, its own prefix, and no rooted one: it
// answers a listing with no key, and S3's AccessDenied to one whose prefix
// starts with "/".
func preFloorPolicyS3(region string) *s3.Client {
	answer := middleware.InitializeMiddlewareFunc("preFloorPolicy", func(_ context.Context, in middleware.InitializeInput,
		_ middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && !strings.HasPrefix(aws.ToString(l.Prefix), "/") {
			return middleware.InitializeOutput{Result: &s3.ListObjectsV2Output{}}, middleware.Metadata{}, nil
		}
		return middleware.InitializeOutput{}, middleware.Metadata{},
			&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	})
	return s3.New(s3.Options{Region: region, APIOptions: []func(*middleware.Stack) error{
		func(st *middleware.Stack) error { return st.Initialize.Add(answer, middleware.Before) },
	}})
}

// statementNamed decodes the statement msg names after addTheStatement,
// failing t when there is none.
func statementNamed(t *testing.T, msg string) (iamStatement, map[string]json.RawMessage) {
	t.Helper()
	i := strings.Index(msg, addTheStatement)
	require.GreaterOrEqual(t, i, 0, "the way on says to add one statement, and change nothing else:\n%s", msg)
	j := strings.Index(msg[i:], "{")
	require.GreaterOrEqual(t, j, 0, "the way on names the statement:\n%s", msg)
	var raw json.RawMessage
	require.NoError(t, json.NewDecoder(strings.NewReader(msg[i+j:])).Decode(&raw), msg)
	var st iamStatement
	var elems map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &st))
	require.NoError(t, json.Unmarshal(raw, &elems))
	return st, elems
}

// policyStatements decodes a policy's statements.
func policyStatements(t *testing.T, policy string) []iamStatement {
	t.Helper()
	var doc struct{ Statement []iamStatement }
	require.NoError(t, json.Unmarshal([]byte(policy), &doc), policy)
	return doc.Statement
}

// TestPreFloorListWay_NamesTheOneStatementToAdd pins the way on from a look
// S3 denied a sync under a writer policy made before v0.58.0 (#3250
// review), for each layout of a writer's prefix the policy drift guard
// covers (TestWriterIAMPolicy_ListsEveryTreeTheWriterLooksIn), for a sync
// of a fleet writer, its cycle, a cycle with no writer ID and a sync with
// none, in each partition's region and in none. It names no command that
// emits a whole policy; it names one statement, to add with nothing else
// changed, which is exactly the one the policy WriterIAMPolicy emits now
// has, write-only or not, in the region's partition; and that statement
// grants s3:ListBucket on the bucket, of the rooted twin alone, and
// nothing else.
func TestPreFloorListWay_NamesTheOneStatementToAdd(t *testing.T) {
	const bucket = "fleet-bucket"
	for _, tc := range []struct{ name, prefix, twin string }{
		{"a --config-url agent, at the bucket root", "writers/w1", "/writers/w1/*"},
		{"a writer under its base", "backups/writers/w1", "/backups/writers/w1/*"},
		{"a nested base", "org/team/backups/writers/w1", "/org/team/backups/writers/w1/*"},
		{"the whole bucket", "", "/*"},
	} {
		for _, rg := range []struct {
			region, partition string
			known             bool
		}{{"us-west-2", "aws", true}, {"cn-north-1", "aws-cn", true}, {"us-gov-west-1", "aws-us-gov", true},
			{"", "aws", false}} {
			for _, who := range []struct {
				name string
				look func() *writerLook
			}{
				{"a fleet writer's sync", func() *writerLook { return writerLookOf("w1") }},
				{"a fleet writer's cycle", func() *writerLook { l := writerLookOf("w1"); l.logged = true; return l }},
				{"a cycle with no writer ID", func() *writerLook { return &writerLook{logged: true} }},
				{"a sync with no writer ID", func() *writerLook { return nil }},
			} {
				t.Run(tc.name+", region "+rg.region+", "+who.name, func(t *testing.T) {
					look := who.look()
					s := syncManifestStore{s3: preFloorPolicyS3(rg.region), bucket: bucket, prefix: tc.prefix, writer: look}
					var err error
					msg := captureStderr(t, func() { err = s.judgePreFloor(context.Background()) })
					require.NoError(t, err, "a sync warns and goes on")
					if look != nil {
						msg += "\n" + look.warning
					}
					require.Contains(t, msg, "couldn't be checked: S3 denied the listing")
					for _, whole := range []string{"iam-policy", "--write-only", "--data-under-base", "in its place",
						"in place of", "default version"} {
						assert.NotContains(t, msg, whole, "the way on rebuilds no whole policy")
					}
					st, elems := statementNamed(t, msg)

					// It grants s3:ListBucket on the bucket, of the rooted twin
					// alone, and nothing else.
					bucketARN := "arn:" + rg.partition + ":s3:::" + bucket
					assert.Equal(t, iamStatement{Sid: "WriterListPreFloorTrees", Effect: "Allow", Action: []string{"s3:ListBucket"},
						Resource: bucketARN, Condition: map[string]map[string][]string{"StringLike": {"s3:prefix": {tc.twin}}}}, st)
					assert.ElementsMatch(t, []string{"Sid", "Effect", "Action", "Resource", "Condition"}, statementElements(elems),
						"no element beyond these")
					if rg.known {
						assert.NotContains(t, msg, "partition", "the region names its partition")
					} else {
						assert.Contains(t, msg, "names the aws partition, as the region is unknown: in another, such as "+
							"aws-cn or aws-us-gov, it names that one")
					}

					// It is the one the policy WriterIAMPolicy emits now has.
					for _, writeOnly := range []bool{true, false} {
						policy, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{Bucket: bucket, DataPrefix: tc.prefix,
							Region: rg.region, WriteOnly: writeOnly})
						require.NoError(t, err)
						stmts := policyStatements(t, policy)
						if tc.prefix == "" {
							// Its listing has no condition, so it grants every
							// prefix, and it adds none.
							for _, ps := range stmts {
								if slices.Contains(ps.Action, "s3:ListBucket") {
									assert.Empty(t, ps.Condition, "the whole bucket's listing")
								}
							}
							continue
						}
						var twins []iamStatement
						for _, ps := range stmts {
							for _, v := range ps.Condition["StringLike"]["s3:prefix"] {
								if strings.HasPrefix(v, "/") {
									twins = append(twins, ps)
								}
							}
						}
						if assert.Len(t, twins, 1, "one statement of the policy grants the rooted twin:\n%s", policy) {
							assert.Equal(t, twins[0], st, "the statement named is the policy's (write-only %v)", writeOnly)
						}
					}
				})
			}
		}
	}
}

// statementElements returns the names of a statement's elements, m's keys.
func statementElements(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestPreFloorListWay_NoStatementForWhatItDoesntGrant pins the way on of a
// look S3 denied outside the rooted twin, as under a policy that doesn't
// let the writer list its own prefix (p//uploads/ is under it): the
// statement isn't the grant that is missing, so no statement is named, and
// the warning names the grant alone.
func TestPreFloorListWay_NoStatementForWhatItDoesntGrant(t *testing.T) {
	answer := middleware.InitializeMiddlewareFunc("denyAll", func(context.Context, middleware.InitializeInput,
		middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		return middleware.InitializeOutput{}, middleware.Metadata{},
			&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	})
	c := s3.New(s3.Options{Region: "us-west-2", APIOptions: []func(*middleware.Stack) error{
		func(st *middleware.Stack) error { return st.Initialize.Add(answer, middleware.Before) },
	}})
	look := writerLookOf("w1")
	s := syncManifestStore{s3: c, bucket: "b", prefix: "writers/w1", writer: look}
	var err error
	_ = captureStderr(t, func() { err = s.judgePreFloor(context.Background()) })
	require.NoError(t, err)
	assert.Contains(t, look.warning, "Allow s3:ListBucket on s3://b for the prefixes writers/w1//uploads/, "+
		"/writers/w1/uploads/ and /writers/w1//uploads/")
	assert.NotContains(t, look.warning, addTheStatement)
	assert.NotContains(t, look.warning, "iam-policy")
}

// TestPreFloorListWay_TheDocsNameTheStatement pins the docs' way on from the
// denied look (#3250 review): the troubleshooting row and the fleet guide
// name the one statement, to add with nothing else changed, as the warning
// does, and no command that emits a whole policy in place of the writer's.
func TestPreFloorListWay_TheDocsNameTheStatement(t *testing.T) {
	docs := filepath.Join("..", "..", "..", "docs")
	for _, c := range []struct{ file, passage, end string }{
		{filepath.Join("reference", "troubleshooting.md"), "| `… couldn't be checked: S3 denied the listing (…)`", "\n"},
		{filepath.Join("enterprise", "ghost-ship.md"), "- `s3:ListBucket`, scoped to its own prefix", "\n- "},
	} {
		page, err := os.ReadFile(filepath.Join(docs, c.file))
		require.NoError(t, err)
		i := strings.Index(string(page), c.passage)
		require.GreaterOrEqual(t, i, 0, "%s has the passage %q", c.file, c.passage)
		passage := string(page[i+len(c.passage):])
		if end := strings.Index(passage, c.end); end >= 0 {
			passage = passage[:end]
		}
		for _, whole := range []string{"iam-policy", "in place of", "in its place", "default version"} {
			assert.NotContains(t, passage, whole, "%s: no whole policy in place of the writer's", c.file)
		}
		assert.Contains(t, passage, "change nothing else in it", c.file)
		assert.Contains(t, passage, `"Sid": "WriterListPreFloorTrees"`, c.file)
		assert.Contains(t, passage, `"Action": ["s3:ListBucket"]`, c.file)
		assert.Contains(t, passage, `"s3:prefix": ["/`, c.file)
	}
}
