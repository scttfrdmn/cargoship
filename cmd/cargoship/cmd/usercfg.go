package cmd

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// uploadHistoryStore returns the per-upload outcome history (#261):
// CARGOSHIP_UPLOAD_HISTORY when set, else the config file's
// cost_control.upload_history_location, else none (the history is opt-in).
// The key used to be documented and never read (#1464). Its path is absolute
// or ~/path: the commands that use it run in any directory, so a relative path
// would name a different file in each.
func uploadHistoryStore() (*cost.UploadHistoryStore, error) {
	if os.Getenv(cost.UploadHistoryEnv) != "" {
		return cost.NewUploadHistoryStore(""), nil
	}
	loc, err := uploadHistoryLocation(userSettings())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return cost.NewUploadHistoryStore(loc), nil
}

// uploadHistoryLocation is the config file s's
// cost_control.upload_history_location as uploadHistoryStore uses it: "",
// "1" or "true", or an absolute path, a ~/path expanded. Any other path is
// relative, and an error (config --validate reports it too, #2618).
func uploadHistoryLocation(s *config.FileSettings) (string, error) {
	loc := s.UploadHistory
	switch {
	case loc == "", loc == "1", loc == "true", filepath.IsAbs(loc):
	case strings.HasPrefix(filepath.ToSlash(loc), "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cost_control.upload_history_location in %s: expand %q: %w", s.Path, loc, err)
		}
		loc = filepath.Join(home, filepath.FromSlash(loc[2:]))
	default:
		return "", fmt.Errorf("cost_control.upload_history_location in %s: %q is a relative path; use an absolute path, ~/path, or true for the default file",
			s.Path, loc)
	}
	return loc, nil
}

// userSettings returns what the config file in use sets that CargoShip reads
// (#989): the file ResolveConfigFile finds, the one initConfig reported. A
// missing or unreadable file gives empty settings; initConfig has said why.
func userSettings() *config.FileSettings {
	s, err := config.LoadFileSettings(cfgFile)
	if err != nil || s == nil {
		return &config.FileSettings{}
	}
	return s
}

// requireEncryption enforces the config file's security.require_encryption
// (#989) for command, which will encrypt its data under kmsKeyID ("" = none).
// The key used to be validated and then read by nothing, so a user who set it
// got no enforcement at all.
func requireEncryption(s *config.FileSettings, kmsKeyID, command string) error {
	if !s.RequireEncryption {
		return nil
	}
	if msg := encryptionConflict(s); msg != "" {
		return fmt.Errorf("%w: %s", ErrUsage, msg)
	}
	if kmsKeyID != "" {
		return nil
	}
	// sync has its own --kms-key-id since #990, so one message fits both.
	return fmt.Errorf("%w: %s sets security.require_encryption, so %s needs a KMS key: pass --kms-key-id or set storage.kms_key_id",
		ErrUsage, s.Path, command)
}

// encryptionConflict says why requireEncryption refuses a config file, s,
// that sets security.require_encryption and also storage.sse_encryption:
// false, or is "" (config --validate reports it too, #2318 review).
func encryptionConflict(s *config.FileSettings) string {
	if !s.RequireEncryption || !s.SSEDisabled {
		return ""
	}
	return s.Path + " sets security.require_encryption and also storage.sse_encryption: false; remove one of them"
}

// maxKeysListed bounds the keys named in the once-per-run warning.
const maxKeysListed = 8

// warnUnreadConfigKeys tells w which keys the config file sets that nothing
// reads (#989), and where budgets live instead of cost_control. It prints
// nothing for a file whose every key is read.
func warnUnreadConfigKeys(w io.Writer, s *config.FileSettings) {
	// #2318 review: a policy key that is warned about, not refused, is said
	// once, as what it is.
	if s.OldDefaultStorageClasses {
		_, _ = fmt.Fprintf(w, "Warning: %s.\n", oldDefaultStorageClassesNote(s.Path))
	}
	if len(s.InertPolicyKeys) > 0 {
		_, _ = fmt.Fprintf(w, "Warning: %s.\n", inertPolicyNote(s.Path, s.InertPolicyKeys))
	}
	// #2628: and a policy key the writers refuse is said to be one; it was
	// among the keys said to have no effect, and then the run refused it.
	if refused := filePolicyKeys(s); len(refused) > 0 {
		_, _ = fmt.Fprintf(w, "Warning: %s.\n", refusedPolicyNote(s.Path, refused))
	}
	unread := slices.DeleteFunc(inertUnreadKeys(s), func(k string) bool {
		return slices.Contains(s.InertPolicyKeys, k) || mergedInNote(s, k) != ""
	})
	if len(unread) > 0 {
		_, _ = fmt.Fprintf(w, "Warning: %s sets %d key(s) CargoShip doesn't read, so they have no effect: %s. "+
			"'cargoship config --validate' lists them.\n", s.Path, len(unread), summarizeKeys(unread))
	}
	// #3022: naming the keys. The note alone named none, so a misspelled
	// cost_control key (budget_store_locaton) was said of only as "not read".
	costControl := slices.DeleteFunc(slices.Clone(s.CostControl), func(k string) bool { return mergedInNote(s, k) != "" })
	if len(costControl) > 0 {
		_, _ = fmt.Fprintf(w, "Warning: %s sets %s: %s\n", s.Path, summarizeKeys(costControl), costControlNote)
	}
	if legacy := config.LegacyPricingKeys(costControl); len(legacy) > 0 {
		_, _ = fmt.Fprintf(w, "Warning: %s sets %s: %s\n", s.Path, summarizeKeys(legacy), legacyPricingNote)
	}
	// #3048 review: a key a shared anchor brings into a section that another
	// section reads is said to be ignored there, not that it has no effect.
	for _, sc := range slices.Sorted(maps.Keys(s.MergedIn)) {
		_, _ = fmt.Fprintf(w, "Warning: %s: %s.\n", s.Path, s.MergedIn[sc])
	}
}

// mergedInNote returns s.MergedIn's note of the key directly under a
// section that key is set through, or "" (#3048 review).
func mergedInNote(s *config.FileSettings, key string) string {
	section, rest, _ := strings.Cut(key, ".")
	child, _, _ := strings.Cut(rest, ".")
	return s.MergedIn[section+"."+child]
}

// inertUnreadKeys are the keys of s that nothing reads and that have no
// effect: Unread less the security policy keys the writers refuse, and less
// the six-class default an older setup wrote, which refuses GLACIER_IR
// (#2628). Each of those is warned of as what it is.
func inertUnreadKeys(s *config.FileSettings) []string {
	refused := filePolicyKeys(s)
	return slices.DeleteFunc(slices.Clone(s.Unread), func(k string) bool {
		return slices.Contains(refused, k) || (k == oldSetupPolicyKey && s.OldDefaultStorageClasses)
	})
}

// refusedPolicyNote is what every run says of a config file, path, that sets
// keys, security policy keys the writers refuse (filePolicyKeys, #2628).
func refusedPolicyNote(path string, keys []string) string {
	what, it := "a security policy", "it"
	if len(keys) > 1 {
		what, it = "security policies", "them"
	}
	return fmt.Sprintf("%s sets %s, %s nothing enforces: %s refuse to run with %s, and the other commands "+
		"run without %s. Remove %s from the file; 'cargoship config --validate' checks the file",
		path, summarizeKeys(keys), what, writerCommands, it, it, it)
}

// costControlNote says where budgets are set, for a file with cost_control keys
// other than the ones that are read (#1330, #1391).
const costControlNote = "cost_control in the config file is not read, except budget_store_location, require_live_pricing, " +
	"upload_history_location and the contract pricing (pricing.discounts, pricing.price_overrides and pricing.egress_waiver); budgets live in the budget store. " +
	"Set one with 'cargoship budget set <project> --cost USD --volume GB' (or 'budget set --global'). " +
	"cost_control.budget_store_location or CARGOSHIP_BUDGET_STORE names the store every budget-checked command enforces from."

// legacyPricingNote is for a file that sets the old discount keys, which no
// release read from the config file (#1391).
const legacyPricingNote = "CargoShip never read these. Contract pricing is cost_control.pricing.discounts " +
	"(a list of {name, percent, storage_classes, components}) and cost_control.pricing.price_overrides " +
	"(fixed rates per storage class); 'cargoship config --generate' shows both."

// summarizeKeys joins keys for a one-line message, naming at most
// maxKeysListed of them.
func summarizeKeys(keys []string) string {
	if len(keys) <= maxKeysListed {
		return strings.Join(keys, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(keys[:maxKeysListed], ", "), len(keys)-maxKeysListed)
}

// printConfigKeyReport is config --validate's account of which keys in the
// file are read (#989). Unread keys are listed, not refused: refusing them
// would break configs that worked before.
func printConfigKeyReport(w io.Writer, s *config.FileSettings) {
	if s.Path == "" {
		return
	}
	_, _ = fmt.Fprintln(w, "Keys CargoShip reads from this file:")
	_, _ = fmt.Fprintf(w, "  %s\n", strings.Join(config.ReadKeys(), ", "))
	// #2628: the policy keys the writers refuse are listed as what they are,
	// not among the keys with no effect; the six-class default an older setup
	// wrote, which refuses GLACIER_IR, is in the warnings config --validate
	// prints.
	if unread := inertUnreadKeys(s); len(unread) > 0 {
		_, _ = fmt.Fprintf(w, "⚠️  Keys set here that CargoShip doesn't read (no effect):\n")
		for _, k := range unread {
			_, _ = fmt.Fprintf(w, "  - %s\n", k)
		}
	}
	if refused := filePolicyKeys(s); len(refused) > 0 {
		_, _ = fmt.Fprintf(w, "❌ Security policy keys nothing enforces, which %s refuse to run with:\n", writerCommands)
		for _, k := range refused {
			_, _ = fmt.Fprintf(w, "  - %s\n", k)
		}
	}
	if len(s.CostControl) > 0 {
		_, _ = fmt.Fprintf(w, "⚠️  cost_control keys (not read):\n")
		for _, k := range s.CostControl {
			_, _ = fmt.Fprintf(w, "  - %s\n", k)
		}
		_, _ = fmt.Fprintf(w, "  %s\n", costControlNote)
		if legacy := config.LegacyPricingKeys(s.CostControl); len(legacy) > 0 {
			_, _ = fmt.Fprintf(w, "  %s: %s\n", strings.Join(legacy, ", "), legacyPricingNote)
		}
	}
	_, _ = fmt.Fprintln(w)
}
