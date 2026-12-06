// Package yamlkeys reads the keys of YAML mappings as yaml.v3 decodes them:
// through aliases and "<<" merge keys. The fleet config's key checks (#1462)
// and the config file's settings (#1644) both need it, and a reader that
// takes an alias or a merge key for a value drops what it names.
package yamlkeys

import (
	"errors"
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
//
// Each mapping is searched once. It was searched each time a merge named it,
// so 30 mappings, each merging the next twice, with no cycle, were 2^29
// searches for a key none of them has (#1644).
func Lookup(n *yaml.Node, key string) (k, v *yaml.Node) {
	return lookup(n, key, 0, map[*yaml.Node]bool{})
}

func lookup(n *yaml.Node, key string, depth int, searched map[*yaml.Node]bool) (k, v *yaml.Node) {
	n = Deref(n)
	if n == nil || n.Kind != yaml.MappingNode || depth > MaxDepth || searched[n] {
		return nil, nil
	}
	searched[n] = true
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
				if k, v = lookup(c, key, depth+1, searched); k != nil {
					return k, v
				}
			}
			continue
		}
		if k, v = lookup(m, key, depth+1, searched); k != nil {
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
	return readEntries(n, nil)
}

func readEntries(n *yaml.Node, r *Reader) ([]Entry, error) {
	w := entryWalk{seen: map[string]bool{}, inside: map[*yaml.Node]bool{}, merged: map[*yaml.Node]bool{}, r: r}
	if err := w.entries(n, nil, 0); err != nil {
		return nil, err
	}
	return w.out, nil
}

// ErrTooManyKeys is the error a Reader returns once it has read more than its
// budget.
var ErrTooManyKeys = errors.New("too many keys")

// Reader reads the keys of one document's mappings, as Entries does, for a
// walk that reads some of them many times: the config file's settings walk
// and its contract-pricing reader (#1644). It reads each mapping once and
// keeps its keys. And it counts the work of each call against a budget, as
// yaml.v3 refuses excessive aliasing: the keys a call returns from a mapping
// already read, or the keys and merge items it reads to find them, and the
// items of each list read (SpendList). Counting keys alone wasn't enough: k
// aliases of a mapping that merges n mappings with the same key are k keys,
// and read n*k mappings; k aliases of an n-item list read n*k items. A
// document with more keys than the budget and no alias is refused too.
type Reader struct {
	cache  map[*yaml.Node][]Entry
	budget int
	spent  int
}

// NewReader returns a Reader whose calls, together, read at most budget keys,
// merge items and list items.
func NewReader(budget int) *Reader {
	return &Reader{cache: map[*yaml.Node][]Entry{}, budget: budget}
}

// SpendList counts the items of the list n, which the caller is about to
// read, against the budget, each time it is read (#1644, review round 4). The
// error matches ErrTooManyKeys past the budget.
func (r *Reader) SpendList(n *yaml.Node) error {
	if n = Deref(n); n == nil {
		return nil
	}
	return r.spend(len(n.Content))
}

// Entries is Entries(n) for the Reader's document. The error matches
// ErrTooManyKeys once the Reader's calls have read more than its budget.
func (r *Reader) Entries(n *yaml.Node) ([]Entry, error) {
	n = Deref(n)
	if es, ok := r.cache[n]; ok {
		return es, r.spend(len(es))
	}
	es, err := readEntries(n, r)
	if err != nil {
		return nil, err
	}
	r.cache[n] = es
	return es, nil
}

// spend counts k keys, merge items or list items read against the budget. A
// nil Reader has none. The message names no alias: a file of more keys than
// the budget with none is refused too, and was told of aliases it hasn't.
func (r *Reader) spend(k int) error {
	if r == nil {
		return nil
	}
	if r.spent += k; r.spent > r.budget {
		return fmt.Errorf("%w: the file expands to more than %d keys, merged mappings and list items", ErrTooManyKeys, r.budget)
	}
	return nil
}

// entryWalk is one Entries call.
type entryWalk struct {
	seen   map[string]bool     // keys already taken, which win over a later merge's
	inside map[*yaml.Node]bool // mappings on the current merge path
	merged map[*yaml.Node]bool // mappings already read
	r      *Reader             // the budget, or nil for none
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
	if err := w.r.spend(len(n.Content) / 2); err != nil {
		return err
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
			if err := w.r.spend(len(maps)); err != nil {
				return err
			}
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
