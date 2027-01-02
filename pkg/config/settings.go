package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// readKeys are the config-file keys CargoShip reads (#989). A section name
// covers every key under it. Every other key a file sets is reported by
// FileSettings.Unread, because setting it has no effect.
var readKeys = []string{
	floor.Key,                       // the format floor (#3166): a file without it is refused (checkFloor)
	"aws.region",                    // the region, after --region (cmd/region.go)
	"aws.profile",                   // the AWS profile, after --profile
	"storage.kms_key_id",            // default for upload/sync/create upload/migrate/ghostship run --kms-key-id (#1459)
	"storage.default_storage_class", // default for upload/sync/create upload/migrate/ghostship run --storage-class (#1532)
	sseEncryptionKey,                // false contradicts security.require_encryption
	requireEncryptionKey,            // those five refuse to run without a KMS key; resume, an upload started without one
	// File-type detection (cmd/magika_config.go): MagikaConfig's fields, key
	// by key, so a typo under magika: is reported (#1464).
	"magika.enabled",
	"magika.binary_path",
	"magika.batch_size",
	"magika.timeout",
	"magika.enable_cache",
	"magika.use_mime_type",
	"magika.include_scores",
	budgetStoreKey,        // the budget store, after CARGOSHIP_BUDGET_STORE (cmd/budget_store.go)
	requireLivePricingKey, // the budget gate refuses table prices (cmd/budget_store.go)
	uploadHistoryKey,      // the upload history, after CARGOSHIP_UPLOAD_HISTORY (cmd/usercfg.go)
	discountsKey,          // contract pricing: every cost manager (cmd/cost_control.go)
	priceOverridesKey,     // contract pricing: every cost manager (cmd/cost_control.go)
	egressWaiverKey,       // GDEW: the restore and browse egress estimate (cmd/restore_egress.go)
}

// budgetStoreKey names the budget store the budget-checked commands enforce
// from (#1330). The budgets themselves live in that store.
const budgetStoreKey = "cost_control.budget_store_location"

// requireLivePricingKey makes the budget gate refuse to enforce a cost budget
// on a price from CargoShip's fallback table (#1391).
const requireLivePricingKey = "cost_control.require_live_pricing"

// uploadHistoryKey turns on the per-upload outcome history (#261) and says
// where it's kept, when CARGOSHIP_UPLOAD_HISTORY is unset. It was documented,
// and named by `cost history`, but never read (#1464).
const uploadHistoryKey = "cost_control.upload_history_location"

// requireEncryptionKey makes every writer refuse to run without a KMS key
// (#989).
const requireEncryptionKey = "security.require_encryption"

// sseEncryptionKey set to false contradicts requireEncryptionKey.
const sseEncryptionKey = "storage.sse_encryption"

// costControlSection is the section whose budget keys live in the budget store,
// not the config file (#1061). Its budget_store_location is read (#1330).
const costControlSection = "cost_control"

// FileSettings are the settings a config file sets that CargoShip reads, and
// the keys it sets that nothing reads (#989). A string left "" was not set in
// the file; defaults are not filled in, so a caller can tell "not set" from a
// value.
type FileSettings struct {
	// Path is the file read; "" when there is no config file.
	Path string

	Region       string // aws.region
	Profile      string // aws.profile
	KMSKeyID     string // storage.kms_key_id
	StorageClass string // storage.default_storage_class

	// BudgetStore is cost_control.budget_store_location: the budget store the
	// budget-checked commands use when CARGOSHIP_BUDGET_STORE is unset (#1330).
	BudgetStore string

	// RequireLivePricing is cost_control.require_live_pricing: the budget gate
	// refuses to enforce a cost budget on a price from the fallback table
	// (#1391).
	RequireLivePricing bool

	// UploadHistory is cost_control.upload_history_location: "1" or "true"
	// for the default history file, or a file path (#1464). A boolean in the
	// file is "true", or "" for false (#2618). The CARGOSHIP_UPLOAD_HISTORY
	// variable beats it.
	UploadHistory string

	// Pricing is cost_control.pricing's contract pricing (#1391): its
	// Discounts and PriceOverrides, validated. Every other field is unset.
	Pricing awsconfig.PricingConfig

	// RequireEncryption is security.require_encryption.
	RequireEncryption bool
	// SSEDisabled is true when the file sets storage.sse_encryption: false.
	SSEDisabled bool

	// Unread lists the keys the file sets that CargoShip doesn't read, as
	// dotted paths, sorted. cost_control keys are in CostControl instead.
	Unread []string
	// CostControl lists the cost_control keys the file sets that aren't read:
	// all but budget_store_location, require_live_pricing,
	// upload_history_location and the contract pricing. Budgets are kept in the budget store (`cargoship budget set`),
	// not read from here.
	CostControl []string
	// MergedIn names, by section.child, the keys of a section that the
	// section doesn't know and another section does, each with a note that
	// it is ignored here and how to quiet that (#3048 review rounds 2 to 5):
	// one written in the section's own mapping that another section merges
	// or aliases (security: &s {region: …} with aws: *s), and one brought in
	// only through a merge or an alias (a defaults block merged into
	// security that sets region), but for a key the other safeguard section
	// reads, or storage's KMS key or sse_encryption under security, that the
	// section it is for doesn't set to a value: that one is refused (review
	// round 6), under any section (#3072). #3063: and an old-docs budget key
	// cost_control gets only through a merge or an alias that another section
	// knows too (enabled), which the writers don't refuse as a budget. Each is
	// in Unread or CostControl too.
	MergedIn map[string]string

	// OldDefaultStorageClasses is set when the file's
	// security.allowed_storage_classes is oldSetupStorageClasses, in any
	// order, each once: the list cargoship setup wrote into every file it
	// saved before v0.42.0 (#909), and config --show before v0.41.1 (#891).
	// It is CargoShip's default, not a policy the user chose (#2318 review).
	// The key is in Unread all the same: nothing reads it.
	OldDefaultStorageClasses bool

	// InertPolicyKeys lists the SecurityPolicyKeys the file sets to a value
	// that restricts nothing (inertPolicy): no value, an empty one, an empty
	// list or mapping, or a max_file_size of 0, sorted (#2318 review). Each
	// is in Unread too.
	InertPolicyKeys []string
}

// securityPolicyKeys are the security keys that read as policy but that
// nothing enforces (#2318). security.require_encryption, which is enforced,
// isn't among them.
var securityPolicyKeys = []string{
	"security.allowed_regions",
	allowedStorageClassesKey,
	"security.blocked_extensions",
	maxFileSizeKey,
}

// maxFileSizeKey is the policy key whose value is a size.
const maxFileSizeKey = "security.max_file_size"

// SecurityPolicyKeys returns the security keys that read as policy but that
// nothing enforces (#2318), sorted.
func SecurityPolicyKeys() []string { return slices.Sorted(slices.Values(securityPolicyKeys)) }

// securityPolicyKey reports whether key is one of securityPolicyKeys or a key
// under one.
func securityPolicyKey(key string) bool {
	return slices.ContainsFunc(securityPolicyKeys, func(p string) bool {
		return key == p || strings.HasPrefix(key, p+".")
	})
}

// inertPolicy reports whether n, the value of the security policy key key
// with its aliases resolved, restricts nothing (#2318 review): no value, an
// empty one, an empty list, a mapping with no keys once its "<<" merges are
// read ({}, or {<<: *e} where e is {}), or for max_file_size, a size of 0. A
// list with any item in it, a size other than 0, or any other value would
// read as a restriction.
func inertPolicy(key string, n *yaml.Node) bool {
	switch {
	case isNull(n):
		return true
	case n.Kind == yaml.SequenceNode:
		return len(n.Content) == 0
	case n.Kind == yaml.MappingNode:
		entries, err := yamlkeys.Entries(n)
		return err == nil && len(entries) == 0
	case n.Kind == yaml.ScalarNode:
		v := strings.TrimSpace(n.Value)
		return v == "" || (key == maxFileSizeKey && zeroSize(v))
	}
	return false
}

// zeroNumber is a number written as 0: one or more zeros, with a sign or a
// decimal point or neither (0, -0, 0.0, .0).
var zeroNumber = regexp.MustCompile(`^[+-]?(0+\.?0*|\.0+)$`)

// sizeUnits are the units, lower-cased, a size of 0 may be written with.
var sizeUnits = []string{"", "b", "byte", "bytes", "k", "kb", "kib", "m", "mb", "mib", "g", "gb", "gib",
	"t", "tb", "tib", "p", "pb", "pib"}

// zeroSize reports whether v is a size of 0, with or without a unit: 0,
// 0B, 0 GB, 0.0MB. The number is 0 as written (#2318 review round 3): a
// number that only rounds to 0, such as 1e-400, isn't one, and nor is a 0
// followed by anything but a unit (0x).
func zeroSize(v string) bool {
	num, unit := v, ""
	if i := strings.IndexFunc(v, func(r rune) bool { return !strings.ContainsRune("+-.0123456789", r) }); i >= 0 {
		num, unit = v[:i], strings.TrimSpace(v[i:])
	}
	return zeroNumber.MatchString(num) && slices.Contains(sizeUnits, strings.ToLower(unit))
}

// allowedStorageClassesKey is the security key an older setup wrote with
// oldSetupStorageClasses.
const allowedStorageClassesKey = "security.allowed_storage_classes"

// oldSetupStorageClasses is the security.allowed_storage_classes list,
// sorted, that DefaultConfig has held since v0.3.1 and that cargoship setup
// before v0.42.0 and config --show before v0.41.1 wrote into the config
// file. Nothing enforces it.
var oldSetupStorageClasses = []string{"DEEP_ARCHIVE", "GLACIER", "INTELLIGENT_TIERING", "ONEZONE_IA", "STANDARD", "STANDARD_IA"}

// OldSetupListsClass reports whether class, in any case and with '-' for
// '_', is one of the six storage classes of the list an older setup wrote
// (OldDefaultStorageClasses). GLACIER_IR, which came after it, isn't (#2318
// review round 3).
func OldSetupListsClass(class string) bool {
	return slices.Contains(oldSetupStorageClasses, string(awsconfig.NormalizeStorageClass(class)))
}

// isOldDefaultStorageClasses reports whether n, a key's value with its
// aliases resolved, is a list of oldSetupStorageClasses in any order, each
// once.
func isOldDefaultStorageClasses(n *yaml.Node) bool {
	if n == nil || n.Kind != yaml.SequenceNode || len(n.Content) != len(oldSetupStorageClasses) {
		return false
	}
	got := make([]string, 0, len(n.Content))
	for _, c := range n.Content {
		if c = yamlkeys.Deref(c); c == nil || c.Kind != yaml.ScalarNode {
			return false
		}
		got = append(got, c.Value)
	}
	slices.Sort(got)
	return slices.Equal(got, oldSetupStorageClasses)
}

// LoadFileSettings reads the config file ResolveConfigFile finds (or
// explicit), from the handle the search checked (LoadConfigFile, #2709).
// With no config file it returns empty settings and no error.
func LoadFileSettings(explicit string) (*FileSettings, error) {
	cf, _, err := LoadConfigFile(explicit)
	if err != nil {
		return &FileSettings{}, err
	}
	if cf == nil {
		return &FileSettings{}, nil
	}
	return cf.Settings()
}

// ErrUnreadableConfig marks a config file that exists but can't be read or
// parsed (#1349).
var ErrUnreadableConfig = errors.New("the config file can't be read")

// CheckConfigFile reports whether the config file ResolveConfigFile finds (or
// explicit) can be read and parsed, by both readers that use it: the settings
// (ParseFileSettings) and the magika section (viper), each given the bytes
// read from the handle the search checked (LoadConfigFile, #2709). With no
// config file it returns nil. An error names the file and the reason, and
// matches ErrUnreadableConfig (#1349): such a file used to be warned about
// and then ignored, dropping every key in it, security.require_encryption
// included.
func CheckConfigFile(explicit string) error {
	cf, _, err := LoadConfigFile(explicit)
	if err != nil || cf == nil {
		return err
	}
	if _, err := cf.Settings(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnreadableConfig, err)
	}
	v := viper.New()
	if err := cf.ReadInto(v); err != nil {
		return fmt.Errorf("%w: read %s: %w", ErrUnreadableConfig, cf.Path, err)
	}
	if err := checkMagika(v); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUnreadableConfig, cf.Path, err)
	}
	return nil
}

// checkMagika checks the magika: section as the upload commands read it
// (ReadMagika). A value that didn't unmarshal used to turn detection off
// with no word, and a timeout that isn't a duration made each batch time out
// at once (#1464).
func checkMagika(v *viper.Viper) error {
	m, err := ReadMagika(v)
	if err != nil || m == nil {
		return err
	}
	return m.check()
}

// magikaBoolKeys are the magika section's boolean keys.
var magikaBoolKeys = []string{"magika.enabled", "magika.enable_cache", "magika.use_mime_type", "magika.include_scores"}

// ReadMagika reads the magika: section of the config file read into v as
// the upload commands use it: nil when the file sets none, else the defaults
// with the file's keys over them. Its booleans are read by their spelling,
// as the file's other boolean keys are (#2889): yes, on, off and the rest,
// which viper's own decode refused, and nothing but a boolean or one of
// those spellings. ParseFileSettings, which every command runs first
// (CheckConfigFile), refuses what viper can't tell from a plain spelling: a
// quoted value, one tagged !!str, and an empty one.
func ReadMagika(v *viper.Viper) (*MagikaConfig, error) {
	if !v.IsSet("magika") {
		return nil, nil
	}
	m := DefaultConfig().Magika
	if err := v.UnmarshalKey("magika", &m, viper.DecodeHook(magikaValueHook)); err != nil {
		return nil, fmt.Errorf("magika: %w", err)
	}
	return &m, nil
}

// magikaValueHook is the magika section's decode hook: its booleans by
// spelledBoolHook, and its batch_size by wholeNumberHook.
func magikaValueHook(from, to reflect.Type, data any) (any, error) {
	if to.Kind() == reflect.Int {
		return wholeNumberHook(from, to, data)
	}
	return spelledBoolHook(from, to, data)
}

// wholeNumberHook is a decode hook that takes, for an int, only a YAML
// integer (#3027): viper's loose decode read magika.batch_size: 1.5 as 1, a
// quoted "100" as 100, and true as 1, with no word.
func wholeNumberHook(_, to reflect.Type, data any) (any, error) {
	if to.Kind() != reflect.Int {
		return data, nil
	}
	switch d := data.(type) {
	case int, int64, uint64:
		return d, nil
	case string:
		return nil, fmt.Errorf("must be a whole number, unquoted, such as 100, not the string %q", d)
	}
	return nil, fmt.Errorf("must be a whole number, such as 100, not %v", data)
}

// spelledBoolHook is a decode hook that reads a value decoded into a
// boolean as the config file's boolean keys read a plain value
// (spelledBool), and refuses any but a boolean or a string (#2889): viper's
// loose decode read a 1 as true, and refused yes.
func spelledBoolHook(_, to reflect.Type, data any) (any, error) {
	if to.Kind() != reflect.Bool {
		return data, nil
	}
	switch d := data.(type) {
	case bool:
		return d, nil
	case string:
		return spelledBool(d)
	}
	return nil, fmt.Errorf("must be true or false, not %v", data)
}

// EffectiveBatchSize is the number of files the detector gives each Magika
// run for m: its BatchSize, or, at 0, the default (#2616). check refuses a
// negative one (#3027); below 1 is the default here all the same, for an m
// that wasn't checked. config --show shows it (#3027), as it shows each
// value as the commands take it (#2896).
func (m MagikaConfig) EffectiveBatchSize() int {
	if m.BatchSize < 1 {
		return DefaultConfig().Magika.BatchSize
	}
	return m.BatchSize
}

// check refuses what the upload commands can't use of m (#1464). A
// batch_size of 0 isn't refused: the detector uses the default (#2616). A
// negative one is (#3027): it was taken for the default too, and reads as a
// mistake, not a choice.
func (m MagikaConfig) check() error {
	if d, err := time.ParseDuration(m.Timeout); err != nil || d <= 0 {
		return fmt.Errorf("magika.timeout must be a duration above zero, such as 30s, not %q", m.Timeout)
	}
	if m.BatchSize < 0 {
		return fmt.Errorf("magika.batch_size must be 0, for the default of %d, or more, not %d",
			DefaultConfig().Magika.BatchSize, m.BatchSize)
	}
	return nil
}

// ReadFileSettings reads the settings of the YAML config file at path.
func ReadFileSettings(path string) (*FileSettings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return &FileSettings{Path: path}, fmt.Errorf("read %s: %w", path, err)
	}
	return ParseFileSettings(path, data)
}

// ParseFileSettings reads the settings of data, the YAML config file at
// path, as ReadFileSettings does, without reading path.
func ParseFileSettings(path string, data []byte) (*FileSettings, error) {
	s := &FileSettings{Path: path}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return s, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc.Kind == 0 || (doc.Kind == yaml.DocumentNode && len(doc.Content) == 0) {
		return s, nil // empty, or only comments
	}
	if err := checkTop(path, &doc); err != nil {
		return s, err
	}
	// Keys are read whatever their case, as viper reads them (#1614).
	if err := foldKeyCase(doc.Content[0]); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}

	// One Reader for the walk and the contract-pricing reader: each mapping is
	// read once, and all they read counts against one budget (#1644).
	r := yamlkeys.NewReader(maxExpandedKeys)
	lv, err := leafKeys(r, doc.Content[0])
	if err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	leaves := lv.nodes
	// #1644: a read section set to a value or a list (security: true), or
	// a list or a mapping where a read key takes one value, read as unset.
	// Each is refused, like a file that can't be parsed.
	for _, key := range slices.Sorted(maps.Keys(leaves)) {
		if n := leaves[key]; readSection(key) && !isNull(n) && n.Kind != yaml.MappingNode {
			return s, fmt.Errorf("%s: %s must be a mapping of its keys, not %s (%s)", path, key, nodeKind(n), lv.where(key, n))
		}
	}
	for _, sk := range []struct {
		key string
		dst *string
	}{
		{"aws.region", &s.Region},
		{"aws.profile", &s.Profile},
		{"storage.kms_key_id", &s.KMSKeyID},
		{"storage.default_storage_class", &s.StorageClass},
		{budgetStoreKey, &s.BudgetStore},
		{uploadHistoryKey, &s.UploadHistory},
	} {
		n, ok := leaves[sk.key]
		switch {
		case !ok && lv.maps[sk.key] != nil:
			return s, fmt.Errorf("%s: %s takes one value, not a mapping (%s)", path, sk.key, lv.where(sk.key, lv.maps[sk.key]))
		case !ok || isNull(n):
			// unset; a "~" read as the value "~"
		case n.Kind != yaml.ScalarNode:
			return s, fmt.Errorf("%s: %s takes one value, not %s (%s)", path, sk.key, nodeKind(n), lv.where(sk.key, n))
		case sk.key == "aws.region" && untextual(n) != "":
			// #2708: no store's region is a number or a boolean. Read as
			// text, aws.region: 12 sent every request to s3.12.amazonaws.com.
			return s, fmt.Errorf("%s: aws.region takes a region's name, such as us-east-1, not the %s %s (%s)", path,
				untextual(n), n.Value, lv.where(sk.key, n))
		default:
			*sk.dst = strings.TrimSpace(n.Value)
		}
	}
	// #2618: upload_history_location is a boolean or a path. A boolean, in
	// any spelling the boolean keys take (True, yes, off), is read as one: it
	// was read as the relative path "True", which every command that uses the
	// history refuses. false turns the history off. A quoted value is a path.
	if n := leaves[uploadHistoryKey]; n != nil && n.Kind == yaml.ScalarNode && (n.Style == 0 || n.Tag == "!!bool") {
		if on, err := decodeBool(n); err == nil {
			s.UploadHistory = ""
			if on {
				s.UploadHistory = "true"
			}
		}
	}
	s.StorageClass = strings.ToUpper(s.StorageClass)
	// A boolean key that isn't true or false is refused, like a file that
	// can't be parsed (#1349, #1460). Ignoring it turned the setting off: a
	// quoted require_encryption: "true" disabled enforcement while config
	// --show printed true, and a bad require_live_pricing enforced budgets on
	// the prices the user said not to trust.
	//
	// #2889: the magika booleans too, which the upload commands read through
	// viper (ReadMagika). Its loose decode read a quoted "true" and a 1 as
	// true, and refused yes and off, which the keys here take.
	type boolKey struct {
		key string
		set func(bool) // nil for a key only checked here
	}
	bools := []boolKey{
		{requireLivePricingKey, func(v bool) { s.RequireLivePricing = v }},
		{requireEncryptionKey, func(v bool) { s.RequireEncryption = v }},
		{sseEncryptionKey, func(v bool) { s.SSEDisabled = !v }},
	}
	for _, key := range magikaBoolKeys {
		bools = append(bools, boolKey{key: key})
	}
	for _, b := range bools {
		n, ok := leaves[b.key]
		if !ok {
			if m := lv.maps[b.key]; m != nil { // #1644: flattened, it read as unset
				return s, fmt.Errorf("%s: %s must be true or false, not a mapping (%s)", path, b.key, lv.where(b.key, m))
			}
			continue
		}
		v, err := decodeBool(n)
		if err != nil {
			return s, fmt.Errorf("%s: %s %w", path, b.key, err)
		}
		if b.set != nil {
			b.set(v)
		}
	}
	// Contract pricing (#1391): a value it can't use is refused like a file
	// that can't be parsed, since ignoring it would misstate every cost.
	pricing, err := readPricing(r, doc.Content[0])
	if err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	s.Pricing = pricing.cfg

	// #1644: an anchor's key that a read key uses through an alias is the
	// value that key reads, so it isn't reported as having no effect. A key
	// reached through an alias that nothing reads still is. #2318 review
	// round 3: a security policy key isn't one. Its value is a policy all the
	// same, which nothing enforces, so a read key aliasing its anchor
	// (allowed_storage_classes: &c GLACIER, then default_storage_class: *c)
	// hid it from both the refusal and the warning.
	used := map[*yaml.Node]bool{}
	for key, n := range leaves {
		if isReadKey(key) || pricing.read[key] {
			used[n] = true
		}
	}
	// #3048 review rounds 2 to 5: a key of a section that the section
	// doesn't know. Written in the section's own mapping, it is another
	// section's, and warned of as ignored here, when another section has
	// that mapping, merging or aliasing it, and knows the key; under
	// cost_control or security it is refused otherwise, as a misspelling or
	// as another section's key in the wrong place. Brought in only through a
	// merge or an alias, it is refused under those two when no section knows
	// it (a misspelling), or when it is a key the other one reads (or
	// storage's KMS key or sse_encryption, under security) and that section
	// doesn't set it to a value, so the safeguard isn't in effect where it
	// seems to be (safeguardHome, isSet); it is warned of as another
	// section's otherwise, a budget or a policy the other knows but doesn't
	// read among them (review round 6). A defaults block merged into
	// security that also sets region is warned of, as v0.56.0 ran it.
	//
	// #3072: a safeguard key brought into any other section is refused the
	// same way when its own section doesn't set it, and one written in place
	// in aws or another section that isn't a safeguard section is too; with
	// its own section setting it, it is warned of, as before.
	//
	// #3063: storage is a safeguard section too (safeguardSections), so a key
	// it doesn't know is refused there as under cost_control and security.
	//
	// #3063: an old-docs budget key (legacyCostControlKeys) that cost_control
	// gets only through a merge or an alias, from a block whose key another
	// section knows too (enabled, magika's and metrics'), is that block's: it
	// is warned of as ignored here, and the writers don't refuse it as a
	// budget.
	known := sectionKeys()
	sections := slices.Sorted(maps.Keys(known))
	shared := sharedMappings(lv, sections)
	checked := map[string]bool{} // each section.child once, however many leaves it has
	var typos []string
	misplaced := map[string]string{}
	for key := range leaves {
		sc := sectionChild(key, sections)
		if sc == "" || checked[sc] {
			continue
		}
		checked[sc] = true
		section, child, _ := strings.Cut(sc, ".")
		knowers := knownElsewhere(known, sections, section, child)
		where := lv.whereKey(sc)
		note := func(text string) {
			if s.MergedIn == nil {
				s.MergedIn = map[string]string{}
			}
			s.MergedIn[sc] = text
		}
		inPlace := lv.via[section] == 0 && shared.writesOwn(section, child)
		if slices.Contains(known[section], child) {
			// #3077 review round 2: only from a block a section that knows
			// the key takes it from too; one only cost_control takes is the
			// old docs' key, there in an anchor.
			if sharers := shared.sharers(section, lv.keys[sc], knowers); section == costControlSection &&
				slices.Contains(legacyCostControlKeys, child) && !inPlace && len(sharers) > 0 {
				takes := "takes"
				if len(sharers) > 1 {
					takes = "take"
				}
				note(fmt.Sprintf("%s (%s) is ignored here: it is a key of %s, which %s it from the same block, "+
					"and no release read %s's. Merge into %s only its own keys to quiet this",
					sc, where, joinAnd(sharers), takes, section, section))
			}
			continue
		}
		if sc == oldStorageClassKey { // #3077 review round 2
			if msg := lv.storageClassRename(sc, where); msg != "" {
				misplaced[sc] = msg
			}
			continue
		}
		guarded := slices.ContainsFunc(safeguardSections, func(g safeguardSection) bool { return g.name == section })
		home := safeguardHome(child, knowers)
		fix := " from the anchor"
		if inPlace {
			fix = ""
		}
		// #3077 review round 5, one rule for a safeguard key in another
		// section, wherever it is written: it is refused only when the value
		// it would set, read as home's reader reads it, differs from the one
		// home reads, its own when set, else the default (strayDiffers).
		// Otherwise it is warned of, as v0.56.0 ran it. Rounds 2 to 4 judged
		// it by pieces: whether home set the key, or could reach the
		// stray's block, or the stray was null.
		//
		// Round 6: a boolean written quoted is judged by its spelling
		// (quotedBool), and the advice says to write it unquoted.
		refusal, homeSet, differs := "", false, false
		quoted, setUnder := "", "set it under" // quoted: `"true", quoted, `
		if _, ok := lv.quotedBool(sc, child); ok {
			form, how := stringForm(lv.nodes[sc])
			quoted, setUnder = fmt.Sprintf("%q, %s, ", lv.nodes[sc].Value, form), "write it "+how+" under"
		}
		if home != "" {
			differs, homeSet = lv.strayDiffers(sc, home, child)
			switch {
			case differs && homeSet:
				refusal = lv.strayConflict(sc, where, home, child, fix)
			case differs:
				refusal = fmt.Sprintf("%s (%s) is %sa key of %s, not %s, and %s doesn't set it, so it isn't in effect: "+
					"%s %s, or remove it%s", sc, where, quoted, home, section, home, setUnder, home, fix)
			}
		}
		switch {
		case inPlace:
			if owner := shared.owner(section, child, known); owner != "" && refusal != "" {
				misplaced[sc] = refusal
			} else if owner != "" {
				note(fmt.Sprintf("%s (%s) is ignored here: it is a key of %s, which shares %s's mapping. "+
					"Give each section a mapping of its own keys to quiet this", sc, where, owner, section))
			} else if guarded && len(knowers) == 0 {
				typos = append(typos, sc) // whatever its value (#3063)
			} else if guarded && home != "" && refusal != "" && homeSet {
				misplaced[sc] = refusal
			} else if guarded && home != "" && refusal != "" && quoted != "" {
				misplaced[sc] = fmt.Sprintf("%s (%s) is %sa key of %s, not %s: %s %s, or remove it",
					sc, where, quoted, home, section, setUnder, home)
			} else if guarded && (home != "" && refusal != "" || home == "" && lv.isSet(sc)) {
				misplaced[sc] = fmt.Sprintf("%s (%s) is a key of %s, not %s: %s, or remove it",
					sc, where, joinAnd(knowers), section, moveUnder(knowers))
			} else if !guarded && refusal != "" {
				misplaced[sc] = refusal
			}
		case len(knowers) == 0:
			if guarded {
				typos = append(typos, sc)
			}
		case refusal != "":
			misplaced[sc] = refusal
		default:
			note(fmt.Sprintf("%s (%s) is ignored here: it is a key of %s. Merge into %s only its own keys to quiet this",
				sc, where, joinAnd(knowers), section))
		}
		// Round 6: at the value read, a quoted boolean is warned of, and
		// said to be one its section would refuse.
		if home != "" && quoted != "" && !differs {
			note(fmt.Sprintf("%s (%s) is ignored here: it is a key of %s, and %sis a string, which %s.%s would refuse: "+
				"%s %s, or remove it", sc, where, home, quoted, home, child, setUnder, home))
		}
	}
	for key := range leaves {
		// #3048 review: the keys above are refused whatever aliases their
		// value; the anchor exemption below took a misspelled key whose value
		// a read key aliases (require_encrypton: &t true, then
		// sse_encryption: *t) for an anchor, so it was neither refused nor
		// warned of.
		switch {
		// The exemption is for an anchor outside the sections (common:),
		// there for a read key to alias. A key of a section is that
		// section's, read or not, whatever aliases its value.
		case sectionChild(key, sections) == "" && lv.via[key] == 0 && used[leaves[key]] && !isReadKey(key) &&
			!pricing.read[key] && !securityPolicyKey(key):
		case key == pricingSection || strings.HasPrefix(key, pricingSection+"."):
			if !pricing.read[key] {
				s.CostControl = append(s.CostControl, key)
			}
		case isReadKey(key):
		case key == costControlSection || strings.HasPrefix(key, costControlSection+"."):
			s.CostControl = append(s.CostControl, key)
		default:
			s.Unread = append(s.Unread, key)
		}
	}
	if len(typos) > 0 || len(misplaced) > 0 {
		var refusals []string
		if len(typos) > 0 {
			slices.Sort(typos)
			refusals = append(refusals, unknownSafeguardKeyError(lv, typos).Error())
		}
		for _, sc := range slices.Sorted(maps.Keys(misplaced)) {
			refusals = append(refusals, misplaced[sc])
		}
		return s, fmt.Errorf("%s: %w", path, errors.New(strings.Join(refusals, ". ")))
	}
	s.OldDefaultStorageClasses = isOldDefaultStorageClasses(leaves[allowedStorageClassesKey])
	for _, key := range securityPolicyKeys {
		if n, ok := leaves[key]; ok && inertPolicy(key, n) {
			s.InertPolicyKeys = append(s.InertPolicyKeys, key)
		}
	}
	sort.Strings(s.InertPolicyKeys)
	sort.Strings(s.Unread)
	sort.Strings(s.CostControl)
	return s, nil
}

// checkTop refuses doc, the YAML config file at path, unless it is one
// mapping, with the format floor (#3166), checked before any key is read.
func checkTop(path string, doc *yaml.Node) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s is not a YAML mapping", path)
	}
	return checkFloor(path, doc.Content[0])
}

// decodeBool decodes a boolean key's value node. Anything but a YAML boolean
// is an error that completes "<key> must be true or false, not ...": a quoted
// "true" is a string, 1 is a number, and an empty value is no value (#1460).
//
// #2664: a plain value is read by its spelling, the YAML 1.1 ones (yes, on,
// off) too, and a quoted value, or one tagged !!str, is a string whatever it
// spells. yaml.v3 reads a string into a bool by the YAML 1.1 spellings, so a
// quoted "yes" or "off" was read as a boolean while a quoted "true" was
// refused: whether the quotes were refused hung on the word inside them.
func decodeBool(n *yaml.Node) (bool, error) {
	switch {
	case n.Kind == yaml.SequenceNode:
		return false, errors.New("must be true or false, not a list")
	case n.Kind == yaml.MappingNode:
		return false, errors.New("must be true or false, not a mapping")
	case n.Kind != yaml.ScalarNode:
		return false, errors.New("must be true or false")
	case n.Tag == "!!null":
		return false, errors.New("must be true or false, not an empty value")
	case n.Style&yaml.TaggedStyle != 0 && n.ShortTag() == "!!bool":
		// #2664 review: an explicit !!bool says the value is a boolean, quoted
		// or not, so it is read by its spelling, as a plain value is. The
		// quoted-value check, made first, refused !!bool "true", valid YAML
		// for true that v0.54.0 read so, and upload_history_location took a
		// tagged quoted false for the path "false". yaml.v3 reads only true
		// and false under the tag, so !!bool off was refused as well.
		return spelledBool(n.Value)
	case n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0:
		return false, fmt.Errorf("must be true or false, not %q: a quoted value is a string, so remove the quotes", n.Value)
	case n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return false, fmt.Errorf("must be true or false, not %q: a block of text is a string", n.Value)
	case n.Style&yaml.TaggedStyle != 0 && n.ShortTag() == "!!str":
		return false, fmt.Errorf("must be true or false, not %q: a value tagged !!str is a string, so remove the tag", n.Value)
	}
	// Into a pointer, so a null that a node built from a string resolves to
	// ("~", "null"), which no parse tagged, is no value rather than false.
	var b *bool
	if err := n.Decode(&b); err != nil || b == nil {
		return false, fmt.Errorf("must be true or false, not %q", n.Value)
	}
	return *b, nil
}

// spelledBool reads value as a plain boolean key's value is read: true,
// yes, on and the rest, in their capitalizations, and their false ones.
// Anything else, an empty or null value included, is an error that
// completes "<key> must be true or false, not ...".
func spelledBool(value string) (bool, error) {
	var b *bool
	if err := (&yaml.Node{Kind: yaml.ScalarNode, Value: value}).Decode(&b); err != nil || b == nil {
		return false, fmt.Errorf("must be true or false, not %q", value)
	}
	return *b, nil
}

// viperData is data as viper is to read it (#2940). A value tagged !!bool in
// a spelling yaml.v3 reads only untagged (yes, on, off, n, ...) is written as
// the true or false spelledBool reads it as: viper's decode refused it
// ("cannot decode !!str `off` as a !!bool"), so every command stopped with
// exit 2 on a file whose settings read the value by its spelling (decodeBool,
// #2664). Data with no such value, or that doesn't parse, is data itself, so
// viper reads the bytes read, and refuses what it refused.
func viperData(data []byte) []byte {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || !spellTaggedBools(&doc) {
		return data
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return data
	}
	return out
}

// spellTaggedBools writes, in n and under it, each value tagged !!bool that
// yaml.v3 can't read under the tag but spelledBool reads, as true or false,
// and reports whether it wrote one. An alias isn't followed: the value it
// names is written where it is anchored, once.
func spellTaggedBools(n *yaml.Node) bool {
	wrote := false
	if n.Kind == yaml.ScalarNode && n.Style&yaml.TaggedStyle != 0 && n.ShortTag() == "!!bool" {
		var b bool
		if n.Decode(&b) != nil {
			if b, err := spelledBool(n.Value); err == nil {
				n.Value, wrote = strconv.FormatBool(b), true
			}
		}
	}
	for _, c := range n.Content {
		if spellTaggedBools(c) {
			wrote = true
		}
	}
	return wrote
}

// ParseBool reads s as a boolean key of the config file reads a plain
// value: true for true, True, TRUE, yes, on, y and their capitalizations,
// false for false, no, off, n and theirs (decodeBool). ok is false for
// anything else, an empty or null value included. CARGOSHIP_UPLOAD_HISTORY
// takes these spellings, as cost_control.upload_history_location does
// (#2664).
func ParseBool(s string) (value, ok bool) {
	b, err := spelledBool(s)
	return b, err == nil
}

// maxExpandedKeys bounds the work of reading a config file (#1644): the keys
// the settings walk and the contract-pricing reader read, each alias's
// counted at every use, the keys and merge items read to find them, and the
// items of each list the pricing reader reads (see yamlkeys.Reader). A few
// aliases of aliases can name millions of keys, a few aliases of a mapping
// that merges many can read millions of mappings for a few keys, and
// thousands of discounts can each name one long list. yaml.v3 refuses those
// as "excessive aliasing" too. A config file has dozens of keys, so one with
// more than this and no alias is refused as well.
const maxExpandedKeys = 10000

// leaves are a mapping's leaf keys as dotted paths, each with its value node,
// through aliases and "<<" merge keys (#1644).
type leaves struct {
	nodes map[string]*yaml.Node
	// maps are the keys whose value is a mapping with keys, which the walk
	// broke into its leaves, each with the mapping.
	maps map[string]*yaml.Node
	// via is the line of the alias or merge key a leaf or a mapping is
	// reached through, the nearest the top, or 0. The value's own line is the
	// anchor's.
	via map[string]int
	// keys are the key nodes of the leaves and the maps: where each key is
	// written, for a refusal of the key itself (#3048).
	keys map[string]*yaml.Node
}

// where names the line of key's value n for a refusal: the anchor's line
// and the alias's when key is reached through one.
func (l leaves) where(key string, n *yaml.Node) string {
	if v := l.via[key]; v != 0 && v != n.Line {
		return fmt.Sprintf("line %d, through the alias at line %d", n.Line, v)
	}
	return fmt.Sprintf("line %d", n.Line)
}

// leafKeys returns the leaf keys of mapping m (#1644), read with r.
func leafKeys(r *yamlkeys.Reader, m *yaml.Node) (leaves, error) {
	f := flattener{
		leaves: leaves{nodes: map[string]*yaml.Node{}, maps: map[string]*yaml.Node{}, via: map[string]int{},
			keys: map[string]*yaml.Node{}},
		inside: map[*yaml.Node]bool{},
		r:      r,
	}
	entries, err := r.Entries(m)
	if err != nil {
		return leaves{}, fmt.Errorf("%s: %w", keyOrTop(""), err)
	}
	if err := f.flatten("", m, entries, 0, 0); err != nil {
		return leaves{}, err
	}
	return f.leaves, nil
}

// flattener is one leafKeys walk.
type flattener struct {
	leaves
	inside map[*yaml.Node]bool // mappings on the current path
	r      *yamlkeys.Reader    // reads each mapping once, within the budget
}

// flatten records the leaf keys of mapping m, whose entries are entries,
// under prefix, as a YAML decoder reads them: an alias is the node it names,
// and a "<<" merge key's mappings are merged in (#1644). They were taken for
// leaves, so a read key reached through either was dropped. A sequence, a
// scalar or an empty mapping is a leaf, its value dereferenced. via is the
// line of the alias prefix is reached through, or 0.
//
// An alias of a mapping the walk is inside is refused, as yaml.v3 refuses it
// ("anchor value contains itself"): with no record of the path, `a: &a {b:
// *a, c: *a}` walked 2^64 paths, and every command hung reading the file. So
// is a file that takes more than maxExpandedKeys keys and merge items to read
// (f.r's budget).
func (f *flattener) flatten(prefix string, m *yaml.Node, entries []yamlkeys.Entry, via, depth int) error {
	f.inside[m] = true
	defer delete(f.inside, m)
	for _, e := range entries {
		key := e.Key.Value
		if prefix != "" {
			key = prefix + "." + key
		}
		val := yamlkeys.Deref(e.Value)
		if val == nil {
			return fmt.Errorf("%s: aliases nested deeper than %d", key, yamlkeys.MaxDepth)
		}
		at := via
		switch {
		case at != 0:
		case e.Merge != nil:
			at = e.Merge.Line
		case e.Value.Kind == yaml.AliasNode:
			at = e.Value.Line
		}
		f.keys[key] = e.Key
		if val.Kind == yaml.MappingNode && depth < yamlkeys.MaxDepth {
			if f.inside[val] {
				return fmt.Errorf("%s: the alias at line %d names a mapping it's inside (a recursive alias)", key, e.Value.Line)
			}
			sub, err := f.r.Entries(val)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			if len(sub) > 0 {
				f.maps[key], f.via[key] = val, at
				if err := f.flatten(key, val, sub, at, depth+1); err != nil {
					return err
				}
				continue
			}
		}
		f.nodes[key], f.via[key] = val, at
	}
	return nil
}

// keyOrTop names prefix in an error: the top level when it is "".
func keyOrTop(prefix string) string {
	if prefix == "" {
		return "the top level"
	}
	return prefix
}

// untextual names what YAML reads scalar n as when that isn't text: "number"
// for 12 or 1.5, "boolean" for true, "" for any other, a quoted "12" among
// them (#2708).
func untextual(n *yaml.Node) string {
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return ""
	}
	switch n.ShortTag() {
	case "!!int", "!!float":
		return "number"
	case "!!bool":
		return "boolean"
	}
	return ""
}

// nodeKind names a node's kind for a refusal: "a list", "a mapping" or "a
// value".
func nodeKind(n *yaml.Node) string {
	switch n.Kind {
	case yaml.SequenceNode:
		return "a list"
	case yaml.MappingNode:
		return "a mapping"
	}
	return "a value"
}

// readSection reports whether key is a section that holds read keys (aws,
// storage, cost_control.pricing), not a read key itself.
func readSection(key string) bool {
	for _, r := range readKeys {
		if strings.HasPrefix(r, key+".") {
			return true
		}
	}
	return false
}

// isReadKey reports whether key is read: a read key, a key under a read
// section, or an empty section that holds read keys (a bare "aws:").
func isReadKey(key string) bool {
	// Key case was folded as the file was read (foldKeyCase), as viper folds
	// it, so Magika.Enabled is magika.enabled here (#1651, #1614).
	for _, r := range readKeys {
		if key == r || strings.HasPrefix(key, r+".") || strings.HasPrefix(r, key+".") {
			return true
		}
	}
	return false
}

// ReadKeys returns the config-file keys CargoShip reads, for documentation and
// messages. A section name covers every key under it.
func ReadKeys() []string {
	return append([]string(nil), readKeys...)
}
