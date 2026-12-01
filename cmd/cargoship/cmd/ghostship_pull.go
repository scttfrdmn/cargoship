package cmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// configPuller pulls a writer's signed config from its control prefix and
// decides whether to adopt it (#614, #1027).
type configPuller struct {
	s3            *s3.Client
	bucket        string
	controlPrefix string
	writerID      string
	pub           ed25519.PublicKey
	store         *fleet.BaselineStore
	defaults      runDefaults
	// strict refuses a config with unknown keys instead of warning (#1306).
	strict bool
}

// adoptedConfig is a config the writer runs: signature verified, valid, and
// accepted against the config it replaced.
type adoptedConfig struct {
	cfg       *launch.GhostShipConfig
	raw       []byte
	signature fleet.ConfigSignature
	sources   []syncRunParams
	warnings  []string
}

func (a *adoptedConfig) bound() bool { return a.signature.Bound() }

func (p *configPuller) control() string { return fleet.ControlLocation(p.bucket, p.controlPrefix) }

// baseline returns the config this writer last adopted, as persisted under
// ~/.cargoship (#1027), or nil when there is none. A baseline that exists but
// can't be used (unreadable, or signed by another key, as after a signing-key
// rotation) is reported in note and treated as absent: it is the agent's own
// local state, which someone who can write the control prefix can't reach.
func (p *configPuller) baseline() (a *adoptedConfig, note string) {
	b, err := p.store.Load(p.control(), p.writerID, p.pub)
	if err != nil {
		if errors.Is(err, fleet.ErrNoBaseline) {
			return nil, ""
		}
		return nil, err.Error() + "; ignoring it"
	}
	a, err = p.plan(b.Config, b.Signature)
	if err != nil {
		return nil, fmt.Sprintf("fleet config baseline (version %d) no longer builds a plan: %v; ignoring it", b.Version, err)
	}
	return a, ""
}

// pull fetches, verifies and validates the writer's config, then checks it
// against prev, the config the writer runs now (nil when it has none). An
// error means the config must not be adopted.
func (p *configPuller) pull(ctx context.Context, prev *adoptedConfig) (*adoptedConfig, error) {
	pulled, err := fleet.PullSignedConfig(ctx, p.s3, p.bucket, p.controlPrefix, p.writerID, p.pub)
	if err != nil {
		return nil, fmt.Errorf("pull signed config: %w", err)
	}
	next, err := p.plan(pulled.Raw, pulled.Signature)
	if err != nil {
		return nil, err
	}
	if err := refusePulledConfig(prev, next); err != nil {
		return nil, err
	}
	return next, nil
}

// plan parses and validates verified config bytes and builds the run plan.
func (p *configPuller) plan(raw []byte, sig fleet.ConfigSignature) (*adoptedConfig, error) {
	cfg, unknown, err := unmarshalGhostshipConfig(raw)
	if err != nil {
		return nil, err
	}
	// #1306: sign-config now refuses unknown keys, but a config signed before
	// it did can still carry one. It verifies, so it runs, with a warning per
	// key; --strict refuses it.
	what := fmt.Sprintf("the config from s3://%s/%s", p.bucket, fleet.ConfigKey(p.controlPrefix))
	if len(unknown) > 0 && p.strict {
		return nil, unknownKeysRefusal(what, unknown)
	}
	var keyWarnings []string
	for _, k := range unknown {
		keyWarnings = append(keyWarnings, fmt.Sprintf("%s: %s (re-sign it without the key: sign-config now refuses unknown keys)", what, k))
	}
	var problems []string
	for _, is := range launch.ValidateConfig(cfg) {
		if is.Severity == launch.SeverityError {
			problems = append(problems, is.Field+": "+is.Message)
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("invalid pulled config from s3://%s/%s: %s",
			p.bucket, fleet.ConfigKey(p.controlPrefix), strings.Join(problems, "; "))
	}
	// Pin the data writer id to the bootstrap id, so the control prefix the
	// config was pulled from and the writers/<id>/ data prefix always agree.
	_, sources, warnings, err := buildRunPlan(cfg, p.writerID, p.defaults)
	if err != nil {
		return nil, err
	}
	warnings = append(keyWarnings, warnings...)
	return &adoptedConfig{cfg: cfg, raw: raw, signature: sig, sources: sources, warnings: warnings}, nil
}

// save persists a as the writer's baseline, unless it is the one already saved.
func (p *configPuller) save(a, prev *adoptedConfig) error {
	if prev != nil && bytes.Equal(prev.raw, a.raw) && prev.signature == a.signature {
		return nil
	}
	return p.store.Save(fleet.Baseline{
		Control: p.control(), WriterID: p.writerID, Version: a.cfg.Version,
		Config: a.raw, Signature: a.signature, AdoptedAt: time.Now().UTC(),
	})
}

// refusePulledConfig returns why a writer must not adopt next in place of prev,
// the config it runs (#614, #1027), or nil. With no prev (a first start with
// no baseline) anything verified and valid is adopted.
func refusePulledConfig(prev, next *adoptedConfig) error {
	if prev == nil {
		return nil
	}
	if prev.bound() && !next.bound() {
		return fmt.Errorf("refusing config version %d: its signature isn't bound to this writer and control prefix "+
			"(the old format), and this writer already adopted a bound one; re-sign it with "+
			"`cargoship ghostship sign-config --config-url` (#1027)", next.cfg.Version)
	}
	if next.cfg.Version < prev.cfg.Version {
		return fmt.Errorf("refusing config version %d: this writer already adopted version %d, so it is a rollback "+
			"or a replayed older config (#1027); publish the change with a version above %d",
			next.cfg.Version, prev.cfg.Version, prev.cfg.Version)
	}
	// #614 slice 3: a signature proves the operator authored the config, but
	// widening the footprint additionally requires an explicit, signed
	// allow_scope_expansion.
	if w := launch.WatchScopeWidenings(prev.cfg, next.cfg); len(w) > 0 && !next.cfg.AllowScopeExpansion {
		return fmt.Errorf("refusing config: widens scope without allow_scope_expansion (%s)", strings.Join(w, "; "))
	}
	return nil
}

// unboundSignatureWarning is logged whenever a writer runs a config signed in
// the old, unbound format.
const unboundSignatureWarning = "config signature is in the old format, bound to neither this writer nor its control prefix, " +
	"so a config signed for another writer would verify too; re-sign it with " +
	"`cargoship ghostship sign-config --config-url` (#1027). Once this writer adopts a bound config, unbound ones are refused"
