// Package yamlkeys reads the keys of YAML mappings as yaml.v3 decodes them:
// through aliases and "<<" merge keys. The fleet config's key checks (#1462)
// and the config file's settings (#1644) both need it, and a reader that
// takes an alias or a merge key for a value drops what it names.
package yamlkeys

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// MaxDepth bounds a walk, which follows aliases.
const MaxDepth = 64

// Deref follows n through any aliases to the node they name. It returns nil
// for a chain longer than MaxDepth.
func Deref(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode; i++ {
		if i > MaxDepth {
			return nil
		}
		n = n.Alias
	}
	return n
}

// IsMergeKey reports whether k is a "<<" merge key.
func IsMergeKey(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge")
}

// Lookup returns the key and value nodes of key in the mapping n, following
// aliases and "<<" merge keys as yaml.v3 decodes them: a key written in n wins
// over a merged one, and an earlier merged mapping over a later one. Both are
// nil when n is not a mapping or doesn't have key. The value isn't
// dereferenced.
func Lookup(n *yaml.Node, key string) (k, v *yaml.Node) {
	return lookup(n, key, 0)
}

func lookup(n *yaml.Node, key string, depth int) (k, v *yaml.Node) {
	n = Deref(n)
	if n == nil || n.Kind != yaml.MappingNode || depth > MaxDepth {
		return nil, nil
	}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := n.Content[i], n.Content[i+1]
		if IsMergeKey(kn) {
			merges = append(merges, vn)
			continue
		}
		if kn.Kind == yaml.ScalarNode && kn.Value == key {
			return kn, vn
		}
	}
	for _, m := range merges {
		m = Deref(m)
		if m != nil && m.Kind == yaml.SequenceNode {
			for _, c := range m.Content {
				if k, v = lookup(c, key, depth+1); k != nil {
					return k, v
				}
			}
			continue
		}
		if k, v = lookup(m, key, depth+1); k != nil {
			return k, v
		}
	}
	return nil, nil
}

// Entry is one key of a mapping and its value, which isn't dereferenced.
type Entry struct {
	Key, Value *yaml.Node
	// Merge is the "<<" value that brought the key in: the outermost one,
	// written in the mapping Entries was given. It is nil for a key written
	// there.
	Merge *yaml.Node
}

// Entries returns the keys of the mapping n as yaml.v3 decodes it: the keys
// written in n, in order, then each key merged in through "<<" that n doesn't
// already have, an earlier merged mapping before a later one. It returns nil
// when n is not a mapping, and an error when a merge key's value isn't a
// mapping or a list of mappings, or merges a mapping it's inside, which
// yaml.v3 refuses too. A mapping merged twice is read once: the second time
// adds no key.
func Entries(n *yaml.Node) ([]Entry, error) {
	w := entryWalk{seen: map[string]bool{}, inside: map[*yaml.Node]bool{}, merged: map[*yaml.Node]bool{}}
	if err := w.entries(n, nil, 0); err != nil {
		return nil, err
	}
	return w.out, nil
}

// entryWalk is one Entries call.
type entryWalk struct {
	seen   map[string]bool     // keys already taken, which win over a later merge's
	inside map[*yaml.Node]bool // mappings on the current merge path
	merged map[*yaml.Node]bool // mappings already read
	out    []Entry
}

func (w *entryWalk) entries(n, merge *yaml.Node, depth int) error {
	n = Deref(n)
	if n == nil || n.Kind != yaml.MappingNode || w.merged[n] {
		return nil
	}
	if depth > MaxDepth {
		return fmt.Errorf("line %d: merge keys nested deeper than %d", n.Line, MaxDepth)
	}
	w.inside[n] = true
	defer func() { w.inside[n], w.merged[n] = false, true }()
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := n.Content[i], n.Content[i+1]
		if IsMergeKey(kn) {
			merges = append(merges, vn)
			continue
		}
		if w.seen[kn.Value] {
			continue
		}
		w.seen[kn.Value] = true
		w.out = append(w.out, Entry{Key: kn, Value: vn, Merge: merge})
	}
	for _, m := range merges {
		dm := Deref(m)
		var maps []*yaml.Node
		switch {
		case dm != nil && dm.Kind == yaml.MappingNode:
			maps = []*yaml.Node{m}
		case dm != nil && dm.Kind == yaml.SequenceNode:
			maps = dm.Content
		default:
			return fmt.Errorf("line %d: a << merge key takes a mapping or a list of mappings", m.Line)
		}
		for _, c := range maps {
			dc := Deref(c)
			if dc == nil || dc.Kind != yaml.MappingNode {
				return fmt.Errorf("line %d: a << merge key takes a mapping or a list of mappings", c.Line)
			}
			if w.inside[dc] {
				return fmt.Errorf("line %d: a << merge key merges a mapping it's inside (a recursive alias)", c.Line)
			}
			outer := merge
			if outer == nil {
				outer = c
			}
			if err := w.entries(dc, outer, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
