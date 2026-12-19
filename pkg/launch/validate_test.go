package launch

import (
	"strings"
	"testing"
	"time"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

func validConfig() *GhostShipConfig {
	return &GhostShipConfig{
		ID:       "nas-1",
		S3Config: cargoshipconfig.S3Config{Bucket: "my-bucket", StorageClass: cargoshipconfig.StorageClassStandard},
		WatchPaths: []WatchPath{{
			Path:            "/data/docs",
			IncludePatterns: []string{"*.pdf"},
			ExcludePatterns: []string{"*.tmp"},
			Recursive:       true,
		}},
		ArchivalRules: []ArchivalRule{{
			Name:         "docs",
			FilePattern:  "*.pdf",
			StorageClass: "GLACIER_IR",
		}},
	}
}

func countSeverity(issues []ConfigIssue, sev Severity) int {
	n := 0
	for _, is := range issues {
		if is.Severity == sev {
			n++
		}
	}
	return n
}

func hasIssue(issues []ConfigIssue, sev Severity, fieldSubstr string) bool {
	for _, is := range issues {
		if is.Severity == sev && strings.Contains(is.Field, fieldSubstr) {
			return true
		}
	}
	return false
}

func TestValidateConfig(t *testing.T) {
	if got := countSeverity(ValidateConfig(validConfig()), SeverityError); got != 0 {
		t.Fatalf("valid config produced %d errors: %+v", got, ValidateConfig(validConfig()))
	}

	tests := []struct {
		name   string
		mutate func(*GhostShipConfig)
		field  string // error field substring expected
	}{
		{"missing id", func(c *GhostShipConfig) { c.ID = "" }, "id"},
		{"missing bucket", func(c *GhostShipConfig) { c.S3Config.Bucket = "" }, "s3_config.bucket"},
		{"no watch paths", func(c *GhostShipConfig) { c.WatchPaths = nil }, "watch_paths"},
		{"empty watch path", func(c *GhostShipConfig) { c.WatchPaths[0].Path = "" }, "path"},
		{"bad rule storage class", func(c *GhostShipConfig) { c.ArchivalRules[0].StorageClass = "NOPE" }, "storage_class"},
		{"invalid include glob", func(c *GhostShipConfig) { c.WatchPaths[0].IncludePatterns = []string{"["} }, "include_patterns"},
		{"min>max size", func(c *GhostShipConfig) { c.ArchivalRules[0].MinSize, c.ArchivalRules[0].MaxSize = 100, 10 }, "max_size"},
		{"min>max age", func(c *GhostShipConfig) {
			c.ArchivalRules[0].MinAge, c.ArchivalRules[0].MaxAge = 2*time.Hour, time.Hour
		}, "max_age"},
		{"encrypt_manifest without a key", func(c *GhostShipConfig) { c.EncryptManifest = true }, "encrypt_manifest"}, // #990
		// #1450: a share of the previous version's files.
		{"negative max_delete_percent", func(c *GhostShipConfig) { c.WatchPaths[0].MaxDeletePercent = -1 }, "max_delete_percent"},
		{"max_delete_percent over 100", func(c *GhostShipConfig) { c.WatchPaths[0].MaxDeletePercent = 101 }, "max_delete_percent"},
		// #1493: accepted and never read; not supported.
		{"transfer acceleration", func(c *GhostShipConfig) { c.S3Config.UseTransferAcceleration = true }, "s3_config.use_transfer_acceleration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(c)
			issues := ValidateConfig(c)
			if !hasIssue(issues, SeverityError, tt.field) {
				t.Errorf("expected an error on %q, got: %+v", tt.field, issues)
			}
		})
	}

	// Dangerous combo: delete-after-archive with a broad matcher is a warning.
	t.Run("delete-after-archive + broad matcher warns", func(t *testing.T) {
		c := validConfig()
		c.ArchivalRules[0].FilePattern = "*"
		c.ArchivalRules[0].PathPattern = ""
		c.ArchivalRules[0].DeleteAfterArchive = true
		issues := ValidateConfig(c)
		if !hasIssue(issues, SeverityWarn, "delete_after_archive") {
			t.Errorf("expected a delete_after_archive warning, got: %+v", issues)
		}
		if countSeverity(issues, SeverityError) != 0 {
			t.Errorf("broad+delete should warn, not error: %+v", issues)
		}
	})

	// #1450: 0 (the default) through 100 (no cap) are valid.
	t.Run("max_delete_percent in range is valid", func(t *testing.T) {
		for _, pct := range []int{0, 1, 50, 100} {
			c := validConfig()
			c.WatchPaths[0].MaxDeletePercent = pct
			c.WatchPaths[0].AllowEmptySource = true
			if hasIssue(ValidateConfig(c), SeverityError, "max_delete_percent") {
				t.Errorf("max_delete_percent %d should be valid: %+v", pct, ValidateConfig(c))
			}
		}
	})

	// #604: archival_rules are optional for the directory-sync daemon — a config with
	// watch paths and zero rules must validate clean.
	t.Run("zero archival_rules is valid", func(t *testing.T) {
		c := validConfig()
		c.ArchivalRules = nil
		if got := countSeverity(ValidateConfig(c), SeverityError); got != 0 {
			t.Errorf("zero archival_rules should be valid, got %d errors: %+v", got, ValidateConfig(c))
		}
	})
}

// TestValidateConfig_TrustManifestKeysWarnsOfTheWritersOwnKey: the #2430
// review's N6. The key to list is the fleet's old one; its own key,
// s3_config.kms_key_id, is trusted anyway, so listing it instead of the old
// one is a slip that leaves every cycle refused. It's warned of. PR #2585
// review round 4: not anyway. Below a version sealed over plaintext ones,
// data under it that S3 dates after a manifest recording an alias the writer
// can't resolve is refused until its own key is listed, which the refused
// cycle names (R2-B1). The warning says to keep the entry then, and no longer
// calls it trusted anyway, nor says not to list it.
func TestValidateConfig_TrustManifestKeysWarnsOfTheWritersOwnKey(t *testing.T) {
	const (
		id    = "1234abcd-12ab-34cd-56ef-1234567890ab"
		own   = "arn:aws:kms:us-east-1:123456789012:key/" + id
		other = "arn:aws:kms:us-east-1:123456789012:key/2234abcd-12ab-34cd-56ef-1234567890ab"
	)
	for _, tt := range []struct {
		name string
		keys []string
		warn string // the field warned of, "" for none
	}{
		{"the old key", []string{other}, ""},
		{"its own key", []string{own}, "trust_manifest_keys[0]"},
		{"its own key, by its key ID", []string{other, id}, "trust_manifest_keys[1]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			c.S3Config.KMSKeyID = own
			c.TrustManifestKeys = tt.keys
			issues := ValidateConfig(c)
			if hasIssue(issues, SeverityError, "trust_manifest_keys") {
				t.Fatalf("%q is valid: %+v", tt.keys, issues)
			}
			var warned []ConfigIssue
			for _, is := range issues {
				if is.Severity == SeverityWarn && strings.HasPrefix(is.Field, "trust_manifest_keys") {
					warned = append(warned, is)
				}
			}
			if tt.warn == "" {
				if len(warned) != 0 {
					t.Fatalf("no warning expected: %+v", warned)
				}
				return
			}
			if len(warned) != 1 || warned[0].Field != tt.warn {
				t.Fatalf("expected one warning on %s, got: %+v", tt.warn, warned)
			}
			for _, want := range []string{"s3_config.kms_key_id", "the key before the move",
				"keep it when a refused cycle names it",
				// Round 4 follow-up, F-n1: the one case there is.
				"data under it that S3 dates after a manifest recording an alias this writer can't resolve"} {
				if !strings.Contains(warned[0].Message, want) {
					t.Errorf("warning %q doesn't say %q", warned[0].Message, want)
				}
			}
			for _, not := range []string{"trusted anyway", "not the new one", "as under an alias"} {
				if strings.Contains(warned[0].Message, not) {
					t.Errorf("warning %q says %q, which steers off an entry a refused cycle names", warned[0].Message,
						not)
				}
			}
		})
	}
}

// TestValidateConfig_TrustManifestKeys pins #2416's check of a config's
// trust_manifest_keys: each entry names one KMS key, by its key ARN or key
// ID. An alias names whichever key it points at now, the new one after a
// rotation, and anything else trusts no key, so either is refused.
func TestValidateConfig_TrustManifestKeys(t *testing.T) {
	const (
		id  = "1234abcd-12ab-34cd-56ef-1234567890ab"
		arn = "arn:aws:kms:us-east-1:123456789012:key/" + id
		mrk = "arn:aws-us-gov:kms:us-gov-west-1:123456789012:key/mrk-1234abcd12ab34cd56ef1234567890ab"
	)
	tests := []struct {
		name  string
		keys  []string
		field string // "" when valid
		want  string // in the error's message
	}{
		{"key ARN", []string{arn}, "", ""},
		{"key ID", []string{id}, "", ""},
		{"multi-Region key ARN in another partition", []string{mrk}, "", ""},
		{"several", []string{arn, id}, "", ""},
		// #2430 review I2: a region's first part isn't always two letters.
		{"key ARN in the European Sovereign Cloud", []string{"arn:aws-eusc:kms:eusc-de-east-1:123456789012:key/" + id}, "", ""},
		{"key ARN in aws-iso-b", []string{"arn:aws-iso-b:kms:us-isob-east-1:123456789012:key/" + id}, "", ""},
		{"key ARN in China", []string{"arn:aws-cn:kms:cn-north-1:123456789012:key/" + id}, "", ""},
		{"a key ID not shaped as KMS assigns one", []string{"arn:aws:kms:us-east-1:123456789012:key/fleet-old"},
			"trust_manifest_keys[0]", "doesn't name one KMS key"},
		{"alias", []string{"alias/fleet-old"}, "trust_manifest_keys[0]", "an alias names whichever key it points at now"},
		{"alias ARN", []string{"arn:aws:kms:us-east-1:123456789012:alias/fleet-old"}, "trust_manifest_keys[0]",
			"an alias names whichever key it points at now"},
		{"empty", []string{""}, "trust_manifest_keys[0]", "doesn't name one KMS key"},
		{"padded", []string{" " + arn}, "trust_manifest_keys[0]", "doesn't name one KMS key"},
		{"not a key ID", []string{"fleet-old"}, "trust_manifest_keys[0]", "doesn't name one KMS key"},
		{"not a KMS ARN", []string{"arn:aws:s3:::fleet-old"}, "trust_manifest_keys[0]", "doesn't name one KMS key"},
		{"the second of two", []string{arn, "alias/x"}, "trust_manifest_keys[1]", "alias/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			c.TrustManifestKeys = tt.keys
			issues := ValidateConfig(c)
			if tt.field == "" {
				if hasIssue(issues, SeverityError, "trust_manifest_keys") {
					t.Fatalf("%q must be valid: %+v", tt.keys, issues)
				}
				return
			}
			var found bool
			for _, is := range issues {
				if is.Severity == SeverityError && is.Field == tt.field {
					found = true
					if !strings.Contains(is.Message, tt.want) {
						t.Errorf("message %q doesn't say %q", is.Message, tt.want)
					}
				}
			}
			if !found {
				t.Errorf("expected an error on %s, got: %+v", tt.field, issues)
			}
		})
	}
}

func TestWatchScopeWidenings(t *testing.T) {
	base := validConfig()

	if w := WatchScopeWidenings(base, validConfig()); len(w) != 0 {
		t.Errorf("identical configs should not widen, got: %v", w)
	}

	tests := []struct {
		name   string
		mutate func(*GhostShipConfig)
		want   string // substring expected in a widening
	}{
		{"new path", func(c *GhostShipConfig) {
			c.WatchPaths = append(c.WatchPaths, WatchPath{Path: "/data/other"})
		}, "new watch path"},
		{"recursive flip", func(c *GhostShipConfig) { c.WatchPaths[0].Recursive = true }, "recursive"},
		// #1359: a followed link reads wherever it points.
		{"follow_root_symlink turned on", func(c *GhostShipConfig) { c.WatchPaths[0].FollowRootSymlink = true },
			"now follows a symbolic link (follow_root_symlink)"},
		{"added include", func(c *GhostShipConfig) {
			c.WatchPaths[0].IncludePatterns = append(c.WatchPaths[0].IncludePatterns, "*.docx")
		}, "added include"},
		{"removed exclude", func(c *GhostShipConfig) { c.WatchPaths[0].ExcludePatterns = nil }, "removed exclude"},
		{"delete-after-archive enabled", func(c *GhostShipConfig) { c.ArchivalRules[0].DeleteAfterArchive = true }, "delete_after_archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := validConfig()
			prev.WatchPaths[0].Recursive = false // baseline non-recursive for the flip case
			next := validConfig()
			next.WatchPaths[0].Recursive = false
			tt.mutate(next)
			w := WatchScopeWidenings(prev, next)
			found := false
			for _, item := range w {
				if strings.Contains(item, tt.want) {
					found = true
				}
			}
			if !found {
				t.Errorf("expected a widening containing %q, got: %v", tt.want, w)
			}
		})
	}

	// #1359: turning follow_root_symlink off narrows; keeping it on is no change.
	t.Run("follow_root_symlink off or kept", func(t *testing.T) {
		on := validConfig()
		on.WatchPaths[0].FollowRootSymlink = true
		if w := WatchScopeWidenings(on, validConfig()); len(w) != 0 {
			t.Errorf("turning follow_root_symlink off should not widen, got: %v", w)
		}
		if w := WatchScopeWidenings(on, on); len(w) != 0 {
			t.Errorf("keeping follow_root_symlink should not widen, got: %v", w)
		}
	})

	// #990: weakening encryption needs allow_scope_expansion like widening does.
	t.Run("encryption weakening", func(t *testing.T) {
		const key = "arn:aws:kms:us-east-1:111122223333:key/k"
		enc := func(k string, manifest bool) *GhostShipConfig {
			c := validConfig()
			c.S3Config.KMSKeyID, c.EncryptManifest = k, manifest
			return c
		}
		for _, tc := range []struct {
			name       string
			prev, next *GhostShipConfig
			want       []string
		}{
			{"unchanged", enc(key, true), enc(key, true), nil},
			{"rotated key", enc(key, true), enc(key+"2", true), nil},
			{"turned on", enc("", false), enc(key, true), nil},
			{"key dropped", enc(key, false), enc("", false), []string{"s3_config.kms_key_id removed"}},
			{"manifest encryption dropped", enc(key, true), enc(key, false), []string{"encrypt_manifest turned off"}},
			{"both dropped", enc(key, true), enc("", false), []string{"encrypt_manifest turned off", "s3_config.kms_key_id removed"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := WatchScopeWidenings(tc.prev, tc.next)
				if len(w) != len(tc.want) {
					t.Fatalf("widenings = %v, want %v", w, tc.want)
				}
				for i, want := range tc.want {
					if !strings.Contains(w[i], want) {
						t.Errorf("widening %d = %q, want it to contain %q", i, w[i], want)
					}
				}
			})
		}
	})

	// Narrowing must NOT be reported.
	t.Run("narrowing is not a widening", func(t *testing.T) {
		prev := validConfig()
		next := validConfig()
		next.WatchPaths = nil // removed a path
		next.ArchivalRules[0].DeleteAfterArchive = false
		if w := WatchScopeWidenings(prev, next); len(w) != 0 {
			t.Errorf("removing a path should not widen, got: %v", w)
		}
	})
}
