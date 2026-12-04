package fleet

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// InertKey is a key that a ghostship config can set and no ghostship agent
// acts on. The config type has a field for each, so decoding reads it,
// validate-config used to accept it and sign-config to sign it, and ghostship
// run then ignored it. A config that sets one looks like it configures
// something, and doesn't. There are two kinds:
//   - on a watch path, include_patterns, min_age or recursive (#710):
//     ghostship run backed up every file under the watch path whatever they
//     said. Filtering that works is #1401;
//   - outside watch_paths, the settings only the legacy ghost-ship daemon
//     (pkg/launch) reads (#1462): s3_config's use_transfer_acceleration,
//     concurrency, multipart_threshold, multipart_chunk_size and
//     http_transport; optimization_config; max_concurrent_jobs and
//     worker_pool_size; reporting_enabled and report_interval.
type InertKey struct {
	// Path locates the key in the document, e.g. watch_paths[0].min_age or
	// s3_config.concurrency.
	Path string
	// Line is the key's line in the document (1-based).
	Line int
	// Key is the key's name, e.g. min_age.
	Key string
	// WatchPath is the path the watch path entry names, or "" when it names
	// none or the key isn't on a watch path.
	WatchPath string
}

// inertWatchPathKeys are the watch-path keys InertKeys reports, in the order
// it reports them within one watch path, each with what the agent does
// instead, as a format taking the watch path.
var inertWatchPathKeys = []struct{ key, instead string }{
	{"include_patterns", "ghostship run backs up every file under %s, whatever it lists (exclude_patterns works)"},
	{"min_age", "ghostship run backs up the files under %s whatever their age"},
	{"recursive", "ghostship run backs up the whole tree under %s, whatever it says"},
}

// inertTopLevelKeys are the keys outside watch_paths that InertKeys reports
// (#1462), each with what ghostship run does instead. The config type has a
// field for each because the legacy ghost-ship daemon (pkg/launch) reads it;
// ghostship run never does.
var inertTopLevelKeys = []struct {
	path    []string
	instead string
}{
	{[]string{"s3_config", "use_transfer_acceleration"}, "ghostship run uploads through the bucket's regular endpoint"},
	{[]string{"s3_config", "concurrency"}, "ghostship run sets its upload parallelism with --shard-count"},
	{[]string{"s3_config", "multipart_threshold"}, "ghostship run packs files into chunks and sets its own part size"},
	{[]string{"s3_config", "multipart_chunk_size"}, "ghostship run packs files into chunks and sets its own part size"},
	{[]string{"s3_config", "http_transport"}, "ghostship run uses its default HTTP transport"},
	{[]string{"optimization_config"}, "ghostship run doesn't use the legacy daemon's upload optimizer"},
	{[]string{"max_concurrent_jobs"}, "ghostship run backs up its watch paths one at a time"},
	{[]string{"worker_pool_size"}, "ghostship run backs up its watch paths one at a time"},
	{[]string{"reporting_enabled"}, "ghostship run writes a heartbeat to writers/<id>/status.json every cycle"},
	{[]string{"report_interval"}, "ghostship run writes a heartbeat to writers/<id>/status.json every cycle"},
}

// Message describes the key without its path, e.g. "not implemented (line 8),
// ignored: ghostship run backs up the files under watch path "/data" whatever
// their age; remove the key (#710)".
func (k InertKey) Message() string {
	for _, ik := range inertTopLevelKeys {
		if strings.Join(ik.path, ".") == k.Path {
			return fmt.Sprintf("not implemented (line %d), ignored: %s; only the legacy ghost-ship daemon reads it; "+
				"remove the key (#1462)", k.Line, ik.instead)
		}
	}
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

// InertKeys returns each key that the ghostship config document raw sets and
// no ghostship agent acts on (see InertKey), in document order. A key counts
// whatever its value: recursive: false is as inert as recursive: true, and
// include_patterns: [] as one that lists patterns. A key reached through an
// alias or a "<<" merge key counts too, at the line it is written on.
func InertKeys(raw []byte) ([]InertKey, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	root := doc.Content[0]
	found := inertWatchPathKeysIn(root)
	for _, ik := range inertTopLevelKeys {
		n := root
		var k *yaml.Node
		for _, seg := range ik.path {
			if k, n = lookupKey(n, seg, 0); k == nil {
				break
			}
		}
		if k == nil {
			continue
		}
		found = append(found, InertKey{Path: strings.Join(ik.path, "."), Line: k.Line, Key: ik.path[len(ik.path)-1]})
	}
	sort.SliceStable(found, func(a, b int) bool { return found[a].Line < found[b].Line })
	return found, nil
}

// inertWatchPathKeysIn returns the include_patterns, min_age and recursive
// keys set on the watch paths of the document root, in line order within each
// watch path.
func inertWatchPathKeysIn(root *yaml.Node) []InertKey {
	_, paths := lookupKey(root, "watch_paths", 0)
	paths = derefAlias(paths)
	if paths == nil || paths.Kind != yaml.SequenceNode {
		return nil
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
	return found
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
