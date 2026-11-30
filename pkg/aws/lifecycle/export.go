package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ExportedConfiguration is the file `lifecycle --export` writes: the bucket's
// lifecycle rules exactly as GetBucketLifecycleConfiguration returns them, in
// the shape `aws s3api get-bucket-lifecycle-configuration` prints (#996).
//
// The template format (PolicyTemplate) has no field for a dated transition, a
// size filter, a filter with several tags, a GLACIER_IR transition or any
// noncurrent-version action, so converting a bucket's rules into it would drop
// them. The export keeps every field S3 returned.
type ExportedConfiguration struct {
	Rules []types.LifecycleRule `json:"Rules"`
	// TransitionDefaultMinimumObjectSize is the bucket-wide size below which
	// objects are not transitioned, when S3 reports one.
	TransitionDefaultMinimumObjectSize types.TransitionDefaultMinimumObjectSize `json:"TransitionDefaultMinimumObjectSize,omitempty"`
}

// ExportConfiguration returns the bucket's lifecycle configuration as indented
// JSON (see ExportedConfiguration) and the number of rules in it. A bucket with
// no configuration exports an empty rule list.
func (m *Manager) ExportConfiguration(ctx context.Context) ([]byte, int, error) {
	cur, err := m.currentConfiguration(ctx)
	if err != nil {
		return nil, 0, err
	}
	if cur.Rules == nil {
		cur.Rules = []types.LifecycleRule{}
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		return nil, 0, fmt.Errorf("encode the lifecycle configuration: %w", err)
	}
	// The SDK's structs have no omitempty tags, so every unset field would be
	// written as null or []. Drop those: the file stays readable, and the AWS
	// CLI accepts it as a --lifecycle-configuration.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep int64 sizes exact
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, 0, fmt.Errorf("encode the lifecycle configuration: %w", err)
	}
	out, err := json.MarshalIndent(dropUnset(doc), "", "  ")
	if err != nil {
		return nil, 0, fmt.Errorf("encode the lifecycle configuration: %w", err)
	}
	return append(out, '\n'), len(cur.Rules), nil
}

// dropUnset removes null values and empty lists from decoded JSON objects,
// recursively. The top-level Rules list is kept even when empty.
func dropUnset(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			e = dropUnset(e)
			if l, ok := e.([]any); e == nil || (ok && len(l) == 0 && k != "Rules") {
				delete(x, k)
				continue
			}
			x[k] = e
		}
		return x
	case []any:
		for i := range x {
			x[i] = dropUnset(x[i])
		}
		return x
	default:
		return v
	}
}

// IsExportedConfiguration reports whether data is an ExportedConfiguration (a
// top-level "Rules" key, as S3 and the AWS CLI spell it) rather than a
// PolicyTemplate (lower-case "rules").
func IsExportedConfiguration(data []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return false
	}
	_, ok := probe["Rules"]
	return ok
}

// ParseExportedConfiguration decodes an ExportedConfiguration. Unknown fields
// are an error, so a misspelt field isn't silently dropped from the rules.
func ParseExportedConfiguration(data []byte) (*ExportedConfiguration, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg ExportedConfiguration
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse the exported lifecycle configuration: %w", err)
	}
	for i, r := range cfg.Rules {
		if r.Status != types.ExpirationStatusEnabled && r.Status != types.ExpirationStatusDisabled {
			return nil, fmt.Errorf("rule %d (%s): Status must be Enabled or Disabled, not %q", i+1, aws.ToString(r.ID), r.Status)
		}
	}
	return &cfg, nil
}

// ImportConfiguration applies an exported configuration's rules to the bucket,
// merged into its current rules (#920). A rule with the same ID as one being
// imported is replaced. When the file holds any of CargoShip's own rules (ID
// prefix "cargoship-"), they replace the bucket's, as applying a template does;
// a file with none (another team's rules, or ghostship's abort rule) leaves
// CargoShip's rules alone. Every other rule stays. The file's
// TransitionDefaultMinimumObjectSize, when set, replaces the bucket's. It
// returns the number of rules imported.
func (m *Manager) ImportConfiguration(ctx context.Context, data []byte) (int, error) {
	cfg, err := ParseExportedConfiguration(data)
	if err != nil {
		return 0, err
	}
	if len(cfg.Rules) == 0 {
		return 0, fmt.Errorf("the file has no lifecycle rules to import")
	}
	managed := false
	for _, r := range cfg.Rules {
		managed = managed || isManagedRule(aws.ToString(r.ID))
	}
	if err := m.applyRules(ctx, cfg.Rules, cfg.TransitionDefaultMinimumObjectSize, managed); err != nil {
		return 0, err
	}
	return len(cfg.Rules), nil
}

// currentConfiguration returns the bucket's lifecycle configuration, or an
// empty one if it has none. Any other error stops the caller, since writing
// without the current rules would drop them.
func (m *Manager) currentConfiguration(ctx context.Context) (ExportedConfiguration, error) {
	out, err := m.s3Client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
		Bucket: aws.String(m.bucket),
	})
	if err != nil {
		if isNoLifecycleConfiguration(err) {
			return ExportedConfiguration{}, nil
		}
		return ExportedConfiguration{}, fmt.Errorf("read the bucket's current lifecycle rules (not changing them without): %w", err)
	}
	return ExportedConfiguration{Rules: out.Rules, TransitionDefaultMinimumObjectSize: out.TransitionDefaultMinimumObjectSize}, nil
}
