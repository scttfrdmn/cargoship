package config

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// safeguardSection is a section of the config file whose keys turn a
// safeguard on, so that a misspelled one leaves the safeguard off, or makes
// it err low, while the run goes on (#3048): it is refused, as a key under
// cost_control.pricing that CargoShip doesn't read is (#3022).
type safeguardSection struct {
	name string
	// read are the keys of the section the commands read.
	read []string
	// unread are the keys of the section that are documented, or that
	// another reader of such a file takes, and that the commands don't read.
	// Each is warned about as it was, not refused; a budget among them is
	// refused by the budget-checked commands (#1694), and a security policy
	// by the writers (#2318).
	unread []string
	// safeguards are the keys of read that are a safeguard wherever the file
	// sets them: brought into or written in another section, one isn't in
	// effect, and is refused when this section doesn't set it (#3072).
	safeguards []string
	// risk ends the refusal: what a misspelled key of the section leaves.
	risk string
}

// costControlReadKeys are the cost_control keys the commands read: those
// readKeys names, and the pricing section (readPricing).
var costControlReadKeys = []string{"budget_store_location", "require_live_pricing", "upload_history_location", "pricing"}

// costControlUnreadKeys are the keys of cargoship-cost's cost_control
// (pkg/aws/config.CostControlConfig) that the commands don't read:
// examples/cost-config.yaml shows them, and docs/reference/configuration.md
// names the budgets among them. TestCostControlUnreadKeys_AreTheCostTools
// keeps the two lists the struct's keys.
var costControlUnreadKeys = []string{"max_monthly_budget", "alert_threshold", "budget_periods",
	"active_budget_period_index", "project_budgets", "global_budget", "auto_optimize", "require_approval_over",
	"reporting"}

// legacyCostControlKeys are the cost_control keys CargoShip's own docs once
// told users to set in ~/.cargoship.yaml, as a global budget, and no release
// read: docs/guides/config/files.md through v0.45.0 (enabled, max_budget,
// alert_threshold, max_volume_gb, volume_alert_threshold) and docs/BUDGET.md
// from v0.7.3 to v0.13.2 (those, and the period and grant keys). They are
// keys cost_control knows, so not refused as misspelled (#3048); the
// budget-checked commands refuse them as budgets (#3063).
var legacyCostControlKeys = []string{"enabled", "max_budget", "max_volume_gb", "volume_alert_threshold",
	"period_type", "period_start", "period_end", "grant_name", "enable_rollover"}

// storageReadKeys are the storage keys the commands read (readKeys).
var storageReadKeys = []string{"default_storage_class", "kms_key_id", "sse_encryption"}

// storageUnreadKeys are the storage keys StorageConfig has that the commands
// don't read; config --validate-detailed tests access to default_bucket.
// The struct's keys are the same at every tag (#3063).
var storageUnreadKeys = []string{"default_bucket", "object_tagging", "metadata_directive"}

// oldStorageClassKey is the storage key CargoShip's own docs once told users
// to set, and no release read: storage_class, in docs/USER_GUIDE.md from
// v0.3.1 to v0.13.2 (as "cargoship config set storage.storage_class
// deep-archive", a command no release had). The writers stored in STANDARD
// all the same, as with a misspelled default_storage_class, so it is
// refused, saying to rename it (#3077 review round 2; #3063 kept it as a
// warning). The old project plan's lifecycle_enabled and replication, under
// a path no release read (~/.cargoship/config.yaml), are refused as
// misspelled, as its security keys are (#3048).
const oldStorageClassKey = "storage.storage_class"

// safeguardSections are the sections whose keys are refused when they aren't
// theirs (#3048), storage among them (#3063): a misspelled kms_key_id left
// new objects on S3's default encryption. aws and magika aren't among them: a
// key there that nothing reads loses a preference, not a safeguard, and is
// warned about, but for another section's safeguard key that isn't in effect
// (#3072).
var safeguardSections = []safeguardSection{
	{
		name:       costControlSection,
		read:       costControlReadKeys,
		unread:     append(slices.Clone(costControlUnreadKeys), legacyCostControlKeys...),
		safeguards: costControlReadKeys,
		risk: "a misspelled budget_store_location or require_live_pricing would leave the budget gate enforcing " +
			"from another store, or on CargoShip's table prices",
	},
	{
		name:       "security",
		read:       []string{"require_encryption"},
		unread:     securityPolicyNames(),
		safeguards: []string{"require_encryption"},
		risk:       "a misspelled require_encryption would leave the writers running without a KMS key",
	},
	{
		name:       "storage",
		read:       storageReadKeys,
		unread:     storageUnreadKeys,
		safeguards: storageEncryptionKeys,
		risk: "a misspelled kms_key_id would leave new objects on S3's default encryption rather than the KMS key, " +
			"and a misspelled default_storage_class would store them in STANDARD",
	},
}

// securityPolicyNames are securityPolicyKeys' names within security.
func securityPolicyNames() []string {
	names := make([]string, 0, len(securityPolicyKeys))
	for _, k := range securityPolicyKeys {
		names = append(names, strings.TrimPrefix(k, "security."))
	}
	return names
}

// unknownSafeguardKeyError refuses keys, the keys directly under a
// safeguardSection a file sets that no section knows, sorted, naming each
// with its line, and what its section takes.
func unknownSafeguardKeyError(lv leaves, keys []string) error {
	first := keys[0]
	section, _, _ := strings.Cut(first, ".")
	i := slices.IndexFunc(safeguardSections, func(s safeguardSection) bool { return s.name == section })
	s := safeguardSections[i]
	msg := fmt.Sprintf("%s (%s) is not a key CargoShip reads: %s takes %s. Refused, since %s: fix the key or remove it",
		first, lv.whereKey(first), s.name, joinAnd(s.read), s.risk)
	if len(keys) > 1 {
		more := make([]string, 0, len(keys)-1)
		for _, k := range keys[1:] {
			more = append(more, fmt.Sprintf("%s (%s)", k, lv.whereKey(k)))
		}
		msg += fmt.Sprintf(". Nor is %s", joinAnd(more))
	}
	return errors.New(msg)
}

// whereKey names the line of key itself for a refusal, and the alias's or
// merge key's when key is reached through one.
func (l leaves) whereKey(key string) string {
	k := l.keys[key]
	if k == nil {
		return "line unknown"
	}
	return l.where(key, k)
}

// joinAnd joins items as a list in prose: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// sectionKeys are the keys each section of the config file knows, by
// section: its Config struct's yaml keys, the keys the commands read there,
// and for cost_control, which Config doesn't have, its read and unread keys
// (safeguardSections), cargoship-cost's among them (#3048 review round 3).
func sectionKeys() map[string][]string {
	known := map[string][]string{}
	add := func(section, child string) {
		if !slices.Contains(known[section], child) {
			known[section] = append(known[section], child)
		}
	}
	typ := reflect.TypeFor[Config]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		section, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if section == "" || f.Type.Kind() != reflect.Struct {
			continue
		}
		known[section] = []string{}
		for j := range f.Type.NumField() {
			if child, _, _ := strings.Cut(f.Type.Field(j).Tag.Get("yaml"), ","); child != "" && child != "-" {
				add(section, child)
			}
		}
	}
	for _, sg := range safeguardSections {
		for _, child := range append(slices.Clone(sg.read), sg.unread...) {
			add(sg.name, child)
		}
	}
	for _, k := range readKeys {
		section, rest, _ := strings.Cut(k, ".")
		child, _, _ := strings.Cut(rest, ".")
		add(section, child)
	}
	return known
}

// sectionChild returns the key directly under one of sections that key is
// set through ("security.x" for "security.x.y"), or "" when key isn't
// under one.
func sectionChild(key string, sections []string) string {
	section, rest, ok := strings.Cut(key, ".")
	if !ok || !slices.Contains(sections, section) {
		return ""
	}
	child, _, _ := strings.Cut(rest, ".")
	return section + "." + child
}

// sectionMappings are, for each section the file sets, its mapping and the
// mappings it reaches through "<<" merges and merge lists, its own merged
// mappings' too (#3048 review round 4).
type sectionMappings struct {
	own     map[string]*yaml.Node
	reaches map[string]map[*yaml.Node]bool
}

// sharedMappings returns lv's sections' mappings, of sections.
func sharedMappings(lv leaves, sections []string) sectionMappings {
	m := sectionMappings{own: map[string]*yaml.Node{}, reaches: map[string]map[*yaml.Node]bool{}}
	for _, section := range sections {
		if own := lv.maps[section]; own != nil {
			m.own[section] = own
			m.reaches[section] = map[*yaml.Node]bool{}
			reach(own, m.reaches[section])
		}
	}
	return m
}

// reach adds to set mapping n and each mapping it merges, through "<<" and
// a merge list, and theirs. A mapping already in set is not walked again,
// so each is walked once.
func reach(n *yaml.Node, set map[*yaml.Node]bool) {
	n = yamlkeys.Deref(n)
	if n == nil || n.Kind != yaml.MappingNode || set[n] {
		return
	}
	set[n] = true
	for i := 0; i+1 < len(n.Content); i += 2 {
		if !yamlkeys.IsMergeKey(n.Content[i]) {
			continue
		}
		v := yamlkeys.Deref(n.Content[i+1])
		if v != nil && v.Kind == yaml.SequenceNode {
			for _, item := range v.Content {
				reach(item, set)
			}
			continue
		}
		reach(v, set)
	}
}

// writes reports whether mapping n writes key, not through a merge.
func writes(n *yaml.Node, key string) bool {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i]; !yamlkeys.IsMergeKey(k) && k.Value == key {
			return true
		}
	}
	return false
}

// writesOwn reports whether section's own mapping writes child, not through
// a merge.
func (m sectionMappings) writesOwn(section, child string) bool {
	own := m.own[section]
	return own != nil && writes(own, child)
}

// owner returns another section that knows child (known) and has section's
// own mapping, as its own or by merging or aliasing it (reach), or "": the
// section a key section's own mapping writes is for, whichever section holds
// the anchor (#3048 review round 4).
func (m sectionMappings) owner(section, child string, known map[string][]string) string {
	own := m.own[section]
	if own == nil {
		return ""
	}
	for _, other := range slices.Sorted(maps.Keys(m.own)) {
		if other != section && slices.Contains(known[other], child) && m.reaches[other][own] {
			return other
		}
	}
	return ""
}

// knownElsewhere returns the sections, of sections, other than section that
// know child (known), sorted.
func knownElsewhere(known map[string][]string, sections []string, section, child string) []string {
	var knowers []string
	for _, other := range sections {
		if other != section && slices.Contains(known[other], child) {
			knowers = append(knowers, other)
		}
	}
	return knowers
}

// storageEncryptionKeys are the storage keys security.require_encryption
// works with: the KMS key it needs, and sse_encryption, which may contradict
// it (#3048 review round 5).
var storageEncryptionKeys = []string{"kms_key_id", "sse_encryption"}

// safeguardHome returns, for child, a key of a section that doesn't know it
// and that only knowers know, the section child is for when it is a
// safeguard key there: one of a safeguard section's safeguards, the keys
// cost_control and security read, or storage's encryption keys. Set there
// it is in effect; brought into or written in another section it isn't
// (#3048 review round 5, #3072). It returns "" for
// any other key, a budget or a policy the other section knows but never
// reads among them: set there, the writers refuse it (#1694, #2318), so it
// is warned of where it is (review round 6); and "" for a key more than one
// other section knows, such as enabled, which is no section's safeguard.
func safeguardHome(child string, knowers []string) string {
	if len(knowers) != 1 {
		return ""
	}
	home := knowers[0]
	for _, g := range safeguardSections {
		if g.name == home && slices.Contains(g.safeguards, child) {
			return home
		}
	}
	return ""
}

// moveUnder says where to move a key of knowers: under the one, or under
// the section it is for.
func moveUnder(knowers []string) string {
	if len(knowers) == 1 {
		return "move it under " + knowers[0]
	}
	return "move it under the section it is for"
}

// isSet reports whether the file sets key, a leaf or a mapping, by any
// means, written there, merged in or aliased, to a value its reader takes:
// not null, an empty string, or an empty mapping or list, which the readers
// take for unset (#3048 review round 6). #3077 review round 5: as the
// readers have it, a string of spaces is empty, since they trim it, and a
// mapping is set only through a leaf of it that is set.
func (l leaves) isSet(key string) bool {
	if l.maps[key] != nil {
		prefix := key + "."
		for k := range l.nodes {
			if strings.HasPrefix(k, prefix) && l.isSet(k) {
				return true
			}
		}
		return false
	}
	n, ok := l.nodes[key]
	if !ok || isNull(n) {
		return false
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return strings.TrimSpace(n.Value) != ""
	case yaml.MappingNode:
		entries, err := yamlkeys.Entries(n)
		return err == nil && len(entries) > 0
	case yaml.SequenceNode:
		return len(n.Content) > 0
	}
	return true
}

// storageClassRename refuses storage.storage_class, sc, at where
// (oldStorageClassKey): beside a default_storage_class, to remove it; else to
// rename it, with its value as default_storage_class takes it, when that is a
// class S3 has (#3077 review round 2). Round 5: only when the class it names
// isn't the one the writers use, default_storage_class's or else STANDARD;
// one that sets nothing, or names that class, is warned of, as v0.56.0 did
// ("").
func (l leaves) storageClassRename(sc, where string) string {
	if !l.isSet(sc) {
		return ""
	}
	const set = "storage.default_storage_class"
	n := l.nodes[sc]
	scalar := n != nil && n.Kind == yaml.ScalarNode
	used := awsconfig.StorageClassStandard
	if l.isSet(set) && l.nodes[set] != nil {
		used = awsconfig.NormalizeStorageClass(l.nodes[set].Value)
	}
	if scalar && awsconfig.NormalizeStorageClass(n.Value) == used {
		return ""
	}
	if l.isSet(set) && l.nodes[set] != nil {
		return fmt.Sprintf("%s (%s) is not a key CargoShip reads: %s (%s), %s, is the class the writers use, so remove storage_class",
			sc, where, set, l.whereKey(set), used)
	}
	msg := fmt.Sprintf("%s (%s) is not a key CargoShip reads, so the writers store in STANDARD", sc, where)
	if !scalar {
		return msg + ": rename it default_storage_class"
	}
	msg += ", not " + strings.TrimSpace(n.Value)
	if c := awsconfig.NormalizeStorageClass(n.Value); awsconfig.IsValidStorageClass(c) {
		return msg + ": rename it default_storage_class: " + string(c)
	}
	return msg + ": rename it default_storage_class, with a class S3 has"
}

// holder returns the mapping, of those section reaches, that holds key node
// k, or nil.
func (m sectionMappings) holder(section string, k *yaml.Node) *yaml.Node {
	if k == nil {
		return nil
	}
	for n := range m.reaches[section] {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i] == k {
				return n
			}
		}
	}
	return nil
}

// sharers returns the sections of knowers that reach the mapping holding
// key node k, one section reaches through a merge or an alias: the sections
// the key's block is merged or aliased into too (#3077 review round 2).
func (m sectionMappings) sharers(section string, k *yaml.Node, knowers []string) []string {
	src := m.holder(section, k)
	if src == nil {
		return nil
	}
	var out []string
	for _, other := range knowers {
		if m.reaches[other][src] {
			out = append(out, other)
		}
	}
	return out
}

// boolSafeguards are the safeguard keys that take a boolean.
var boolSafeguards = []string{"require_encryption", "require_live_pricing", "sse_encryption"}

// safeguardValue is key's value, child's, as its reader reads it: a
// boolean's by its spelling, the upload history's as the reader keeps it
// ("true" for the default file, "" for off, else a path), a string trimmed,
// and a mapping or a list decoded with only what it sets (setOnly). text
// says it in a refusal; "" for a mapping or a list.
func (l leaves) safeguardValue(key, child string) (v any, text string) {
	n := l.nodes[key]
	if n == nil {
		n = l.maps[key]
	}
	if n == nil {
		return nil, ""
	}
	if n.Kind != yaml.ScalarNode {
		var d any
		if err := n.Decode(&d); err != nil {
			return n, ""
		}
		return setOnly(d), ""
	}
	plain := n.Style == 0 || n.Tag == "!!bool"
	if slices.Contains(boolSafeguards, child) {
		if b, err := decodeBool(n); err == nil {
			return b, fmt.Sprint(b)
		}
		if b, ok := l.quotedBool(key, child); ok { // #3077 review round 6
			form, _ := stringForm(n)
			return b, fmt.Sprintf("%q, %s", n.Value, form)
		}
	}
	t := strings.TrimSpace(n.Value)
	if child == "upload_history_location" {
		if b, err := decodeBool(n); err == nil && plain {
			if b {
				return "true", "true"
			}
			return "", "false"
		}
		if t == "1" {
			return "true", t
		}
	}
	if t == "" {
		return t, `""`
	}
	return t, t
}

// quotedBool reports whether key, child's value, is a boolean safeguard
// written as a string, quoted or so tagged, that decodeBool refuses and
// spelledBool reads as b (#3077 review round 6): a stray is judged by that
// spelling, since it sets nothing but the quotes, which its section's
// reader would refuse.
func (l leaves) quotedBool(key, child string) (b, ok bool) {
	n := l.nodes[key]
	if n == nil || n.Kind != yaml.ScalarNode || !slices.Contains(boolSafeguards, child) {
		return false, false
	}
	if _, err := decodeBool(n); err == nil {
		return false, false
	}
	v, err := spelledBool(strings.TrimSpace(n.Value))
	return v, err == nil
}

// stringForm says how n, a scalar decodeBool refuses as a string, is written
// (form: "quoted", "tagged !!str", "a block of text"), and how to write it as
// a boolean instead (how: "unquoted", "untagged", "on one line"), for a
// message about a boolean safeguard written so (#3077 review round 6).
func stringForm(n *yaml.Node) (form, how string) {
	var forms, hows []string
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		forms, hows = append(forms, "quoted"), append(hows, "unquoted")
	}
	if n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		forms, hows = append(forms, "a block of text"), append(hows, "on one line")
	}
	if n.Style&yaml.TaggedStyle != 0 || len(forms) == 0 {
		forms, hows = append(forms, "tagged !!str"), append(hows, "untagged")
	}
	return strings.Join(forms, " and "), strings.Join(hows, " and ")
}

// setOnly is v, a decoded YAML value, with only what it sets, as the
// readers take it (#3077 review round 5): a string trimmed, a mapping's
// keys in lower case (#1614) and its entries that set nothing left out, and
// nil for a null, an empty string, or a mapping or a list that sets
// nothing.
func setOnly(v any) any {
	switch t := v.(type) {
	case string:
		if s := strings.TrimSpace(t); s != "" {
			return s
		}
		return nil
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			if p := setOnly(e); p != nil {
				out[strings.ToLower(k)] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		if len(t) == 0 {
			return nil
		}
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = setOnly(e)
		}
		return out
	}
	return v
}

// safeguardDefault is what child's reader takes when its section doesn't
// set it, as safeguardValue gives a value: the booleans false but
// sse_encryption, on unless set false; the strings "", no KMS key, the
// default budget store, the upload history off; and no pricing (nil).
func safeguardDefault(child string) any {
	switch child {
	case "sse_encryption":
		return true
	case "require_encryption", "require_live_pricing":
		return false
	case "pricing":
		return nil
	}
	return ""
}

// strayDiffers reports whether sc, a safeguard key of home's that another
// section sets, would set another value than the one home reads: its own
// when home sets it (homeSet), else the default (#3077 review round 5).
// Both are read as home's reader reads them; a stray that sets nothing
// differs from nothing.
func (l leaves) strayDiffers(sc, home, child string) (differs, homeSet bool) {
	hk := home + "." + child
	homeSet = l.isSet(hk)
	if !l.isSet(sc) {
		return false, homeSet
	}
	sv, _ := l.safeguardValue(sc, child)
	hv := safeguardDefault(child)
	if homeSet {
		hv, _ = l.safeguardValue(hk, child)
	}
	return !reflect.DeepEqual(sv, hv), homeSet
}

// strayConflict returns the refusal of sc, at where, a safeguard key of
// home's that another section sets, when its value differs from the one
// home reads, wherever that comes from, as their reader reads them, else
// "". fix ends the advice to remove sc (#3077 review round 2). With the same
// value it is warned of, and so it is when it is null or empty, unset as
// isSet has it (round 3): v0.56.0 ran such a file, and it sets nothing.
func (l leaves) strayConflict(sc, where, home, child, fix string) string {
	if !l.isSet(sc) {
		return ""
	}
	hk := home + "." + child
	sv, st := l.safeguardValue(sc, child)
	hv, ht := l.safeguardValue(hk, child)
	if reflect.DeepEqual(sv, hv) {
		return ""
	}
	if st == "" || ht == "" {
		return fmt.Sprintf("%s (%s) differs from %s (%s), the one read: set %s as you mean it, and remove %s%s",
			sc, where, hk, l.whereKey(hk), hk, sc, fix)
	}
	how := ""
	if _, quoted := l.quotedBool(sc, child); quoted {
		_, how = stringForm(l.nodes[sc]) // round 6
		how = " " + how
	}
	return fmt.Sprintf("%s (%s) is %s, but %s (%s), the one read, is %s: set %s%s as you mean it, and remove %s%s",
		sc, where, st, hk, l.whereKey(hk), ht, hk, how, sc, fix)
}
