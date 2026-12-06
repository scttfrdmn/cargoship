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
}

// Entries returns the keys of the mapping n as yaml.v3 decodes it: the keys
// written in n, in order, then each key merged in through "<<" that n doesn't
// already have, an earlier merged mapping before a later one. It returns nil
// when n is not a mapping, and an error when a merge key's value isn't a
// mapping or a list of mappings, which yaml.v3 refuses too.
func Entries(n *yaml.Node) ([]Entry, error) {
	var out []Entry
	if err := entries(n, map[string]bool{}, &out, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func entries(n *yaml.Node, seen map[string]bool, out *[]Entry, depth int) error {
	n = Deref(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	if depth > MaxDepth {
		return fmt.Errorf("line %d: merge keys nested deeper than %d", n.Line, MaxDepth)
	}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := n.Content[i], n.Content[i+1]
		if IsMergeKey(kn) {
			merges = append(merges, vn)
			continue
		}
		if seen[kn.Value] {
			continue
		}
		seen[kn.Value] = true
		*out = append(*out, Entry{Key: kn, Value: vn})
	}
	for _, m := range merges {
		dm := Deref(m)
		var maps []*yaml.Node
		switch {
		case dm != nil && dm.Kind == yaml.MappingNode:
			maps = []*yaml.Node{dm}
		case dm != nil && dm.Kind == yaml.SequenceNode:
			maps = dm.Content
		default:
			return fmt.Errorf("line %d: a << merge key takes a mapping or a list of mappings", m.Line)
		}
		for _, c := range maps {
			if dc := Deref(c); dc == nil || dc.Kind != yaml.MappingNode {
				return fmt.Errorf("line %d: a << merge key takes a mapping or a list of mappings", c.Line)
			}
			if err := entries(c, seen, out, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
