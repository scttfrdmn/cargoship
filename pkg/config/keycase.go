package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// foldKeyCase lowercases every key of every mapping in the document under n,
// as viper does when it reads a config file (#1614 nits follow-up). viper is
// how config --validate, config --show and the magika section read the file;
// ReadFileSettings, which every other setting is read through, matched keys
// exact-case. So Storage.Default_Storage_Class: glacierr failed config
// --validate while the writers stored their data in STANDARD and only warned
// that the key had no effect.
//
// A mapping that sets one key twice, in two cases, is refused: viper keeps
// one of the two, and for a section the whole section, so no reading of it
// is one both readers agree on. Each node is folded once, however many
// aliases name it, so the walk is linear in the file. A key that is an alias
// is left as it is: nothing reads one. The keys of a nameKeyed mapping keep
// their case.
func foldKeyCase(n *yaml.Node) error {
	return foldKeys(n, "", map[*yaml.Node]bool{})
}

// nameKeyed are the mappings whose keys are names the user picks rather than
// CargoShip's keys: a storage class (read case-insensitively, a class named
// twice refused as overridden twice), an object tag (a name S3 keeps the case
// of). A message names one as the file spells it.
var nameKeyed = map[string]bool{priceOverridesKey: true, "storage.object_tagging": true}

func foldKeys(n *yaml.Node, at string, done map[*yaml.Node]bool) error {
	n = resolve(n)
	if n == nil || done[n] {
		return nil
	}
	done[n] = true
	if n.Kind == yaml.SequenceNode {
		for _, item := range n.Content {
			if err := foldKeys(item, at, done); err != nil {
				return err
			}
		}
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	type seenKey struct {
		as   string
		line int
	}
	seen := map[string]seenKey{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		key := at
		switch {
		case k.Kind != yaml.ScalarNode, k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge"):
			// A key that is an alias, or a "<<" merge key, whose mappings
			// are read as this one's keys: its value is folded at this
			// mapping's path.
		case nameKeyed[at]:
			key = at + "." + k.Value
		default:
			lower := strings.ToLower(k.Value)
			key = lower
			if at != "" {
				key = at + "." + lower
			}
			if prev, dup := seen[lower]; dup {
				return fmt.Errorf("%s is set twice, as %s (line %d) and %s (line %d): keys are read whatever their case, "+
					"so keep one", key, prev.as, prev.line, k.Value, k.Line)
			}
			seen[lower] = seenKey{k.Value, k.Line}
			if lower != k.Value {
				// A copy: an anchored key's scalar may be a value elsewhere,
				// which keeps its case.
				c := *k
				c.Value = lower
				n.Content[i] = &c
			}
		}
		if err := foldKeys(n.Content[i+1], key, done); err != nil {
			return err
		}
	}
	return nil
}
