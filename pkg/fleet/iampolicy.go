// Package fleet holds provisioning and control-plane helpers for running
// CargoShip as a fleet of writer-isolated agents ("ghostships", #604). It builds
// on the writer-isolation primitives in pkg/pipeline (#520).
package fleet

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// iamPolicyVersion is the fixed AWS IAM policy language version.
const iamPolicyVersion = "2012-10-17"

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
	Resource  string              `json:"Resource"`
	Condition map[string]condKeys `json:"Condition,omitempty"`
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
	// WriteOnly emits the strict write-only agent policy (#613): PutObject (plus the
	// PutObjectTagging opt-in chunk tags need, #1077) on the data prefix (no GetObject
	// on data, no AbortMultipartUpload) and, with a KMS key, kms:GenerateDataKey plus
	// kms:Decrypt only when S3 calls it on the writer's behalf (kms:ViaService), which
	// SSE-KMS multipart uploads need (#990). A compromised writer can neither read
	// back, decrypt, nor delete any data. It can read its own uploads' manifest
	// objects (#1561), which name the files it backs up, their sizes and checksums,
	// and the chunks, never a chunk or a file: so it reads back a manifest whose PUT
	// response was lost (#1515), and an agent diffs against what S3 holds. An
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
// (#1254). See WriterPolicyOptions.WriteOnly for the strict variant.
func WriterIAMPolicy(o WriterPolicyOptions) (string, error) {
	if o.Bucket == "" {
		return "", fmt.Errorf("bucket is required")
	}

	objectResource := "arn:aws:s3:::" + o.Bucket + "/*"
	var listCond map[string]condKeys
	p := strings.Trim(o.DataPrefix, "/")
	if p != "" {
		objectResource = "arn:aws:s3:::" + o.Bucket + "/" + p + "/*"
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
				Resource: objectResource,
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
				Resource:  "arn:aws:s3:::" + o.Bucket,
				Condition: listCond,
			},
		},
	}

	if o.WriteOnly {
		// #1561: the writer's own manifests, final and partial, plaintext and
		// encrypted, are uploads/<id>/manifest.*. An IAM wildcard crosses "/",
		// so the pattern also matches a direct upload's file named like one
		// (uploads/<id>/files/…/manifest.json): the Deny keeps every file out.
		// A chunk is uploads/<id>/shard-<n>/chunk-<m>…, which it doesn't match.
		uploads := "arn:aws:s3:::" + o.Bucket + "/" + manifest.UploadsPrefix(p)
		doc.Statement = append(doc.Statement,
			statement{
				Sid:      "WriterManifestRead",
				Effect:   "Allow",
				Action:   []string{"s3:GetObject"},
				Resource: uploads + "*/manifest.*",
			},
			statement{
				Sid:      "WriterNoDataRead",
				Effect:   "Deny",
				Action:   []string{"s3:GetObject"},
				Resource: uploads + "*/files/*",
			})
	}

	if cp := strings.Trim(o.ControlPrefix, "/"); cp != "" {
		doc.Statement = append(doc.Statement, statement{
			// Read-only access to the writer's signed config (#614). GetObject only —
			// the config is operator-written; the agent never writes the control prefix.
			Sid:      "WriterConfigRead",
			Effect:   "Allow",
			Action:   []string{"s3:GetObject"},
			Resource: "arn:aws:s3:::" + o.Bucket + "/" + cp + "/*",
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
			Resource: o.KMSKeyARN,
		})
		if o.WriteOnly {
			doc.Statement = append(doc.Statement, statement{
				Sid:      "WriterKMSDecryptViaS3",
				Effect:   "Allow",
				Action:   []string{"kms:Decrypt"},
				Resource: o.KMSKeyARN,
				Condition: map[string]condKeys{
					"StringLike": {"kms:ViaService": {"s3.*.amazonaws.com"}},
				},
			})
		}
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal IAM policy: %w", err)
	}
	return string(out), nil
}
