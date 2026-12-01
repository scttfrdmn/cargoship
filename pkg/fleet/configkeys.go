package fleet

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// UnknownKey is a key in a YAML config that decoding ignores, because no field
// of the type it decodes into reads it (#1306). yaml.v3 drops such a key
// without a word, so a misspelled exclude_patterns was an exclusion that
// didn't exist, and the files it named were backed up.
type UnknownKey struct {
	// Path locates the key in the document, e.g. watch_paths[0].exclude_pattern.
	Path string
	// Line is the key's line in the document (1-based).
	Line int
	// Suggestion is a known key at the same place that the key is probably a
	// misspelling of, or "".
	Suggestion string

	// extraDoc marks a second YAML document, which decoding ignores whole.
	extraDoc bool
}

// Message describes the key without its path, e.g. "unknown key (line 7),
// ignored; did you mean exclude_patterns?".
func (k UnknownKey) Message() string {
	if k.extraDoc {
		return fmt.Sprintf("a second YAML document (line %d), ignored: a config is one document", k.Line)
	}
	msg := fmt.Sprintf("unknown key (line %d), ignored", k.Line)
	if k.Suggestion != "" {
		msg += "; did you mean " + k.Suggestion + "?"
	}
	return msg
}

// String is the key's path and Message.
func (k UnknownKey) String() string { return k.Path + ": " + k.Message() }

// UnknownKeysSummary lists the keys' paths, comma-separated, for an error line.
func UnknownKeysSummary(keys []UnknownKey) string {
	paths := make([]string, len(keys))
	for i, k := range keys {
		paths[i] = k.Path
	}
	return strings.Join(paths, ", ")
}

// UnknownKeys returns the keys in the YAML document raw that decoding it into a
// value of out's type ignores, in document order, and a second document if
// there is one. out is used only for its type; pass a pointer to the struct the
// document decodes into.
//
// yaml.v3's strict decoder (KnownFields) decides which keys are unknown, so
// this agrees with it exactly; walking the document against out's type adds
// where each key is and what it was probably meant to be.
func UnknownKeys(raw []byte, out any) ([]UnknownKey, error) {
	t := reflect.TypeOf(out)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return nil, errors.New("unknown keys: no target type")
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	var found []UnknownKey
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case err == nil:
		found = append(found, UnknownKey{Path: "(document 2)", Line: next.Line, extraDoc: true})
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	// Strict-decode first: it is the authority, and it refuses an alias bomb
	// before the walk below would follow one.
	strict, err := strictUnknownFields(raw, t)
	if err != nil {
		return nil, err
	}
	if len(strict) == 0 {
		return found, nil
	}
	w := keyWalker{}
	w.walk(&doc, t, "", 0)
	if len(w.found) == 0 {
		// The walk and the decoder disagree; report what the decoder said.
		w.found = strict
	}
	sort.SliceStable(w.found, func(i, j int) bool { return w.found[i].Line < w.found[j].Line })
	return append(w.found, found...), nil
}

// strictUnknownFields decodes raw into a new value of type t with KnownFields
// set and returns the keys it reports as not found. Any other decode error is
// returned as an error.
func strictUnknownFields(raw []byte, t reflect.Type) ([]UnknownKey, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	err := dec.Decode(reflect.New(t).Interface())
	if err == nil || errors.Is(err, io.EOF) {
		return nil, nil
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	var keys []UnknownKey
	for _, e := range te.Errors {
		if !strings.Contains(e, " not found in type ") {
			continue // a type mismatch, not an unknown key
		}
		var line int
		var name string
		if _, err := fmt.Sscanf(e, "line %d: field %s", &line, &name); err != nil {
			name = e
		}
		keys = append(keys, UnknownKey{Path: name, Line: line})
	}
	return keys, nil
}

// maxKeyWalkDepth bounds the walk, which follows aliases.
const maxKeyWalkDepth = 64

type keyWalker struct {
	found []UnknownKey
}

var yamlUnmarshalerType = reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()

// walk records every key under n that a value of type t doesn't read, the way
// yaml.v3 matches keys to fields.
func (w *keyWalker) walk(n *yaml.Node, t reflect.Type, path string, depth int) {
	if n == nil || depth > maxKeyWalkDepth {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			w.walk(c, t, path, depth+1)
		}
		return
	case yaml.AliasNode:
		w.walk(n.Alias, t, path, depth+1)
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Implements(yamlUnmarshalerType) || reflect.PointerTo(t).Implements(yamlUnmarshalerType) {
		return // decodes itself; its keys are its own business
	}
	switch t.Kind() {
	case reflect.Struct:
		if n.Kind != yaml.MappingNode {
			return
		}
		fields := structKeys(t)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if isMergeKey(k) {
				w.walkMerge(v, t, path, depth+1)
				continue
			}
			if ft, ok := fields.byKey[k.Value]; ok {
				w.walk(v, ft, joinKeyPath(path, k.Value), depth+1)
				continue
			}
			if fields.inlineMap != nil {
				w.walk(v, fields.inlineMap, joinKeyPath(path, k.Value), depth+1)
				continue
			}
			w.found = append(w.found, UnknownKey{
				Path: joinKeyPath(path, k.Value), Line: k.Line, Suggestion: closestKey(k.Value, fields.names),
			})
		}
	case reflect.Map:
		if n.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if isMergeKey(k) {
				w.walkMerge(v, t, path, depth+1)
				continue
			}
			w.walk(v, t.Elem(), joinKeyPath(path, k.Value), depth+1)
		}
	case reflect.Slice, reflect.Array:
		if n.Kind != yaml.SequenceNode {
			return
		}
		for i, c := range n.Content {
			w.walk(c, t.Elem(), fmt.Sprintf("%s[%d]", path, i), depth+1)
		}
	}
}

// walkMerge walks the value of a "<<" merge key: a mapping, or a sequence of
// them, merged into the mapping at path.
func (w *keyWalker) walkMerge(v *yaml.Node, t reflect.Type, path string, depth int) {
	if v.Kind == yaml.SequenceNode {
		for _, c := range v.Content {
			w.walk(c, t, path, depth+1)
		}
		return
	}
	w.walk(v, t, path, depth)
}

func isMergeKey(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge")
}

func joinKeyPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// structFields is the set of keys yaml.v3 decodes into a struct type.
type structFields struct {
	byKey     map[string]reflect.Type
	names     []string     // sorted
	inlineMap reflect.Type // the element type of an ",inline" map, which takes every other key
}

// structKeys mirrors yaml.v3's getStructInfo: the key is the yaml tag's name,
// else the lowercased field name; "-" and unexported fields are skipped; an
// ",inline" struct contributes its own keys.
func structKeys(t reflect.Type) structFields {
	f := structFields{byKey: map[string]reflect.Type{}}
	var add func(t reflect.Type)
	add = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" && !field.Anonymous {
				continue
			}
			tag := field.Tag.Get("yaml")
			if tag == "" && !strings.Contains(string(field.Tag), ":") {
				tag = string(field.Tag)
			}
			if tag == "-" {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			if inline := strings.Contains(","+opts+",", ",inline,"); inline {
				ft := field.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				switch ft.Kind() {
				case reflect.Map:
					f.inlineMap = ft.Elem()
				case reflect.Struct:
					add(ft)
				}
				continue
			}
			if name == "" {
				name = strings.ToLower(field.Name)
			}
			f.byKey[name] = field.Type
		}
	}
	add(t)
	for k := range f.byKey {
		f.names = append(f.names, k)
	}
	sort.Strings(f.names)
	return f
}

// closestKey returns the name in names nearest to key by edit distance, if it
// is close enough to be a misspelling (at most 2 edits, and fewer than half of
// key's length), else "".
func closestKey(key string, names []string) string {
	best, bestDist := "", 3
	for _, n := range names {
		if d := editDistance(strings.ToLower(key), n); d < bestDist && 2*d < len(key) {
			best, bestDist = n, d
		}
	}
	return best
}

// editDistance is the optimal-string-alignment distance between a and b:
// insertions, deletions, substitutions and adjacent transpositions each cost
// one, so "paht" is one edit from "path".
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}
