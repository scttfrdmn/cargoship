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
// A mapping that sets a key CargoShip reads (isReadKey) twice, in two cases,
// is refused: viper keeps one of the two, and for a section the whole
// section, so no reading of it is one both readers agree on. The keys a "<<"
// merge brings in count as the mapping's own (#1769 review): an explicit
// region and a merged Region are read as different keys by viper, which
// keeps one, and the merge's override by the writers. Two such keys that
// nothing reads are left as the file spells them, and reported among the
// unread keys as before (#1769 review: they stopped every command).
//
// Each node is folded once, however many aliases name it, so the walk is
// linear in the file. A key that is an alias is left as it is: nothing reads
// one. The keys of a nameKeyed mapping keep their case. A mapping reached
// first there, and aliased where its keys are read, is refused when that
// would leave a key in another case (#1769 review). One reached first
// elsewhere and aliased under a nameKeyed mapping has its keys folded there
// too, which changes only how a message names them: a storage class is read
// whatever its case, and nothing reads storage.object_tagging.
func foldKeyCase(n *yaml.Node) error {
	f := &keyFolder{seen: map[*yaml.Node]*foldedNode{}}
	return f.fold(n, "")
}

// nameKeyed are the mappings whose keys are names the user picks rather than
// CargoShip's keys: a storage class (read case-insensitively, a class named
// twice refused as overridden twice), an object tag (a name S3 keeps the case
// of). A message names one as the file spells it.
var nameKeyed = map[string]bool{priceOverridesKey: true, "storage.object_tagging": true}

// keySpelling is a key as the file spells it, and the line it is on.
type keySpelling struct {
	as   string
	line int
}

// foldedNode is what a keyFolder has seen of a node.
type foldedNode struct {
	at    string // the path it was first reached at
	named bool   // first reached in a nameKeyed mapping's place
	// keys are a mapping's keys, merged-in ones included, as the file
	// spells them, by their lower-case form, which order lists as the file
	// sets them.
	keys  map[string][]keySpelling
	order []string
}

// changesCase reports whether folding a key of the mapping changes it.
func (fn *foldedNode) changesCase() bool {
	for _, lower := range fn.order {
		for _, s := range fn.keys[lower] {
			if s.as != lower {
				return true
			}
		}
	}
	return false
}

// keyFolder folds a document's keys (foldKeyCase).
type keyFolder struct {
	seen map[*yaml.Node]*foldedNode
	// merged counts the spellings merges have brought into mappings. Past
	// maxMergedSpellings no more are, so a file of merges that fan out
	// can't make the walk quadratic. maxMergedSpellings is the key budget of
	// the read that follows (yamlkeys), which refuses such a file.
	merged int
}

// maxMergedSpellings bounds keyFolder.merged.
const maxMergedSpellings = 10000

func (f *keyFolder) fold(n *yaml.Node, at string) error {
	n = resolve(n)
	if n == nil || (n.Kind != yaml.MappingNode && n.Kind != yaml.SequenceNode) {
		return nil
	}
	named := nameKeyed[at]
	if prev := f.seen[n]; prev != nil {
		if prev.named && !named && isReadPath(strings.Split(at, ".")) && prev.changesCase() {
			return fmt.Errorf("%s is the mapping %s is (an anchor and its alias), where its keys are names and keep their "+
				"case, so here they wouldn't be read whatever their case: give %s a mapping of its own", at, prev.at, at)
		}
		return nil
	}
	fn := &foldedNode{at: at, named: named}
	f.seen[n] = fn
	if n.Kind == yaml.SequenceNode {
		for _, item := range n.Content {
			if err := f.fold(item, at); err != nil {
				return err
			}
		}
		return nil
	}
	fn.keys = map[string][]keySpelling{}
	add := func(lower string, s keySpelling) {
		have, ok := fn.keys[lower]
		if !ok {
			fn.order = append(fn.order, lower)
		}
		for _, h := range have {
			if h.as == s.as {
				return // a spelling once, however many merges bring it
			}
		}
		fn.keys[lower] = append(have, s)
	}
	// A "<<" merge's mappings, and the value of a key that is an alias, are
	// read as this mapping's keys: folded at its path, first, so a merged
	// key's spelling is known.
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i]; k.Kind != yaml.ScalarNode || isMergeKey(k) {
			if err := f.fold(n.Content[i+1], at); err != nil {
				return err
			}
		}
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		switch k := n.Content[i]; {
		case isMergeKey(k):
			for _, src := range mergeSources(n.Content[i+1]) {
				if sf := f.seen[src]; sf != nil {
					for _, lower := range sf.order {
						for _, s := range sf.keys[lower] {
							if f.merged++; f.merged > maxMergedSpellings {
								break
							}
							add(lower, s)
						}
					}
				}
			}
		case k.Kind == yaml.ScalarNode:
			add(strings.ToLower(k.Value), keySpelling{k.Value, k.Line})
		}
	}
	// asWritten are the keys nothing reads that the mapping sets in two
	// cases: left as the file spells them.
	asWritten := map[string]bool{}
	if !named {
		for _, lower := range fn.order {
			a, b, two := twoSpellings(fn.keys[lower])
			if !two {
				continue
			}
			key := joinKey(at, lower)
			if isReadPath(strings.Split(key, ".")) { // a refusal either way: one set twice, or not read
				return fmt.Errorf("%s is set twice, as %s (line %d) and %s (line %d): keys are read whatever their case, "+
					"so keep one", key, a.as, a.line, b.as, b.line)
			}
			asWritten[lower] = true
		}
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if k.Kind != yaml.ScalarNode || isMergeKey(k) {
			continue // folded above
		}
		lower := strings.ToLower(k.Value)
		key := joinKey(at, k.Value)
		if !named && !asWritten[lower] {
			key = joinKey(at, lower)
			if lower != k.Value {
				// A copy: an anchored key's scalar may be a value elsewhere,
				// which keeps its case.
				c := *k
				c.Value = lower
				n.Content[i] = &c
			}
		}
		if err := f.fold(n.Content[i+1], key); err != nil {
			return err
		}
	}
	return nil
}

// isMergeKey reports whether k is a "<<" merge key.
func isMergeKey(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge")
}

// mergeSources are the mappings a "<<" merge key's value v brings in: v, or
// each item of v.
func mergeSources(v *yaml.Node) []*yaml.Node {
	v = resolve(v)
	if v == nil {
		return nil
	}
	if v.Kind == yaml.MappingNode {
		return []*yaml.Node{v}
	}
	var srcs []*yaml.Node
	if v.Kind == yaml.SequenceNode {
		for _, item := range v.Content {
			if m := resolve(item); m != nil && m.Kind == yaml.MappingNode {
				srcs = append(srcs, m)
			}
		}
	}
	return srcs
}

// twoSpellings returns the first two of ss that differ, and whether there
// are two.
func twoSpellings(ss []keySpelling) (a, b keySpelling, ok bool) {
	for _, s := range ss[1:] {
		if s.as != ss[0].as {
			return ss[0], s, true
		}
	}
	return keySpelling{}, keySpelling{}, false
}

// joinKey is key under the section at, at "" the top.
func joinKey(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}
