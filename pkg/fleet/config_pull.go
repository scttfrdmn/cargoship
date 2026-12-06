package fleet

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// controlSegment is the S3 prefix segment for the fleet control plane — where a
	// writer's signed config lives (#614). It is deliberately distinct from the
	// writers/<id>/ DATA prefix so the two can carry different IAM (a config object is
	// operator-written and agent-read-only; data is agent-written).
	controlSegment = "fleet"
	// ConfigObjectName / configSigObjectName are the config object and its detached
	// signature sidecar under a writer's control prefix.
	ConfigObjectName    = "config.yaml"
	configSigObjectName = ConfigObjectName + ".sig"
	// maxConfigBytes bounds an untrusted config/signature read.
	maxConfigBytes = 1 << 20 // 1 MiB
)

// ControlPrefix returns the control-plane prefix for a writer's signed config
// (<base>/fleet/<id>), the operator-written, agent-read-only sibling of the
// writers/<id>/ data prefix. writerID is required (a writer pulls its own config).
func ControlPrefix(base, writerID string) string {
	return path.Join(base, controlSegment, writerID)
}

// dataSegment is the S3 prefix segment every writer's data is under,
// writers/<id>/ (pipeline.WriterPrefix).
const dataSegment = "writers"

// iamMetacharacters are the characters IAM reads specially in a policy
// resource: "*" and "?" are wildcards, and "$" starts a policy variable
// (${aws:username}).
const iamMetacharacters = "*?$"

// ErrIAMMetacharacter is the error, wrapped, of a fleet base or policy input
// with a character IAM reads specially in a policy resource (#1613).
var ErrIAMMetacharacter = errors.New("IAM wildcard or policy variable in a policy resource")

// checkIAMMetacharacters refuses a value, what names it, with a character IAM
// reads specially in a policy resource built from it (#1613).
func checkIAMMetacharacters(what, v string) error {
	if i := strings.IndexAny(v, iamMetacharacters); i >= 0 {
		return fmt.Errorf("%w: %s %q has %q, which IAM reads as a wildcard or a policy variable: a writer policy "+
			"built from it would also grant every resource it matches, such as another fleet's prefix or another "+
			"KMS key (#1613); use one "+
			"without '*', '?' or '$'", ErrIAMMetacharacter, what, v, v[i])
	}
	return nil
}

// ValidateBase refuses a fleet base prefix whose writers' prefixes would
// overlap another writer's:
//
//   - A writers segment (#1424). A writer's control prefix, BASE/fleet/<id>/,
//     must never fall inside another writer's data prefix, which its IAM
//     policy lets it write. With BASE "writers", every control prefix,
//     writers/fleet/<id>/, is inside the data prefix of the writer whose id is
//     fleet (a --config-url agent's data is at the bucket root,
//     writers/<id>/). A base below a writers/<id>/ prefix, or under
//     P/writers/ for any P, overlaps a writer's data the same way. The
//     configs are still signed, so this is a weakness rather than a bypass,
//     but a writer could overwrite the others' configs.
//   - A fleet segment with another after it (#1610). A base such as
//     nas/fleet/w1 is fleet nas's control prefix for writer w1, which
//     `scuttle w1 --purge-data s3://B/nas` deletes, so the nested fleet's
//     configs and data would sit under another fleet's writer. A base that
//     ends in fleet (corp/fleet) is no writer's control prefix, and v0.51
//     agents run on such bases, so it is allowed.
//   - "*", "?" or "$" (#1613). The base goes into the writer's IAM policy
//     unescaped, so team* would also grant fleet teamB's writer of the same
//     name.
func ValidateBase(base string) error {
	if err := checkIAMMetacharacters("fleet base", base); err != nil {
		return err
	}
	segs := strings.FieldsFunc(base, func(r rune) bool { return r == '/' })
	for i, seg := range segs {
		switch {
		case seg == dataSegment:
			return fmt.Errorf("fleet base %q has a %q segment: the control prefixes under it, %s/<id>/, would be "+
				"inside a writer's data prefix, which that writer can write (#1424); use a base without one",
				base, dataSegment, path.Join(base, controlSegment))
		case seg == controlSegment && i < len(segs)-1:
			// A base that ends in fleet, corp/fleet, is no writer's
			// control prefix, and v0.51 agents run on such bases.
			return fmt.Errorf("fleet base %q has a %q segment with another after it: it is another fleet's control "+
				"prefix for a writer, BASE/%s/<id>/, which that writer reads and `ghostship scuttle <id> --purge-data` "+
				"deletes, so this fleet's configs and data would sit under it (#1610); use a base without one",
				base, controlSegment, controlSegment)
		}
	}
	return nil
}

// ConfigKey / ConfigSigKey are the config object and signature keys under a control prefix.
func ConfigKey(controlPrefix string) string    { return path.Join(controlPrefix, ConfigObjectName) }
func ConfigSigKey(controlPrefix string) string { return path.Join(controlPrefix, configSigObjectName) }

// PulledConfig is a config fetched from a control prefix whose signature verified.
type PulledConfig struct {
	Raw       []byte          // the exact signed bytes (the caller parses + validates them)
	Signature ConfigSignature // its signature sidecar
	Bound     bool            // format 2: bound to this writer and control location (#1027)
}

// PullSignedConfig fetches the config object and its detached signature from
// writerID's control prefix and verifies the signature against pub, bound to
// writerID and this control location when it is format 2 (VerifyConfig). It fails
// closed: a missing config, missing signature, or an invalid/wrong-key/tampered
// signature, or one bound to another writer or location, all return an error and the
// verified bytes are never produced.
func PullSignedConfig(ctx context.Context, api s3ReadAPI, bucket, controlPrefix, writerID string, pub ed25519.PublicKey) (*PulledConfig, error) {
	raw, err := getObjectBounded(ctx, api, bucket, ConfigKey(controlPrefix))
	if err != nil {
		return nil, fmt.Errorf("pull config: %w", err)
	}
	sigRaw, err := getObjectBounded(ctx, api, bucket, ConfigSigKey(controlPrefix))
	if err != nil {
		return nil, fmt.Errorf("pull config signature: %w", err)
	}
	sig, err := ParseConfigSignature(sigRaw)
	if err != nil {
		return nil, err
	}
	bound, err := VerifyConfig(pub, raw, sig, writerID, ControlLocation(bucket, controlPrefix))
	if err != nil {
		return nil, fmt.Errorf("verify config: %w", err)
	}
	return &PulledConfig{Raw: raw, Signature: sig, Bound: bound}, nil
}

// getObjectBounded GETs an object and reads at most maxConfigBytes of its body.
func getObjectBounded(ctx context.Context, api s3ReadAPI, bucket, key string) ([]byte, error) {
	obj, err := api.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", key, err)
	}
	defer func() { _ = obj.Body.Close() }()
	return io.ReadAll(io.LimitReader(obj.Body, maxConfigBytes))
}
