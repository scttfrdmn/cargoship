package fleet

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// InertKey is a watch-path key that a config can set and no agent acts on
// (#710): include_patterns, min_age or recursive. The config type has a field
// for each, so decoding reads it, validate-config used to accept it and
// sign-config to sign it, and ghostship run then backed up every file under
// the watch path whatever it said. A config that sets one looks like it
// filters, and doesn't. Filtering that works is #1401.
type InertKey struct {
	// Path locates the key in the document, e.g. watch_paths[0].min_age.
	Path string
	// Line is the key's line in the document (1-based).
	Line int
	// Key is the key's name, e.g. min_age.
	Key string
	// WatchPath is the path the watch path entry names, or "" when it names
	// none.
	WatchPath string
}

// inertWatchPathKeys are the keys InertWatchPathKeys reports, in the order it
// reports them within one watch path, each with what the agent does instead,
// as a format taking the watch path.
var inertWatchPathKeys = []struct{ key, instead string }{
	{"include_patterns", "ghostship run backs up every file under %s, whatever it lists (exclude_patterns works)"},
	{"min_age", "ghostship run backs up the files under %s whatever their age"},
	{"recursive", "ghostship run backs up the whole tree under %s, whatever it says"},
}

// InertWatchPathKeyNames names the keys InertWatchPathKeys reports, for a
// message: "include_patterns, min_age or recursive".
const InertWatchPathKeyNames = "include_patterns, min_age or recursive"

// Message describes the key without its path, e.g. "not implemented (line 8),
// ignored: ghostship run backs up the files under watch path "/data" whatever
// their age; remove the key (#710)".
func (k InertKey) Message() string {
	where := "the watch path"
	if k.WatchPath != "" {
		where = fmt.Sprintf("watch path %q", k.WatchPath)
	}
	instead := "ghostship run ignores it"
	for _, ik := range inertWatchPathKeys {
		if ik.key == k.Key {
			instead = fmt.Sprintf(ik.instead, where)
		}
	}
	return fmt.Sprintf("not implemented (line %d), ignored: %s; remove the key (#710)", k.Line, instead)
}

// String is the key's path and Message.
func (k InertKey) String() string { return k.Path + ": " + k.Message() }

// InertKeysSummary lists the keys' paths, comma-separated, for an error line.
func InertKeysSummary(keys []InertKey) string {
	paths := make([]string, len(keys))
	for i, k := range keys {
		paths[i] = k.Path
	}
	return strings.Join(paths, ", ")
}

// InertWatchPathKeys returns each include_patterns, min_age and recursive key
// that the ghostship config document raw sets on a watch path, in document
// order. A key counts whatever its value: recursive: false is as inert as
// recursive: true, and include_patterns: [] as one that lists patterns. A key
// that reaches a watch path through an alias or a "<<" merge key counts too,
// at the line it is written on.
func InertWatchPathKeys(raw []byte) ([]InertKey, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	_, paths := lookupKey(doc.Content[0], "watch_paths", 0)
	paths = derefAlias(paths)
	if paths == nil || paths.Kind != yaml.SequenceNode {
		return nil, nil
	}
	var found []InertKey
	for i, entry := range paths.Content {
		var watchPath string
		if _, v := lookupKey(entry, "path", 0); v != nil {
			if v = derefAlias(v); v != nil && v.Kind == yaml.ScalarNode {
				watchPath = v.Value
			}
		}
		var keys []InertKey
		for _, ik := range inertWatchPathKeys {
			k, _ := lookupKey(entry, ik.key, 0)
			if k == nil {
				continue
			}
			keys = append(keys, InertKey{
				Path: fmt.Sprintf("watch_paths[%d].%s", i, ik.key), Line: k.Line, Key: ik.key, WatchPath: watchPath,
			})
		}
		sort.SliceStable(keys, func(a, b int) bool { return keys[a].Line < keys[b].Line })
		found = append(found, keys...)
	}
	return found, nil
}

// lookupKey returns the key and value nodes of key in the mapping n, following
// aliases and "<<" merge keys as yaml.v3 decodes them: a key written in n wins
// over a merged one, and an earlier merged mapping over a later one. Both are
// nil when n is not a mapping or doesn't have key.
func lookupKey(n *yaml.Node, key string, depth int) (k, v *yaml.Node) {
	n = derefAlias(n)
	if n == nil || n.Kind != yaml.MappingNode || depth > maxKeyWalkDepth {
		return nil, nil
	}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := n.Content[i], n.Content[i+1]
		if isMergeKey(kn) {
			merges = append(merges, vn)
			continue
		}
		if kn.Kind == yaml.ScalarNode && kn.Value == key {
			return kn, vn
		}
	}
	for _, m := range merges {
		m = derefAlias(m)
		if m != nil && m.Kind == yaml.SequenceNode {
			for _, c := range m.Content {
				if k, v = lookupKey(c, key, depth+1); k != nil {
					return k, v
				}
			}
			continue
		}
		if k, v = lookupKey(m, key, depth+1); k != nil {
			return k, v
		}
	}
	return nil, nil
}

// derefAlias follows n through any aliases to the node they name.
func derefAlias(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode; i++ {
		if i > maxKeyWalkDepth {
			return nil
		}
		n = n.Alias
	}
	return n
}
