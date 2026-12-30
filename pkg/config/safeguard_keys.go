package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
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
// from v0.7.3 to v0.13.2 (those, and the period and grant keys). A file
// written from them is warned about, as before, not refused (#3048).
var legacyCostControlKeys = []string{"enabled", "max_budget", "max_volume_gb", "volume_alert_threshold",
	"period_type", "period_start", "period_end", "grant_name", "enable_rollover"}

// safeguardSections are the sections whose keys are refused when they aren't
// theirs (#3048). aws, storage and magika aren't among them: a key there that
// nothing reads loses a preference, not a safeguard, and is warned about.
var safeguardSections = []safeguardSection{
	{
		name:   costControlSection,
		read:   costControlReadKeys,
		unread: append(slices.Clone(costControlUnreadKeys), legacyCostControlKeys...),
		risk: "a misspelled budget_store_location or require_live_pricing would leave the budget gate enforcing " +
			"from another store, or on CargoShip's table prices",
	},
	{
		name:   "security",
		read:   []string{"require_encryption"},
		unread: securityPolicyNames(),
		risk:   "a misspelled require_encryption would leave the writers running without a KMS key",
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

// unknownSafeguardKey takes key, a dotted leaf key the file sets that
// nothing reads, and returns the key directly under a safeguardSection that
// it is set through, when that isn't one of the section's read or unread
// keys ("security.x" for "security.x.y"), or "".
func unknownSafeguardKey(key string) string {
	section, rest, ok := strings.Cut(key, ".")
	if !ok {
		return ""
	}
	child, _, _ := strings.Cut(rest, ".")
	for _, s := range safeguardSections {
		if s.name == section && !slices.Contains(s.read, child) && !slices.Contains(s.unread, child) {
			return section + "." + child
		}
	}
	return ""
}

// unknownSafeguardKeyError refuses keys, the unknownSafeguardKey keys a file
// sets, sorted, naming each with its line, and what its section takes.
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

// node returns the value node of key, a leaf or a mapping, or nil.
func (l leaves) node(key string) *yaml.Node {
	if n, ok := l.nodes[key]; ok {
		return n
	}
	return l.maps[key]
}

// sharedWith returns the key of another of sections, as section.child, that
// has sc's child with the same node as sc, so through the same anchor, and
// that knows it (known), or "" (#3048 review round 3).
func (l leaves) sharedWith(sc string, sections []string, known map[string][]string) string {
	n := l.node(sc)
	if n == nil {
		return ""
	}
	section, child, _ := strings.Cut(sc, ".")
	for _, other := range sections {
		if other != section && l.node(other+"."+child) == n && slices.Contains(known[other], child) {
			return other + "." + child
		}
	}
	return ""
}
