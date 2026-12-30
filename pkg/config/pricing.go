package config

import (
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// pricingSection is cost_control.pricing: the user's contract pricing
// (#1391), which every cost manager applies on top of list prices.
const pricingSection = "cost_control.pricing"

// The contract-pricing keys CargoShip reads.
const (
	discountsKey      = pricingSection + ".discounts"
	priceOverridesKey = pricingSection + ".price_overrides"
	egressWaiverKey   = pricingSection + ".egress_waiver"
)

// The keys of one cost_control.pricing.discounts entry.
var discountKeys = []string{"name", "percent", "storage_classes", "components"}

// pricingReadKeys are the cost_control.pricing keys CargoShip reads.
var pricingReadKeys = []string{"discounts", "price_overrides", "egress_waiver"}

// egressWaiverKeys are the keys of cost_control.pricing.egress_waiver.
var egressWaiverKeys = []string{"program", "percent"}

// pricingUnreadKeys are the cost_control.pricing keys of the cargoship-cost
// tool's config (awsconfig.PricingConfig) that the CLI doesn't read, and that
// the configuration reference lists as not read. Unread, none changes a
// price, so each is warned of (FileSettings.CostControl), not refused (#3022).
var pricingUnreadKeys = []string{"use_aws_pricing_api", "currency", "pricing_cache_duration"}

// legacyPricingKeys are the cost_control.pricing keys of the old discount
// fields. CargoShip never read them from the config file (#1391): discounts
// and price_overrides replace them.
var legacyPricingKeys = []string{"global_discount", "service_discounts", "custom_pricing",
	"reserved_instance_discounts", "savings_plans_discounts", "enterprise_discount"}

// LegacyPricingKeys returns those of keys (dotted paths) that set one of the
// old discount fields, which nothing ever read.
func LegacyPricingKeys(keys []string) []string {
	var out []string
	for _, k := range keys {
		for _, l := range legacyPricingKeys {
			if k == pricingSection+"."+l || strings.HasPrefix(k, pricingSection+"."+l+".") {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// pricingRead is what readPricing found in a config file: the contract
// pricing and the leaf keys (as leafKeys names them) it read.
type pricingRead struct {
	cfg  awsconfig.PricingConfig
	read map[string]bool
}

// unknownPricingKey is the refusal of key, at, a key under
// cost_control.pricing that nothing reads (#3022). Dropped, it changed the
// prices the file sets without a word: a discount's storage_class, misspelled
// storage_classes, made the discount apply to every class, so the budget gate
// under-projected, and egress_waiver.percnt waived all egress. what names
// the mapping the key is in, and takes the keys it takes.
func unknownPricingKey(at string, key *yaml.Node, what string, takes []string) error {
	return fmt.Errorf("%s (line %d) is not a key CargoShip reads: %s takes %s. Ignored, it would leave the contract "+
		"pricing other than the file says, so fix the key or remove it", at, key.Line, what, strings.Join(takes, ", "))
}

// resolve follows an alias to the node it names.
func resolve(n *yaml.Node) *yaml.Node { return yamlkeys.Deref(n) }

// child returns the value of key in mapping m, at, or nil, through aliases
// and "<<" merge keys (#1644). It reads m with r, the settings walk's Reader:
// a search of its own read a merged mapping each time a merge named it, and
// hung on a chain of merges with no cycle (#1644, review round 3).
func child(r *yamlkeys.Reader, m *yaml.Node, key, at string) (*yaml.Node, error) {
	es, err := entries(r, m, at)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.Key.Value == key {
			return resolve(e.Value), nil
		}
	}
	return nil, nil
}

// entries returns mapping m's keys and values, at, through "<<" merge keys
// (#1644): a key merged in was read as a key named "<<", and dropped. r reads
// each mapping once, and counts each read against the file's budget.
func entries(r *yamlkeys.Reader, m *yaml.Node, at string) ([]yamlkeys.Entry, error) {
	es, err := r.Entries(m)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	return es, nil
}

// isNull reports whether n is absent or YAML null.
func isNull(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

// readPricing reads cost_control.pricing from the document's root mapping
// (#1391), with r, the settings walk's Reader (#1644). The keys it reads are
// strict: a value that isn't what its key takes is an error, as is a discount
// or override that would change prices other than intended (Validate). So is
// a key it doesn't read (#3022), in the section, a discount, an override or
// the egress waiver, but for the old discount keys and pricingUnreadKeys,
// which the #989 warning names.
func readPricing(r *yamlkeys.Reader, root *yaml.Node) (pricingRead, error) {
	pr := pricingRead{read: map[string]bool{}}
	cc, err := child(r, root, costControlSection, "the top level")
	if err != nil {
		return pr, err
	}
	pricing, err := child(r, cc, "pricing", costControlSection)
	if err != nil {
		return pr, err
	}
	if isNull(pricing) || pricing.Kind == yaml.MappingNode {
		pr.read[pricingSection] = true // an empty section sets nothing
	}
	if pricing == nil || pricing.Kind != yaml.MappingNode {
		return pr, nil
	}
	es, err := entries(r, pricing, pricingSection)
	if err != nil {
		return pr, err
	}
	for _, e := range es {
		if k := e.Key.Value; !slices.Contains(pricingReadKeys, k) && !slices.Contains(legacyPricingKeys, k) &&
			!slices.Contains(pricingUnreadKeys, k) {
			return pr, unknownPricingKey(pricingSection+"."+k, e.Key, pricingSection, pricingReadKeys)
		}
	}

	n, err := child(r, pricing, "discounts", pricingSection)
	if err != nil {
		return pr, err
	}
	if n != nil {
		pr.read[discountsKey] = true
		discounts, err := readDiscounts(r, n)
		if err != nil {
			return pr, err
		}
		pr.cfg.Discounts = discounts
	}
	if n, err = child(r, pricing, "price_overrides", pricingSection); err != nil {
		return pr, err
	}
	if n != nil {
		overrides, read, err := readOverrides(r, n)
		if err != nil {
			return pr, err
		}
		pr.cfg.PriceOverrides = overrides
		pr.read[priceOverridesKey] = true
		for _, k := range read {
			pr.read[k] = true
		}
	}
	if n, err = child(r, pricing, "egress_waiver", pricingSection); err != nil {
		return pr, err
	}
	if n != nil {
		waiver, read, err := readEgressWaiver(r, n)
		if err != nil {
			return pr, err
		}
		pr.cfg.EgressWaiver = waiver
		for _, k := range read {
			pr.read[k] = true
		}
	}
	if err := pr.cfg.Validate(); err != nil {
		return pr, err
	}
	return pr, nil
}

// readEgressWaiver reads cost_control.pricing.egress_waiver: {program,
// percent?}. program is required; percent defaults to 100. It returns the
// leaf keys it read. Any other key in it is refused (#3022): a misspelled
// percent waived all egress. cap_percent and monthly_aws_spend_usd, from an
// early design, are refused too: they aren't modelled, since GDEW is applied
// at the payer account, and unread, a cap waived more than it allows.
func readEgressWaiver(r *yamlkeys.Reader, n *yaml.Node) (*awsconfig.EgressWaiver, []string, error) {
	if isNull(n) {
		return nil, []string{egressWaiverKey}, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%s must be a mapping, as {program: %s, percent: 100}", egressWaiverKey, awsconfig.EgressWaiverGDEW)
	}
	w := &awsconfig.EgressWaiver{}
	read := []string{egressWaiverKey}
	es, err := entries(r, n, egressWaiverKey)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range es {
		key, val := e.Key.Value, resolve(e.Value)
		switch key {
		case "program":
			if val.Kind != yaml.ScalarNode || val.Tag == "!!null" {
				return nil, nil, fmt.Errorf("%s.program must be %s or %s", egressWaiverKey, awsconfig.EgressWaiverGDEW, awsconfig.EgressWaiverNone)
			}
			w.Program = strings.ToLower(strings.TrimSpace(val.Value))
		case "percent":
			var pct float64
			if val.Kind != yaml.ScalarNode || val.Tag == "!!null" || val.Decode(&pct) != nil {
				return nil, nil, fmt.Errorf("%s.percent must be a number from 0 to 100, not %q", egressWaiverKey, val.Value)
			}
			w.Percent = &pct
		default:
			return nil, nil, unknownPricingKey(egressWaiverKey+"."+key, e.Key, egressWaiverKey, egressWaiverKeys)
		}
		read = append(read, egressWaiverKey+"."+key)
	}
	if w.Program == "" {
		return nil, nil, fmt.Errorf("%s needs a program: %s, or %s for no waiver", egressWaiverKey, awsconfig.EgressWaiverGDEW, awsconfig.EgressWaiverNone)
	}
	return w, read, nil
}

// readDiscounts reads cost_control.pricing.discounts: a list of
// {name, percent, storage_classes?, components?}. Any other key in a discount
// is refused (#3022): a misspelled storage_classes or components made the
// discount apply to all. The settings walk doesn't enter a list, so r's
// budget is what bounds a list of aliases of one big discount and discounts
// that each name one big list (#1644): every list read is spent from it.
func readDiscounts(r *yamlkeys.Reader, n *yaml.Node) ([]awsconfig.Discount, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s must be a list of discounts, each {name, percent}", discountsKey)
	}
	if err := r.SpendList(n); err != nil {
		return nil, fmt.Errorf("%s: %w", discountsKey, err)
	}
	var out []awsconfig.Discount
	for i, item := range n.Content {
		at := fmt.Sprintf("%s[%d]", discountsKey, i)
		item = resolve(item)
		if item.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s must be a mapping with name and percent", at)
		}
		var d awsconfig.Discount
		hasPercent := false
		es, err := entries(r, item, at)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			key, val := e.Key.Value, resolve(e.Value)
			switch key {
			case "name":
				if val.Kind != yaml.ScalarNode || val.Decode(&d.Name) != nil {
					return nil, fmt.Errorf("%s.name must be a string", at)
				}
				d.Name = strings.TrimSpace(d.Name)
			case "percent":
				if val.Kind != yaml.ScalarNode || val.Tag == "!!null" || val.Decode(&d.Percent) != nil {
					return nil, fmt.Errorf("%s.percent must be a number, as 10 for 10%%, not %q", at, val.Value)
				}
				hasPercent = true
			case "storage_classes":
				names, err := scalarList(r, val, at+".storage_classes", "[GLACIER, DEEP_ARCHIVE]")
				if err != nil {
					return nil, err
				}
				for _, name := range names {
					class, err := pricingfallback.ParseStorageClass(name)
					if err != nil {
						return nil, fmt.Errorf("%s.storage_classes: %w", at, err)
					}
					d.StorageClasses = append(d.StorageClasses, class)
				}
			case "components":
				names, err := scalarList(r, val, at+".components", "[storage, requests]")
				if err != nil {
					return nil, err
				}
				for _, name := range names {
					d.Components = append(d.Components, strings.ToLower(strings.TrimSpace(name)))
				}
			default:
				return nil, unknownPricingKey(at+"."+key, e.Key, "a discount", discountKeys)
			}
		}
		if !hasPercent {
			return nil, fmt.Errorf("%s needs a percent (one of %s)", at, strings.Join(discountKeys, ", "))
		}
		out = append(out, d)
	}
	return out, nil
}

// scalarList reads a YAML list of scalars at key; example shows its form. Its
// items are spent from r's budget each time it is read: one list named by
// thousands of discounts was read in full for each (#1644, review round 4).
func scalarList(r *yamlkeys.Reader, n *yaml.Node, key, example string) ([]string, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s must be a list, as %s", key, example)
	}
	if err := r.SpendList(n); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	out := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		item = resolve(item)
		if item.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s must be a list of names, as %s", key, example)
		}
		out = append(out, item.Value)
	}
	return out, nil
}

// readOverrides reads cost_control.pricing.price_overrides: a mapping of
// storage class to its fixed rates. It returns the leaf keys it read, as
// leafKeys names them (the class as the file spells it). A rate key it
// doesn't know is refused (#3022): misspelled, the class was priced at list.
func readOverrides(r *yamlkeys.Reader, n *yaml.Node) (map[awsconfig.StorageClass]awsconfig.PriceOverride, []string, error) {
	if isNull(n) {
		return nil, nil, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%s must map a storage class to its rates, as GLACIER: {storage_per_gb_month: 0.003}", priceOverridesKey)
	}
	out := map[awsconfig.StorageClass]awsconfig.PriceOverride{}
	var read []string
	classes, err := entries(r, n, priceOverridesKey)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range classes {
		raw, rates := c.Key.Value, resolve(c.Value)
		at := priceOverridesKey + "." + raw
		class, err := pricingfallback.ParseStorageClass(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", at, err)
		}
		if _, dup := out[class]; dup {
			return nil, nil, fmt.Errorf("%s: %s is overridden twice", at, class)
		}
		// The class itself is a leaf when it overrides nothing (an empty or
		// null mapping) or is an alias: read, either way.
		read = append(read, at)
		var o awsconfig.PriceOverride
		if !isNull(rates) && rates.Kind != yaml.MappingNode {
			return nil, nil, fmt.Errorf("%s must be a mapping of rates (%s)", at, strings.Join(awsconfig.PriceOverrideKeys(), ", "))
		}
		rateEntries, err := entries(r, rates, at)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range rateEntries {
			key, val := e.Key.Value, resolve(e.Value)
			if !slices.Contains(awsconfig.PriceOverrideKeys(), key) {
				return nil, nil, unknownPricingKey(at+"."+key, e.Key, "a price override", awsconfig.PriceOverrideKeys())
			}
			var r float64
			if val.Kind != yaml.ScalarNode || val.Tag == "!!null" || val.Decode(&r) != nil {
				return nil, nil, fmt.Errorf("%s.%s must be a price in USD, not %q", at, key, val.Value)
			}
			o.SetRate(key, r)
			read = append(read, at+"."+key)
		}
		out[class] = o
	}
	return out, read, nil
}
