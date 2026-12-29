// Package fleet holds provisioning and control-plane helpers for running
// CargoShip as a fleet of writer-isolated agents ("ghostships", #604). It builds
// on the writer-isolation primitives in pkg/pipeline (#520).
package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// iamPolicyVersion is the fixed AWS IAM policy language version.
const iamPolicyVersion = "2012-10-17"

// sseKMSKeyCondition is the S3 condition key that holds the KMS key a write
// stores its object under (#2884).
const sseKMSKeyCondition = "s3:x-amz-server-side-encryption-aws-kms-key-id"

// ErrInvalidKMSKeyARN is the error, wrapped, of a WriterPolicyOptions.KMSKeyARN
// that isn't a KMS key ARN (#1651).
var ErrInvalidKMSKeyARN = errors.New("not a KMS key ARN")

// kmsAliasARN matches a KMS alias ARN.
var kmsAliasARN = regexp.MustCompile(`^arn:aws(-[a-z]+)*:kms:[^:]*:[^:]*:alias/`)

// checkKMSKeyARN refuses a KMS key ARN the policy's KMS statements can't
// grant (#1651). They name the key as their resource, and IAM matches a key
// by its key ARN alone, so a key id, an alias or "not-an-arn" there grants
// no key, and every SSE-KMS write the writer makes is denied.
func checkKMSKeyARN(arn string) error {
	switch {
	case encryption.IsKeyARN(arn): // in any partition, as trust_manifest_keys takes one (#2430 review)
		return nil
	case kmsAliasARN.MatchString(arn):
		return fmt.Errorf("%w: %q is an alias ARN, and a policy's resource matches a key by its key ARN only, "+
			"so it would grant no key; pass the key ARN the alias names (aws kms describe-key --key-id %s)",
			ErrInvalidKMSKeyARN, arn, arn)
	}
	return fmt.Errorf("%w: %q: a writer policy grants the key by its ARN, arn:aws:kms:REGION:ACCOUNT:key/KEY-ID "+
		"(aws kms describe-key --key-id ID-OR-ALIAS prints it)", ErrInvalidKMSKeyARN, arn)
}

// policyDoc / statement are minimal emit-only IAM policy types. The parse-side
// structs in pkg/aws/access are unexported and drop Action/Resource, so they
// cannot be reused to marshal a usable policy.
type policyDoc struct {
	Version   string      `json:"Version"`
	Statement []statement `json:"Statement"`
}

type statement struct {
	Sid       string              `json:"Sid"`
	Effect    string              `json:"Effect"`
	Action    []string            `json:"Action"`
	Resource  resources           `json:"Resource"`
	Condition map[string]condKeys `json:"Condition,omitempty"`
}

// resources is a statement's Resource: one ARN is written as a string, as
// every statement had it before #1561, and several as a list.
type resources []string

// MarshalJSON writes r as IAM's Resource element: a string for one ARN, a
// list for more.
func (r resources) MarshalJSON() ([]byte, error) {
	if len(r) == 1 {
		return json.Marshal(r[0])
	}
	return json.Marshal([]string(r))
}

// manifestObjectNames are the object names of an upload's manifests, final
// and partial, plaintext and encrypted (#1561): everything a write-only
// writer may read under its uploads prefix.
var manifestObjectNames = []string{
	manifest.ManifestFileNameGZ, manifest.ManifestFileName,
	manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName,
	manifest.PartialManifestFileNameGZ, manifest.PartialEncryptedManifestFileNameGZ,
}

// condKeys is one IAM condition operator's key→values map (e.g.
// {"s3:prefix": ["p/writers/w1/*"]}).
type condKeys map[string][]string

// WriterPolicyOptions configures the emitted writer IAM policy (#520/#613/#614).
type WriterPolicyOptions struct {
	// Bucket is required.
	Bucket string
	// DataPrefix is the writer-scoped data key prefix (build it with
	// pipeline.WriterPrefix); empty scopes objects to the whole bucket.
	DataPrefix string
	// ControlPrefix is the writer's config control prefix (build it with
	// fleet.ControlPrefix); when set the policy adds READ-ONLY GetObject there so the
	// agent can pull its signed config (#614). Empty omits the config-read grant.
	ControlPrefix string
	// KMSKeyARN is the optional fleet customer master key.
	KMSKeyARN string
	// Region is the region the writer's bucket is in. The policy's ARNs are
	// in its AWS partition (#1763): arn:aws-cn:s3:::… for cn-north-1, and so
	// on (PartitionOfRegion). The KMS key ARN's partition, when there is one,
	// must be the same; with no region it is the policy's. With neither, the
	// partition is aws. A region not written as one, in lower case with no
	// spaces, is refused (ErrInvalidRegion).
	Region string
	// WriteOnly emits the strict write-only agent policy (#613): PutObject (plus the
	// PutObjectTagging opt-in chunk tags need, #1077) on the data prefix (no GetObject
	// on data, no AbortMultipartUpload) and, with a KMS key, kms:GenerateDataKey plus
	// kms:Decrypt only when S3 calls it on the writer's behalf (kms:ViaService), which
	// SSE-KMS multipart uploads need (#990). A compromised writer can neither read
	// back, decrypt, nor delete any data. It can read its own uploads' manifest
	// objects (#1561), by their exact names, which name the files it backs up, their
	// sizes and checksums, and the chunks, never a chunk or a file: so it reads back a
	// manifest whose PUT response was lost (#1515), and an agent diffs against what S3
	// holds. The one data object it can read is a file of a direct upload in the
	// layout before #1020 (uploads/<id>/<path>) whose name is exactly one of the
	// manifest names (manifest.json, manifest.json.gz, and the encrypted and partial
	// forms); a current direct upload's files, under uploads/<id>/files/, are denied. An
	// --encrypt-manifest manifest it can't open, without kms:Decrypt of its own, so
	// such an agent diffs against its local manifest cache. When false, the policy
	// is delete-free but grants GetObject on the writer's own prefix (chain re-read)
	// and kms:Decrypt outright (SSE-KMS multipart, and reading back its own
	// encrypted manifests).
	WriteOnly bool
}

// WriterIAMPolicy returns an indented JSON IAM policy granting a single fleet writer
// the least privilege it needs to back up to its own subtree of an S3 bucket, and
// nothing more (#520/#613/#614).
//
// The policy is always deliberately delete-free and cross-writer-free: a
// compromised writer can't delete anything or touch another writer's data. It
// can overwrite its own objects (PutObject carries no if-none-match condition),
// so only S3 Versioning or Object Lock on the bucket keeps their earlier bytes
// (#1254). See WriterPolicyOptions.WriteOnly for the strict variant. With a
// KMS key, a PutObject that stores its object under any other KMS key, the
// AWS managed key aws/s3 included, is denied (#2884); one under no KMS key
// (SSE-S3) isn't.
func WriterIAMPolicy(o WriterPolicyOptions) (string, error) {
	if o.Bucket == "" {
		return "", fmt.Errorf("bucket is required")
	}
	// #1613: every resource below is built from these, unescaped. #1662
	// review: the KMS key ARN too, so key/* granted every key in the account.
	for _, v := range []struct{ what, value string }{
		{"bucket", o.Bucket}, {"data prefix", o.DataPrefix}, {"control prefix", o.ControlPrefix},
		{"KMS key ARN", o.KMSKeyARN},
	} {
		if err := checkIAMMetacharacters(v.what, v.value); err != nil {
			return "", err
		}
	}
	if o.KMSKeyARN != "" {
		if err := checkKMSKeyARN(o.KMSKeyARN); err != nil {
			return "", err
		}
	}
	// #1763: every ARN below named the aws partition, so in aws-cn or
	// aws-us-gov the policy granted no S3 access.
	part, err := policyPartition(o.Region, o.KMSKeyARN)
	if err != nil {
		return "", err
	}
	bucketARN := "arn:" + part.id + ":s3:::" + o.Bucket

	objectResource := bucketARN + "/*"
	var listCond map[string]condKeys
	p := strings.Trim(o.DataPrefix, "/")
	if p != "" {
		objectResource = bucketARN + "/" + p + "/*"
		listCond = map[string]condKeys{
			"StringLike": {"s3:prefix": {p + "/*"}},
		}
	}

	// PutObject authorizes create/upload-part/complete-multipart. PutObjectTagging
	// is what S3 checks for the x-amz-tagging header a chunk carries when the writer
	// opts in to lifecycle tags (tag_chunks / --tag-chunks, #1077); unused
	// otherwise. It can't delete anything and is scoped to the writer's own prefix
	// like PutObject. The non-write-only
	// variant also grants GetObject (HeadObject skip-existing + reading this writer's
	// own manifest chain for incremental sync) and AbortMultipartUpload (clean up its
	// own stale uploads).
	objectActions := []string{"s3:PutObject", "s3:PutObjectTagging"}
	if !o.WriteOnly {
		objectActions = []string{"s3:PutObject", "s3:PutObjectTagging", "s3:GetObject", "s3:AbortMultipartUpload"}
	}

	doc := policyDoc{
		Version: iamPolicyVersion,
		Statement: []statement{
			{
				Sid:      "WriterObjectAccess",
				Effect:   "Allow",
				Action:   objectActions,
				Resource: resources{objectResource},
			},
			{
				// ListBucket is a bucket-ARN action, gated to the writer's subtree
				// so it can enumerate only its own uploads (sync base detection).
				// It covers the writer's uploads/ prefix, so an agent can see
				// that the version it builds on is still stored (#1561), and a
				// missing manifest is a 404, not a 403.
				Sid:       "WriterListOwnPrefix",
				Effect:    "Allow",
				Action:    []string{"s3:ListBucket"},
				Resource:  resources{bucketARN},
				Condition: listCond,
			},
		},
	}

	if o.WriteOnly {
		// #1561: the writer's own manifests, final and partial, plaintext and
		// encrypted, are uploads/<id>/<name> for the six manifestObjectNames,
		// one resource each. An IAM wildcard crosses "/", so uploads/*/<name>
		// also matches any object under an upload whose last segment is
		// exactly <name>. A direct upload's files are uploads/<id>/files/…,
		// which the Deny keeps out. What stays readable is a file of a direct
		// upload in the layout before #1020 (uploads/<id>/<path>, which
		// readers still accept) named exactly one of the six. A chunk
		// (uploads/<id>/shard-<n>/chunk-<m>…) matches none, nor does a file
		// such as k8s/manifest.yaml.
		uploads := bucketARN + "/" + manifest.UploadsPrefix(p)
		read := make(resources, 0, len(manifestObjectNames))
		for _, name := range manifestObjectNames {
			read = append(read, uploads+"*/"+name)
		}
		doc.Statement = append(doc.Statement,
			statement{
				Sid:      "WriterManifestRead",
				Effect:   "Allow",
				Action:   []string{"s3:GetObject"},
				Resource: read,
			},
			statement{
				Sid:      "WriterNoDataRead",
				Effect:   "Deny",
				Action:   []string{"s3:GetObject"},
				Resource: resources{uploads + "*/files/*"},
			})
	}

	if cp := strings.Trim(o.ControlPrefix, "/"); cp != "" {
		doc.Statement = append(doc.Statement, statement{
			// Read-only access to the writer's signed config (#614). GetObject only —
			// the config is operator-written; the agent never writes the control prefix.
			// #1610: on the two objects a writer pulls (PullSignedConfig), by exact
			// key. <cp>/* also granted anything else under the control prefix,
			// such as a fleet whose base is nested under it, data included.
			Sid:    "WriterConfigRead",
			Effect: "Allow",
			Action: []string{"s3:GetObject"},
			Resource: resources{
				bucketARN + "/" + ConfigKey(cp),
				bucketARN + "/" + ConfigSigKey(cp),
			},
		})
	}

	if o.KMSKeyARN != "" {
		// GenerateDataKey for SSE-KMS data and for manifest envelope encryption,
		// which calls KMS directly. Scoped to the one fleet key.
		//
		// #990: Decrypt too, which AWS requires to multipart-upload an SSE-KMS
		// object (S3 decrypts the data key for each part); every chunk over one
		// part is a multipart upload. The non-write-only variant grants it outright
		// (it also reads back its own encrypted manifests). The write-only variant
		// grants it only through S3 (kms:ViaService), so the writer still can't
		// decrypt anything itself, and it can't read any object back to ask S3 to.
		kmsActions := []string{"kms:GenerateDataKey"}
		if !o.WriteOnly {
			kmsActions = []string{"kms:GenerateDataKey", "kms:Decrypt"}
		}
		doc.Statement = append(doc.Statement, statement{
			Sid:      "WriterKMS",
			Effect:   "Allow",
			Action:   kmsActions,
			Resource: resources{o.KMSKeyARN},
		})
		if o.WriteOnly {
			doc.Statement = append(doc.Statement, statement{
				Sid:      "WriterKMSDecryptViaS3",
				Effect:   "Allow",
				Action:   []string{"kms:Decrypt"},
				Resource: resources{o.KMSKeyARN},
				// s3.*.amazonaws.com in every partition, the endpoint's own
				// domain notwithstanding. The AWS KMS Developer Guide
				// (conditions-kms.html, kms:ViaService): "Use the
				// .amazonaws.com suffix of the AWS KMS ViaService name in all
				// AWS partitions." The first #1763 fix wrote
				// s3.*.amazonaws.com.cn in aws-cn, which matched no request, so
				// every SSE-KMS multipart part was denied there.
				Condition: map[string]condKeys{
					"StringLike": {"kms:ViaService": {"s3.*.amazonaws.com"}},
				},
			})
		}
		// #2884: a PutObject under any KMS key but the fleet key is denied.
		// The AWS managed key aws/s3 needs no grant here, as its key policy
		// lets every principal in the account use it through S3, so a config
		// that moved s3_config.kms_key_id to it stored the writer's data where
		// s3:GetObject alone reads it, and nothing refused the write. S3 gives
		// the condition key the key ARN of the key the object is stored under,
		// whether the request names it by its ARN, its key ID or an alias, or
		// names none and the bucket's default encryption does (the S3 User
		// Guide, "Requiring server-side encryption"). A request under no KMS
		// key has no value for it, and StringNotEquals holds of a missing key,
		// so the Null test keeps the deny off an SSE-S3 write: the drop a
		// signed config may make (drop_encryption) still writes. A part or the
		// completion of a multipart upload is judged by its upload's key, or
		// has none; either way the fleet key's uploads pass.
		doc.Statement = append(doc.Statement, statement{
			Sid:      "WriterNoOtherKMSKey",
			Effect:   "Deny",
			Action:   []string{"s3:PutObject"},
			Resource: resources{objectResource},
			Condition: map[string]condKeys{
				"Null":            {sseKMSKeyCondition: {"false"}},
				"StringNotEquals": {sseKMSKeyCondition: {o.KMSKeyARN}},
			},
		})
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal IAM policy: %w", err)
	}
	return string(out), nil
}
