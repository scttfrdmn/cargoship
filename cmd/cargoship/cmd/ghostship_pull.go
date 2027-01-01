package cmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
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
	// strict refuses a config with unknown keys (#1306), or with unimplemented
	// keys (#710, #1462), instead of warning.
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
	// rootLinks are the writer's pins of its followed symbolic-link watch
	// paths (#1359), saved with the config in its baseline. adoptedAt is when
	// the writer adopted the config.
	rootLinks rootLinks
	adoptedAt time.Time
	// repinFrom is the directories of the pins the config dropped (#2712),
	// by watch path, until a cycle resolves each (carryRootLinks, takeRepin),
	// and repins the moves those cycles found, which every heartbeat reports
	// until the writer adopts a later config version (carryRepins). Both are
	// saved in the baseline with the pins.
	repinFrom rootLinks
	repins    map[string]fleet.Repin
	// dirPins are the pins of the followed watch paths found directories
	// once their pins were dropped, each to itself (#2731), saved in the
	// baseline apart from rootLinks.
	dirPins rootLinks
	// fallbackKey is the KMS key the writer stores under when the config names
	// none: --kms-key-id, else the config file's storage.kms_key_id (#2910).
	fallbackKey string
}

func (a *adoptedConfig) bound() bool { return a.signature.Bound() }

// reference is what a config pulled to replace a is checked against; nil for
// a nil a.
func (a *adoptedConfig) reference() *configReference {
	if a == nil {
		return nil
	}
	ref := newConfigReference(a.cfg, a.raw, a.signature)
	ref.rootLinks, ref.dirPins = a.rootLinks, a.dirPins
	ref.repinFrom, ref.repins = a.repinFrom, a.repins
	return ref
}

// configReference is what every pulled config is checked against (#1027): the
// version, signature format, content and scope of the config this writer last
// adopted. It is kept apart from the config the writer can fall back to
// (#1337): a saved config that can no longer run, because it has an unknown
// key under --strict, fails a validation rule added since, or was signed by a
// rotated key, still records what the writer adopted, so it still guards
// against a rollback, a return to an unbound signature and a scope widening.
type configReference struct {
	cfg    *launch.GhostShipConfig // the version and the scope
	digest string                  // fleet.ConfigDigest of the exact config bytes
	bound  bool                    // signed in a format bound to the writer
	// rootLinks are the pins recorded with it (#1359), which a config that
	// replaces it carries over (carryRootLinks), and repinFrom the
	// directories of the pins it dropped, and repins the moves found since
	// (#2712).
	rootLinks rootLinks
	repinFrom rootLinks
	repins    map[string]fleet.Repin
	dirPins   rootLinks // #2731
}

func newConfigReference(cfg *launch.GhostShipConfig, raw []byte, sig fleet.ConfigSignature) *configReference {
	// Any format but the old one counts as bound, so a format this agent
	// doesn't know never lets an unbound config back in.
	bound := sig.Format != 0 && sig.Format != fleet.ConfigSigFormatBytes
	return &configReference{cfg: cfg, digest: fleet.ConfigDigest(raw), bound: bound}
}

// The rules below are the agent's (refusePulledConfig) and validate-config
// --baseline's (#1354), so an operator learns before deploying what a writer
// would refuse.

// downgradesSignature reports whether sig is in the old, unbound format
// although the referenced config was signed in a bound one (#1027).
func (r *configReference) downgradesSignature(sig fleet.ConfigSignature) bool {
	return r.bound && !sig.Bound()
}

// rollsBack reports whether next has a version below the referenced one
// (#1027).
func (r *configReference) rollsBack(next *launch.GhostShipConfig) bool {
	return next.Version < r.cfg.Version
}

// reusesVersion reports whether next, as the exact bytes raw, is another
// config under the referenced version (#1337), and returns raw's digest. A
// version names one config: another one under it is an edit published without
// a bump, or a replay of a config signed with that number before. The same
// bytes, re-signed, are no change.
func (r *configReference) reusesVersion(next *launch.GhostShipConfig, raw []byte) (digest string, reused bool) {
	digest = fleet.ConfigDigest(raw)
	return digest, next.Version == r.cfg.Version && digest != r.digest
}

func (p *configPuller) control() string { return fleet.ControlLocation(p.bucket, p.controlPrefix) }

// baseline reads the config this writer last adopted, as saved under
// ~/.cargoship (#1027). It is the agent's own local state, which someone who
// can write the control prefix can't reach. It returns:
//   - ref, what every pulled config is checked against. It is nil only when
//     there is no saved baseline at all: a first start.
//   - fallback, the same config when it can still run, so that a refused
//     pulled config falls back to it. When it can't (it fails --strict or
//     validation, or no longer verifies against the trusted key), fallback is
//     nil, note says why, and ref still guards (#1337).
//
// An error means a baseline file exists but records nothing trustworthy
// (unreadable, damaged, or for another writer): the pulled config can't be
// checked, so the caller must refuse it rather than adopt it as on a first
// start. Or the format floor refused the config it holds (floorBaseline,
// #3166), which the caller refuses the same way.
func (p *configPuller) baseline() (ref *configReference, fallback *adoptedConfig, note string, err error) {
	b, err := p.store.Load(p.control(), p.writerID, p.pub)
	unverified := errors.Is(err, fleet.ErrBaselineUnverified)
	switch {
	case errors.Is(err, fleet.ErrNoBaseline):
		return nil, nil, "", nil
	case err != nil && !unverified:
		return nil, nil, "", p.untrustedBaseline(err)
	}
	adopted := fmt.Sprintf("the last config this writer adopted (version %d)", b.Version)
	what := fmt.Sprintf("the last config this writer adopted (version %d, saved in %s)",
		b.Version, p.store.Path(p.control(), p.writerID))
	cfg, _, pErr := unmarshalGhostshipConfig(b.Config)
	switch {
	case floor.Refused(pErr):
		return nil, nil, "", p.floorBaseline(what, pErr)
	case pErr != nil:
		return nil, nil, "", p.untrustedBaseline(fmt.Errorf("%s: %w", what, pErr))
	case cfg.Version != b.Version:
		return nil, nil, "", p.untrustedBaseline(fmt.Errorf("%s holds a config of version %d", what, cfg.Version))
	}
	ref = newConfigReference(cfg, b.Config, b.Signature)
	// #1359: the pins guard even when the config can't run.
	ref.rootLinks, ref.repinFrom, ref.repins, ref.dirPins = b.RootLinks, b.RepinFrom, b.Repins, b.DirPins
	if unverified { // err names the file
		return ref, nil, unrunnableBaselineNote(adopted + ": " + err.Error()), nil
	}
	fallback, err = p.planAs(b.Config, b.Signature, what)
	if err != nil {
		return ref, nil, unrunnableBaselineNote(err.Error()), nil
	}
	fallback.rootLinks, fallback.dirPins, fallback.repinFrom = carryPins(b.RootLinks, b.DirPins, b.RepinFrom, false, cfg)
	fallback.repins = carryRepins(b.Repins, false, cfg)
	fallback.adoptedAt = b.AdoptedAt
	return ref, fallback, "", nil
}

// untrustedBaseline is the refusal when a baseline file exists but records
// nothing trustworthy (#1337).
func (p *configPuller) untrustedBaseline(err error) error {
	return fmt.Errorf("%w; refusing the pulled config: without the last config this writer adopted it can't be checked "+
		"for a rollback, a return to an unbound signature or a scope widening (#1337). To start over, remove %s: "+
		"the next start then adopts the pulled config, as a first start does", err, p.store.Path(p.control(), p.writerID))
}

// floorBaseline is the refusal of the saved baseline when the format floor
// refused the config in it, err, which what names (#3166 review round 2).
// The baseline is local state, which the floor refuses as the rest, not one
// that records nothing trustworthy (untrustedBaseline): after an upgrade it
// is the config a release before v0.58.0 adopted. The way on is to remove
// it, and the refusal says what that does. One of a later release's floor
// says to upgrade.
func (p *configPuller) floorBaseline(what string, err error) error {
	if errors.Is(err, floor.ErrNewer) {
		return fmt.Errorf("%s: %w; refusing the pulled config", what, err)
	}
	// #3166 review round 9: the way on through floor.WithWay.
	return floor.WithWay(fmt.Errorf("%s: %w. Refusing the pulled config", what, err), fmt.Sprintf("to go on with "+
		"this release, remove %s: the next pull then adopts the signed config as a first adoption does, with no check "+
		"for a rollback against the removed one", p.store.Path(p.control(), p.writerID)))
}

// unrunnableBaselineNote explains a saved baseline that still guards but
// can't run (#1337).
func unrunnableBaselineNote(why string) string {
	return why + ". It can't run, so it isn't a fallback, but every pulled config is still checked against it " +
		"for a rollback, a return to an unbound signature and a scope widening (#1337)"
}

// stoppedPullNote is what a refresh logs when the agent stopped during its
// pull (pullStopped).
const stoppedPullNote = "the agent stopped during the config pull; keeping the running config and the last config error"

// pullStopped reports whether err, a config pull's error, is the pull ending
// because ctx, the agent's, is done: the agent is stopping (#3161). That
// says nothing of the config, so a refresh doesn't record it as the
// writer's config_error: it replaced the last refusal in the heartbeat the
// stopped cycle writes, and fleet status showed the stop as the writer's
// config error. A refusal, or a failure the pull met before the stop, is
// still one.
func pullStopped(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled)
}

// pull fetches, verifies and validates the writer's config, then checks it
// against prev, the reference of the config the writer runs or last adopted
// (nil only on a first start). An error means the config must not be adopted.
func (p *configPuller) pull(ctx context.Context, prev *configReference) (*adoptedConfig, error) {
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
	// #1359: keep the pins of the config it replaces.
	if prev != nil {
		changed := fleet.ConfigDigest(next.raw) != prev.digest
		next.rootLinks, next.dirPins, next.repinFrom = carryPins(prev.rootLinks, prev.dirPins, prev.repinFrom, changed, next.cfg)
		next.repins = carryRepins(prev.repins, changed, next.cfg) // #2712
	}
	return next, nil
}

// plan parses and validates verified, pulled config bytes and builds the run
// plan.
func (p *configPuller) plan(raw []byte, sig fleet.ConfigSignature) (*adoptedConfig, error) {
	next, err := p.planAs(raw, sig, fmt.Sprintf("the config from s3://%s/%s", p.bucket, fleet.ConfigKey(p.controlPrefix)))
	return next, fleetConfigFloorRefusal(err, fleetConfigWayOn) // #3166 review round 6
}

// planAs is plan for any verified config bytes; what names the config in its
// errors and warnings: the pulled one, or the saved baseline (#1337).
func (p *configPuller) planAs(raw []byte, sig fleet.ConfigSignature, what string) (*adoptedConfig, error) {
	cfg, unknown, err := unmarshalGhostshipConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	// #1306: sign-config now refuses unknown keys, but a config signed before
	// it did can still carry one. It verifies, so it runs, with a warning per
	// key; --strict refuses it.
	if len(unknown) > 0 && p.strict {
		return nil, unknownKeysRefusal(what, unknown)
	}
	// #710, #1462: the same for include_patterns, min_age and recursive on a
	// watch path and the settings only the legacy daemon reads, which the
	// agent ignores and sign-config now refuses.
	inert, err := fleet.InertKeys(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: parse config: %w", what, err)
	}
	if len(inert) > 0 && p.strict {
		return nil, inertKeysRefusal(what, inert)
	}
	var keyWarnings []string
	for _, k := range unknown {
		keyWarnings = append(keyWarnings, fmt.Sprintf("%s: %s (re-sign it without the key: sign-config now refuses unknown keys)", what, k))
	}
	for _, k := range inert {
		keyWarnings = append(keyWarnings, fmt.Sprintf("%s: %s (re-sign it without the key: sign-config now refuses it)", what, k))
	}
	var problems []string
	for _, is := range launch.ValidateConfig(cfg) { // a bad scan_interval is a warning here (cycleInterval, #1612)
		if is.Severity == launch.SeverityError {
			problems = append(problems, is.Field+": "+is.Message)
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s is invalid: %s", what, strings.Join(problems, "; "))
	}
	// Pin the data writer id to the bootstrap id, so the control prefix the
	// config was pulled from and the writers/<id>/ data prefix always agree.
	// p.writerID is the id the run resolved, never "" (--config-url needs one).
	_, sources, warnings, err := buildRunPlan(cfg, p.writerID, true, p.defaults)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	warnings = append(keyWarnings, warnings...)
	return &adoptedConfig{cfg: cfg, raw: raw, signature: sig, sources: sources, warnings: warnings,
		fallbackKey: p.defaults.fallbackKMSKey()}, nil
}

// save persists a as the writer's baseline, unless it is the one already saved,
// with the same pins (#1359).
func (p *configPuller) save(a, prev *adoptedConfig) error {
	same := prev != nil && bytes.Equal(prev.raw, a.raw) && prev.signature == a.signature
	if same && maps.Equal(prev.rootLinks, a.rootLinks) && maps.Equal(prev.repinFrom, a.repinFrom) &&
		maps.EqualFunc(prev.repins, a.repins, sameRepin) && maps.Equal(prev.dirPins, a.dirPins) {
		return nil
	}
	switch {
	case same && !prev.adoptedAt.IsZero():
		a.adoptedAt = prev.adoptedAt
	case !same || a.adoptedAt.IsZero():
		a.adoptedAt = time.Now().UTC()
	}
	return p.savePins(a)
}

// unsavedRefusal is why a writer doesn't adopt config version, whose baseline
// it couldn't save (err, #1419). Every later start checks the pulled config
// against the saved baseline, so a config adopted without one would leave a
// restart checking against ref, the last one saved, or, with none, nothing.
func (p *configPuller) unsavedRefusal(version int, ref *configReference, err error) error {
	instead := "with none saved, every start is a first start, which adopts whatever the control prefix holds"
	if ref != nil {
		instead = fmt.Sprintf("the last one saved is version %d", ref.cfg.Version)
	}
	fix := fmt.Sprintf("Make %s writable by the agent's user", p.store.Dir())
	switch {
	case errors.Is(err, fleet.ErrBaselineSuperseded): // #1614
		instead = "the saved one is newer"
		fix = "The next cycle reloads it first, and checks the pulled config against it"
	case errors.Is(err, fleet.ErrBaselineVersionTaken): // #2408
		instead = fmt.Sprintf("the saved one is another config of version %d", version)
		fix = fmt.Sprintf("The next cycle reloads it first, and checks the pulled config against it; "+
			"publish the change with a version above %d", version)
	case errors.Is(err, fleet.ErrBaselineBound): // #2408
		instead = "the saved one is signed bound to this writer, and this one isn't"
		fix = "The next cycle reloads it first, and checks the pulled config against it; re-sign the config with " +
			"`cargoship ghostship sign-config --config-url`"
	}
	return fmt.Errorf("refusing config version %d: could not save it as this writer's baseline (%w). A writer adopts "+
		"only a config it can save, because every later start checks the pulled config against the saved one for a "+
		"rollback, an unbound signature and a scope widening (#1027, #1419); %s. %s",
		version, err, instead, fix)
}

// adopt saves next, the config the writer adopts in place of prev, as its
// baseline. Startup and every refresh adopt through it. A config that can't be
// saved isn't adopted (#1419): err says why (unsavedRefusal, against ref, the
// last one saved), and reload reports whether another process for this
// writer saved a baseline this one hasn't checked against (baselineTaken),
// which the next cycle reloads first (#1614, #2408).
func (p *configPuller) adopt(next, prev *adoptedConfig, ref *configReference) (reload bool, err error) {
	sErr := p.save(next, prev)
	if sErr == nil {
		return false, nil
	}
	return baselineTaken(sErr), p.unsavedRefusal(next.cfg.Version, ref, sErr)
}

// savePin saves running's pins once a cycle has pinned watch path src to the
// directory dir (#1359), or, when self, src, a directory a followed link
// became, to itself (#2731 review round 3). A pin that isn't saved is lost on
// restart, which then pins the link afresh wherever it points, or a link made
// where the directory is as a first pin, so when the pins can't be saved, err
// refuses to back the path up (#1419), and reload reports whether another
// process
// for this writer saved a baseline this one hasn't checked against
// (baselineTaken), which the next cycle reloads first (#1614, #2408).
func (p *configPuller) savePin(running *adoptedConfig, src, dir string, self bool) (reload bool, err error) {
	sErr := p.savePins(running)
	if sErr == nil {
		return false, nil
	}
	return baselineTaken(sErr), p.unsavedPin(src, dir, self, sErr)
}

// unsavedPin is savePin's refusal of watch path src, whose pin to dir, or
// when self to itself, couldn't be saved, with sErr.
func (p *configPuller) unsavedPin(src, dir string, self bool, sErr error) error {
	fix := fmt.Sprintf("Make %s writable by the agent's user", p.store.Dir())
	if baselineTaken(sErr) {
		fix = "The next cycle reloads the saved baseline first"
	}
	lost := "the link would be pinned afresh, wherever it then points (#1359, #1419)"
	if self {
		lost = "a link made there would be pinned as a first pin, wherever it points (#1419, #2740)"
	}
	return fmt.Errorf("could not save the pin of watch path %s to %s in this writer's baseline (%w), "+
		"so it refuses to back it up: after a restart %s. %s", src, dir, sErr, lost, fix)
}

// savePins persists a as the writer's baseline, with its pins (#1359): the
// cycle that pins a followed link saves them at once. An error for which
// baselineTaken holds means another process for this writer adopted a config
// this one hasn't checked against. The caller reloads it before it saves
// again.
func (p *configPuller) savePins(a *adoptedConfig) error {
	return p.store.Save(fleet.Baseline{
		Control: p.control(), WriterID: p.writerID, Version: a.cfg.Version,
		Config: a.raw, Signature: a.signature, AdoptedAt: a.adoptedAt, RootLinks: a.rootLinks,
		RepinFrom: a.repinFrom, Repins: a.repins, DirPins: a.dirPins,
	}, p.pub)
}

// baselineTaken reports whether err, from saving a baseline, means another
// process for this writer saved one this process hasn't checked against: a
// newer one (#1614), another config of the same version, or a bound one where
// this one is unbound (#2408). The next refresh reloads it, and checks the
// pulled config against it.
func baselineTaken(err error) bool {
	return errors.Is(err, fleet.ErrBaselineSuperseded) || errors.Is(err, fleet.ErrBaselineVersionTaken) ||
		errors.Is(err, fleet.ErrBaselineBound)
}

// refusePulledConfig returns why a writer must not adopt next in place of prev,
// the reference of the config it runs or last adopted (#614, #1027), or nil.
// With no prev (a first start, with no saved baseline at all) anything
// verified and valid is adopted.
func refusePulledConfig(prev *configReference, next *adoptedConfig) error {
	if prev == nil {
		return nil
	}
	if prev.downgradesSignature(next.signature) {
		return fmt.Errorf("refusing config version %d: its signature isn't bound to this writer and control prefix "+
			"(the old format), and this writer already adopted a bound one; re-sign it with "+
			"`cargoship ghostship sign-config --config-url` (#1027)", next.cfg.Version)
	}
	if prev.rollsBack(next.cfg) {
		return fmt.Errorf("refusing config version %d: this writer already adopted version %d, so it is a rollback "+
			"or a replayed older config (#1027); publish the change with a version above %d",
			next.cfg.Version, prev.cfg.Version, prev.cfg.Version)
	}
	if d, reused := prev.reusesVersion(next.cfg, next.raw); reused {
		return fmt.Errorf("refusing config version %d (sha256 %s): this writer already adopted a different config "+
			"at version %d (sha256 %s), so it is an edit without a version bump or a replayed config (#1337); "+
			"publish the change with a version above %d", next.cfg.Version, d, prev.cfg.Version, prev.digest, prev.cfg.Version)
	}
	// #614 slice 3: a signature proves the operator authored the config, but
	// widening the footprint additionally requires an explicit, signed
	// allow_scope_expansion.
	if w := scopeWidenings(prev.cfg, next.cfg, next.fallbackKey); len(w) > 0 && !next.cfg.AllowScopeExpansion {
		return fmt.Errorf("refusing config: widens scope without allow_scope_expansion (%s)", strings.Join(w, "; "))
	}
	return nil
}

// scopeWidenings is launch.WatchScopeWidenings of prev and next as the writer
// runs them (#2910 review round 1): a config that names no KMS key stores
// under fallbackKey (runEncryption), which no signed config shows. Without
// this, version 3 with no key, run under the file's customer managed key,
// then version 4 under alias/aws/s3 was a key added over none, adopted with
// no allow_scope_expansion. A signed key dropped while fallbackKey applies is
// still the removal launch reports: the signed config no longer pins the key.
func scopeWidenings(prev, next *launch.GhostShipConfig, fallbackKey string) []string {
	w := launch.WatchScopeWidenings(prev, next)
	cur := strings.TrimSpace(next.S3Config.KMSKeyID)
	if strings.TrimSpace(prev.S3Config.KMSKeyID) == "" && fallbackKey != "" &&
		!encryption.IsAWSManagedS3Key(fallbackKey) && encryption.IsAWSManagedS3Key(cur) {
		w = append(w, fmt.Sprintf("s3_config.kms_key_id set to %q, the AWS managed key, where version %d named none, so "+
			"this writer stored under its own key %q (--kms-key-id or the config file's storage.kms_key_id): every "+
			"principal in the account may use the AWS managed key through S3, so data stored under it would be "+
			"readable with s3:GetObject alone", cur, prev.Version, fallbackKey))
	}
	return w
}

// unboundSignatureWarning is logged whenever a writer runs a config signed in
// the old, unbound format.
const unboundSignatureWarning = "config signature is in the old format, bound to neither this writer nor its control prefix, " +
	"so a config signed for another writer would verify too; re-sign it with " +
	"`cargoship ghostship sign-config --config-url` (#1027). Once this writer adopts a bound config, unbound ones are refused"
