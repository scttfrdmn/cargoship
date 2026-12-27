package launch

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// Severity classifies a ConfigIssue found by ValidateConfig.
type Severity string

const (
	// SeverityError marks a problem that makes the config invalid.
	SeverityError Severity = "error"
	// SeverityWarn marks a dangerous-but-permitted combination.
	SeverityWarn Severity = "warn"
)

// ConfigIssue is one problem found by ValidateConfig (#614).
type ConfigIssue struct {
	Severity Severity
	Field    string
	Message  string
}

// validStorageClasses is the set accepted for a ghost ship's storage-class fields
// (the pkg/aws/config classes plus GLACIER_IR).
var validStorageClasses = map[string]bool{
	"STANDARD": true, "STANDARD_IA": true, "ONEZONE_IA": true,
	"INTELLIGENT_TIERING": true, "GLACIER": true, "GLACIER_IR": true, "DEEP_ARCHIVE": true,
}

// trustKeyProblem says why k, an entry of trust_manifest_keys, doesn't name
// one KMS key, or "" when it does (#2416). An alias is refused as
// --trust-manifest-key refuses one: it names whichever key it points at now,
// which after a rotation is the new key, not the one to trust.
func trustKeyProblem(k string) string {
	if strings.HasPrefix(k, "alias/") || strings.Contains(k, ":alias/") {
		return fmt.Sprintf("%q is an alias: give the key ARN of the key to trust (an alias names whichever key it "+
			"points at now; 'aws kms describe-key --key-id ALIAS' shows the ARN of the one it does)", k)
	}
	if !encryption.IsKeyName(k) { // #2430 review: one validator with pkg/fleet's, in any partition
		return fmt.Sprintf("%q doesn't name one KMS key: give its key ARN (arn:aws:kms:REGION:ACCOUNT:key/KEY-ID) "+
			"or key ID", k)
	}
	return ""
}

// ValidateConfig checks a ghost ship config for correctness and dangerous
// combinations WITHOUT mutating it (#614). It is the strict, non-mutating
// counterpart to validateGhostShipConfig, which only checks presence and fills
// defaults. An empty return means no issues.
func ValidateConfig(c *GhostShipConfig) []ConfigIssue {
	var issues []ConfigIssue
	add := func(sev Severity, field, msg string) {
		issues = append(issues, ConfigIssue{Severity: sev, Field: field, Message: msg})
	}

	if strings.TrimSpace(c.ID) == "" {
		add(SeverityError, "id", "id must not be empty")
	}
	if strings.TrimSpace(c.S3Config.Bucket) == "" {
		add(SeverityError, "s3_config.bucket", "s3_config.bucket must not be empty")
	}
	if sc := string(c.S3Config.StorageClass); sc != "" && !validStorageClasses[sc] {
		add(SeverityError, "s3_config.storage_class", fmt.Sprintf("unknown storage class %q", sc))
	}
	if c.EncryptManifest && strings.TrimSpace(c.S3Config.KMSKeyID) == "" {
		add(SeverityError, "encrypt_manifest", "encrypt_manifest requires s3_config.kms_key_id")
	}
	// #2936: the AWS managed key aws/s3. Its key policy lets every principal
	// in the account use it through S3, and no one use it directly. So
	// s3:GetObject alone reads what a writer stores under it, and
	// encrypt_manifest, which seals each manifest under the key with a KMS
	// request of the writer's own, fails every cycle.
	if k := strings.TrimSpace(c.S3Config.KMSKeyID); encryption.IsAWSManagedS3Key(k) {
		if c.EncryptManifest {
			add(SeverityError, "s3_config.kms_key_id", fmt.Sprintf("%q is the AWS managed key, which only S3 may use: "+
				"encrypt_manifest seals each manifest under s3_config.kms_key_id with a KMS request of the writer's own, "+
				"which KMS refuses for that key, so every cycle would fail; give a customer managed key", k))
		} else {
			add(SeverityWarn, "s3_config.kms_key_id", fmt.Sprintf("%q is the AWS managed key: every principal in the "+
				"account may use it through S3, so anyone who may s3:GetObject the writer's objects reads them, as "+
				"under SSE-S3; give a customer managed key, whose key policy decides who may decrypt", k))
		}
	}
	// #2416: a key the guard compares sealed manifests' keys with, so it must
	// name one key. Anything else would trust no key and say nothing.
	for i, k := range c.TrustManifestKeys {
		if why := trustKeyProblem(k); why != "" {
			add(SeverityError, fmt.Sprintf("trust_manifest_keys[%d]", i), why)
		} else if own := c.S3Config.KMSKeyID; own != "" && encryption.SameKey(k, own) {
			// #2430 review N6: the writer's own key is trusted without it, so
			// an entry of it may be a slip for the key before the move. PR
			// #2585 review round 4: but not, below a version sealed over
			// plaintext ones, for data under it that S3 dates after a manifest
			// recording an alias the writer can't resolve (#2562 review round
			// 2, R2-B1; aliasUnshown, the one case a writer's own key is
			// refused), where a refused cycle names it, so the warning
			// doesn't steer off an entry a refused cycle names.
			add(SeverityWarn, fmt.Sprintf("trust_manifest_keys[%d]", i), fmt.Sprintf("%q is s3_config.kms_key_id, the "+
				"writer's own key. A cycle trusts its own key without it, except, below a version sealed over plaintext "+
				"ones, for data under it that S3 dates after a manifest recording an alias this writer can't resolve "+
				"(kms:DescribeKey), so keep it when a refused cycle names it. After a move to this key, list the key "+
				"before the move too, the one a refused cycle names", k))
		}
	}
	// #1493: accepted and never read, so a config that asked for S3 Transfer
	// Acceleration got none; refused rather than ignored.
	if c.S3Config.UseTransferAcceleration {
		add(SeverityError, "s3_config.use_transfer_acceleration",
			"s3_config.use_transfer_acceleration is not supported: CargoShip doesn't use S3 Transfer Acceleration "+
				"(it bills extra per GB and needs the bucket set up for it); remove the key or set it to false")
	}

	if len(c.WatchPaths) == 0 {
		add(SeverityError, "watch_paths", "at least one watch path is required")
	}
	for i, wp := range c.WatchPaths {
		field := fmt.Sprintf("watch_paths[%d]", i)
		if strings.TrimSpace(wp.Path) == "" {
			add(SeverityError, field+".path", "path must not be empty")
		}
		if wp.StorageClass != "" && !validStorageClasses[wp.StorageClass] {
			add(SeverityError, field+".storage_class", fmt.Sprintf("unknown storage class %q", wp.StorageClass))
		}
		for _, p := range wp.IncludePatterns {
			if !validGlob(p) {
				add(SeverityError, field+".include_patterns", fmt.Sprintf("invalid glob %q", p))
			}
		}
		for _, p := range wp.ExcludePatterns {
			if !validGlob(p) {
				add(SeverityError, field+".exclude_patterns", fmt.Sprintf("invalid glob %q", p))
			}
		}
		// #1450: a share of the previous version's files; 0 is the default.
		if wp.MaxDeletePercent < 0 || wp.MaxDeletePercent > 100 {
			add(SeverityError, field+".max_delete_percent",
				fmt.Sprintf("max_delete_percent must be 1-100 (or omitted for the default), got %d", wp.MaxDeletePercent))
		}
	}

	// archival_rules are optional (#604): the directory-sync daemon ignores them, so
	// a sync config omits them. Any rules that ARE present are still validated.
	for i, r := range c.ArchivalRules {
		field := fmt.Sprintf("archival_rules[%d]", i)
		if strings.TrimSpace(r.Name) == "" {
			add(SeverityError, field+".name", "name must not be empty")
		}
		if r.StorageClass != "" && !validStorageClasses[r.StorageClass] {
			add(SeverityError, field+".storage_class", fmt.Sprintf("unknown storage class %q", r.StorageClass))
		}
		if !validGlob(r.PathPattern) {
			add(SeverityError, field+".path_pattern", fmt.Sprintf("invalid glob %q", r.PathPattern))
		}
		if !validGlob(r.FilePattern) {
			add(SeverityError, field+".file_pattern", fmt.Sprintf("invalid glob %q", r.FilePattern))
		}
		if r.MinSize > 0 && r.MaxSize > 0 && r.MinSize > r.MaxSize {
			add(SeverityError, field+".max_size", fmt.Sprintf("min_size (%d) exceeds max_size (%d)", r.MinSize, r.MaxSize))
		}
		if r.MinAge > 0 && r.MaxAge > 0 && r.MinAge > r.MaxAge {
			add(SeverityError, field+".max_age", fmt.Sprintf("min_age (%s) exceeds max_age (%s)", r.MinAge, r.MaxAge))
		}
		// #2630: no agent reads delete_after_archive. It said the rule deleted
		// source files after upload, which nothing does.
		if r.DeleteAfterArchive && isBroadMatcher(r) {
			add(SeverityWarn, field+".delete_after_archive",
				"delete_after_archive is set on a rule with a broad matcher, but nothing acts on it: ghostship run "+
					"ignores archival_rules and backs up each watch path whole, and no cargoship agent deletes a "+
					"source file after upload; remove the rule, or the key (#2630)")
		}
	}
	return issues
}

// WatchScopeWidenings reports the ways next broadens what a ghost ship reads
// relative to prev (#614), or weakens how it encrypts what it writes
// (#990) — the primitive a config-pull loop uses to refuse silent scope
// expansion. Results are human-readable and sorted; an empty result means next
// does not widen prev. Narrowing (removing a path, adding an exclude) is
// intentionally not reported.
func WatchScopeWidenings(prev, next *GhostShipConfig) []string {
	var w []string

	prevPaths := make(map[string]WatchPath, len(prev.WatchPaths))
	for _, p := range prev.WatchPaths {
		prevPaths[p.Path] = p
	}
	for _, np := range next.WatchPaths {
		pp, existed := prevPaths[np.Path]
		if !existed {
			w = append(w, fmt.Sprintf("new watch path %q", np.Path))
			for pPath := range prevPaths {
				if pPath != np.Path && isAncestor(np.Path, pPath) {
					w = append(w, fmt.Sprintf("watch path %q is an ancestor of previous path %q (broadens coverage)", np.Path, pPath))
				}
			}
			continue
		}
		if np.Recursive && !pp.Recursive {
			w = append(w, fmt.Sprintf("watch path %q switched to recursive", np.Path))
		}
		// #1359: following a link lets the agent read wherever it points.
		if np.FollowRootSymlink && !pp.FollowRootSymlink {
			w = append(w, fmt.Sprintf("watch path %q now follows a symbolic link (follow_root_symlink)", np.Path))
		}
		for _, inc := range addedItems(pp.IncludePatterns, np.IncludePatterns) {
			w = append(w, fmt.Sprintf("watch path %q added include pattern %q", np.Path, inc))
		}
		for _, exc := range addedItems(np.ExcludePatterns, pp.ExcludePatterns) { // removed from next
			w = append(w, fmt.Sprintf("watch path %q removed exclude pattern %q", np.Path, exc))
		}
	}

	prevRules := make(map[string]ArchivalRule, len(prev.ArchivalRules))
	for _, r := range prev.ArchivalRules {
		prevRules[r.Name] = r
	}
	// #2699 review: turning on delete_after_archive isn't a widening. No agent
	// reads the key (ValidateConfig's warning, #2630), so it deletes nothing,
	// and a pushed config that set it was refused without
	// allow_scope_expansion for a change that does nothing. A change that
	// wires the key into an agent must report it here again.
	//
	// #2723: broadening a rule's file_pattern or path_pattern stays a
	// widening, though ghostship run ignores archival_rules (buildRunPlan
	// warns of them). The dormant pkg/launch daemon (cmd/ghost-ship, kept
	// because that surface is deferred, not deleted) picks the files it
	// archives by them (findArchivalCandidates), so a rule broadened to "*"
	// widens what it reads, and validate-config --baseline reports a config
	// that does as WIDENS-SCOPE for any agent that runs it. It refuses no
	// config a writer needs: dropping the rules, which ghostship run warns
	// it ignores, is no widening. Unlike delete_after_archive above, which
	// no agent reads, dropping this check would be wrong the day that
	// daemon runs a pulled config.
	for _, nr := range next.ArchivalRules {
		pr, existed := prevRules[nr.Name]
		if existed {
			if broadens(pr.FilePattern, nr.FilePattern) {
				w = append(w, fmt.Sprintf("rule %q broadened file_pattern %q -> %q", nr.Name, pr.FilePattern, nr.FilePattern))
			}
			if broadens(pr.PathPattern, nr.PathPattern) {
				w = append(w, fmt.Sprintf("rule %q broadened path_pattern %q -> %q", nr.Name, pr.PathPattern, nr.PathPattern))
			}
		}
	}

	// #990: weakening encryption needs the same explicit authorization. A config
	// that drops the fleet key stores every later version under the bucket's
	// default encryption; one that drops encrypt_manifest lists file names in
	// plaintext. Changing the key (rotation) is not a weakening, unless the new
	// one is the AWS managed key (below). Both keys are trimmed, as the agent
	// trims them (runEncryption), so a key of spaces is no key (#2910).
	if old := strings.TrimSpace(prev.S3Config.KMSKeyID); old != "" && strings.TrimSpace(next.S3Config.KMSKeyID) == "" {
		w = append(w, fmt.Sprintf("s3_config.kms_key_id removed (was %q): data would be stored under the bucket's default encryption",
			old))
	}
	// #2884: so is a move from a customer managed key to the AWS managed key
	// aws/s3, which was taken as a rotation. S3 lets every principal in the
	// account use aws/s3, so data stored under it is readable with
	// s3:GetObject alone. A config with no key, whose data is under the
	// bucket's default, which this can't see, moves from no key of its own.
	// The key ARN of aws/s3 can't be told from another key's without KMS.
	if old, cur := strings.TrimSpace(prev.S3Config.KMSKeyID), strings.TrimSpace(next.S3Config.KMSKeyID); old != "" &&
		!encryption.IsAWSManagedS3Key(old) && encryption.IsAWSManagedS3Key(cur) {
		w = append(w, fmt.Sprintf("s3_config.kms_key_id moved from %q to %q, the AWS managed key: every principal in "+
			"the account may use it through S3, so data stored under it would be readable with s3:GetObject alone", old, cur))
	}
	if prev.EncryptManifest && !next.EncryptManifest {
		w = append(w, "encrypt_manifest turned off: manifests would list file names in plaintext")
	}

	sort.Strings(w)
	return w
}

// KeyMoveIssues returns the warnings of next, a config to deploy, against
// prev, the config the writer runs (#2612): a move of s3_config.kms_key_id
// with encrypt_manifest on that no trust_manifest_keys entry covers. A cycle
// builds only on versions sealed under its own key or one it is told to
// trust (#2363), and seals over plaintext versions only when it trusts the
// key their data is under (#2515), so every cycle of next would refuse the
// chain prev's cycles wrote, store nothing, and report the refusal as the
// source's last_error. A move from or to an alias isn't judged: an alias
// names whichever key it points at when the cycle runs, which the configs
// don't show, so KeyMoveIssues returns a note of it in notes instead.
func KeyMoveIssues(prev, next *GhostShipConfig) (issues []ConfigIssue, notes []string) {
	old, cur := strings.TrimSpace(prev.S3Config.KMSKeyID), strings.TrimSpace(next.S3Config.KMSKeyID)
	if old == "" || cur == "" || !next.EncryptManifest || encryption.SameKey(old, cur) {
		return nil, nil
	}
	for _, k := range next.TrustManifestKeys {
		if encryption.SameKey(k, old) {
			return nil, nil
		}
	}
	refused := fmt.Sprintf("every cycle refuses to build on the versions sealed or stored under %q (#2363), stores "+
		"nothing, and reports the refusal as the source's last_error", old)
	if !encryption.NamesOneKey(old) || !encryption.NamesOneKey(cur) {
		return nil, []string{fmt.Sprintf("s3_config.kms_key_id: moves from %q, the baseline's, to %q with "+
			"encrypt_manifest; an alias names whichever key it points at when a cycle runs, so this can't tell "+
			"whether they are one key. If they aren't, %s: list the key ARN of the baseline's key in "+
			"trust_manifest_keys ('aws kms describe-key --key-id ALIAS' shows it), or store a full version under "+
			"the new key first", old, cur, refused)}
	}
	return []ConfigIssue{{Severity: SeverityWarn, Field: "s3_config.kms_key_id", Message: fmt.Sprintf("moves "+
		"from %q, the baseline's key, to %q with encrypt_manifest, and trust_manifest_keys doesn't list %q: %s. "+
		"List %q in trust_manifest_keys, in this config, until a full version under the new key exists, or "+
		"store that full version first (the `cargoship sync --force` a refused cycle names)",
		old, cur, old, refused, old)}}, nil
}

// validGlob reports whether p is a syntactically valid filepath glob. An empty
// pattern is valid ("no constraint"). filepath.Match reports ErrBadPattern for a
// malformed pattern.
func validGlob(p string) bool {
	if p == "" {
		return true
	}
	_, err := filepath.Match(p, "")
	return err == nil
}

// isBroadMatcher reports whether a rule matches essentially everything.
// ValidateConfig warns of delete_after_archive on such a rule, which nothing
// acts on (#2630).
func isBroadMatcher(r ArchivalRule) bool {
	return isBroadPattern(r.FilePattern) && isBroadPattern(r.PathPattern)
}

func isBroadPattern(s string) bool {
	return s == "" || s == "*" || s == "**" || s == "**/*"
}

// broadens reports whether cur is broader than prev (prev specific, cur wildcard).
func broadens(prev, cur string) bool {
	return isBroadPattern(cur) && !isBroadPattern(prev)
}

// addedItems returns the elements of cur not present in base.
func addedItems(base, cur []string) []string {
	set := make(map[string]bool, len(base))
	for _, s := range base {
		set[s] = true
	}
	var out []string
	for _, s := range cur {
		if !set[s] {
			out = append(out, s)
		}
	}
	return out
}

// isAncestor reports whether p lies under directory anc.
func isAncestor(anc, p string) bool {
	anc = strings.TrimRight(anc, "/")
	return anc != "" && strings.HasPrefix(p, anc+"/")
}
