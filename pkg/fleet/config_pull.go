package fleet

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"path"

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
