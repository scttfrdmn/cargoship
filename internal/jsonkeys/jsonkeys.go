// Package jsonkeys tells which keys a JSON document lacks that every value
// of a Go type, encoded with encoding/json, records (#3170).
//
// A field whose json tag has neither omitempty nor omitzero is written on
// every encode, false, 0 and "" included, so a document this release wrote
// always holds its key; it holds null there only for a field that can hold
// null, a pointer, slice, map or interface. Decoded, an absent key, or a
// null one, and a zero value look the same: a reader that judges the
// decoded value takes a missing encrypt_manifest, or "encrypt_manifest":
// null, for false, and a missing frame_size for 0. Missing reads the
// document's keys themselves.
//
// The required set is the type's own, so it changes when a field without
// omitempty is added, or a field loses it: every record an earlier release
// wrote then lacks the key, and its reader refuses each one at once. So
// each record type's required set is pinned to a schema version its
// package names, in a golden file its guard test checks
// (jsonkeystest.RequiredSetPinned). A field added later is either optional,
// with its default stated where it is read, or comes with a step of that
// schema version and a decision, made then, about the records written at
// the old one.
package jsonkeys

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

var (
	unmarshalerType     = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// Field is one JSON key of a struct type: its name, whether every encode
// writes it, and its Go type, whose own keys its value holds.
type Field struct {
	Name     string
	Required bool
	Type     reflect.Type
}

// Missing returns the keys data, the JSON encoding of a value of v's type,
// lacks that every encode of that type writes, as paths ("settings.frame_size",
// "shard_states[2].shard_id"), sorted. v is a struct or a pointer to one; its
// value is not read. The keys of nested objects are checked by their own
// types: a struct, a pointer to one, and the elements of a slice, array or
// map of them. A type that decodes itself (json.Unmarshaler,
// encoding.TextUnmarshaler, as time.Time) is a leaf. A required key whose
// value is null is missing, as is a null item of a list or map, unless its
// type can hold null (Nullable); one that can names no object, and is
// checked no deeper. A document that is null is read as {}. It returns an
// error when data, or a nested value its type reads as an object, isn't
// one.
func Missing(data []byte, v any) ([]string, error) {
	if !json.Valid(data) {
		return nil, errors.New("the document isn't valid JSON")
	}
	if isNull(data) {
		data = []byte("{}") // encoding/json decodes null into a struct as nothing at all
	}
	t := reflect.TypeOf(v)
	var missing []string
	if err := missingIn(data, t, "", &missing); err != nil {
		return nil, err
	}
	sort.Strings(missing)
	return missing, nil
}

// Required returns the paths of the keys every encode of v's type writes,
// at every depth its fields' types reach, with "[]" for an element of a
// list and "{}" for one of a map ("shard_states[].shard_id"), sorted. A test
// uses it to see that the value it checks records each of them.
func Required(v any) []string {
	var out []string
	required(reflect.TypeOf(v), "", map[reflect.Type]bool{}, &out)
	sort.Strings(out)
	return out
}

func required(t reflect.Type, at string, seen map[reflect.Type]bool, out *[]string) {
	t = deref(t)
	switch {
	case Leaf(t):
		return
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		required(t.Elem(), at+"[]", seen, out)
		return
	case t.Kind() == reflect.Map:
		required(t.Elem(), at+"{}", seen, out)
		return
	case t.Kind() != reflect.Struct || seen[t]:
		return
	}
	seen[t] = true
	defer delete(seen, t)
	for _, f := range Fields(t) {
		p := join(at, f.Name)
		if f.Required {
			*out = append(*out, p)
		}
		required(f.Type, p, seen, out)
	}
}

// missingIn adds to missing the keys data, a valid JSON value, lacks for
// type t, at path at. It reads data in place: a value is a subslice of it,
// never a copy, so a large state's summary costs no more than its read
// (#1924 review round 2).
func missingIn(data []byte, t reflect.Type, at string, missing *[]string) error {
	t = deref(t)
	if Leaf(t) || isNull(data) {
		return nil
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if !nests(t.Elem()) {
			return nil
		}
		return elements(data, at, func(i int, item []byte) error {
			return missingInItem(item, t.Elem(), fmt.Sprintf("%s[%d]", at, i), missing)
		})
	case reflect.Map:
		if !nests(t.Elem()) {
			return nil
		}
		return missingInMap(data, t.Elem(), at, missing)
	case reflect.Struct:
		return missingInStruct(data, t, at, missing)
	}
	return nil
}

// missingInItem is missingIn for item, an element of a list or a value of a
// map of type t, at p: a null one is missing, unless t can hold null.
func missingInItem(item []byte, t reflect.Type, p string, missing *[]string) error {
	if isNull(item) && !Nullable(t) {
		*missing = append(*missing, p)
		return nil
	}
	return missingIn(item, t, p, missing)
}

// missingInMap is missingIn for data, a map whose values are of type elem.
func missingInMap(data []byte, elem reflect.Type, at string, missing *[]string) error {
	items := map[string][]byte{}
	if err := members(data, at, func(k string, v []byte) { items[k] = v }); err != nil {
		return err
	}
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := missingInItem(items[k], elem, fmt.Sprintf("%s[%q]", at, k), missing); err != nil {
			return err
		}
	}
	return nil
}

// missingInStruct is missingIn for data, an object of struct type t. A
// required key whose value is null is missing, unless its field can hold
// null (#3170 review, finding 1).
func missingInStruct(data []byte, t reflect.Type, at string, missing *[]string) error {
	obj := map[string][]byte{}
	if err := members(data, at, func(k string, v []byte) { obj[k] = v }); err != nil {
		return err
	}
	for _, f := range Fields(t) {
		p := join(at, f.Name)
		raw, ok := lookup(obj, f.Name)
		if !ok || isNull(raw) && !Nullable(f.Type) {
			if f.Required {
				*missing = append(*missing, p)
			}
			continue
		}
		if nests(f.Type) {
			if err := missingIn(raw, f.Type, p, missing); err != nil {
				return err
			}
		}
	}
	return nil
}

// lookup is obj's value for name as encoding/json matches a key to a field:
// exactly, or else under another case.
func lookup(obj map[string][]byte, name string) ([]byte, bool) {
	if raw, ok := obj[name]; ok {
		return raw, true
	}
	for k, raw := range obj {
		if strings.EqualFold(k, name) {
			return raw, true
		}
	}
	return nil, false
}

// isNull reports whether data, a valid JSON value, is null.
func isNull(data []byte) bool {
	return bytes.Equal(bytes.TrimSpace(data), []byte("null"))
}

// members calls fn with each member of data, a valid JSON value at path at,
// in order: its key, decoded, and its value, a subslice of data. A key a
// later member repeats is given again, so the last is kept, as
// encoding/json keeps it. It returns an error when data isn't an object.
func members(data []byte, at string, fn func(key string, value []byte)) error {
	i := skipSpace(data, 0)
	if i >= len(data) || data[i] != '{' {
		return fmt.Errorf("%s isn't a JSON object", shown(at))
	}
	i = skipSpace(data, i+1)
	for i < len(data) && data[i] != '}' {
		end := skipString(data, i)
		key, err := unquote(data[i:end])
		if err != nil {
			return fmt.Errorf("%s: %w", shown(at), err)
		}
		i = skipSpace(data, skipSpace(data, end)+1) // past the colon
		vend := skipValue(data, i)
		fn(key, data[i:vend])
		if i = skipSpace(data, vend); i < len(data) && data[i] == ',' {
			i = skipSpace(data, i+1)
		}
	}
	return nil
}

// elements calls fn with each element of data, a valid JSON value at path
// at, in order, a subslice of data. It returns an error when data isn't a
// list.
func elements(data []byte, at string, fn func(i int, value []byte) error) error {
	i := skipSpace(data, 0)
	if i >= len(data) || data[i] != '[' {
		return fmt.Errorf("%s isn't a JSON list", shown(at))
	}
	i = skipSpace(data, i+1)
	for n := 0; i < len(data) && data[i] != ']'; n++ {
		end := skipValue(data, i)
		if err := fn(n, data[i:end]); err != nil {
			return err
		}
		if i = skipSpace(data, end); i < len(data) && data[i] == ',' {
			i = skipSpace(data, i+1)
		}
	}
	return nil
}

// skipSpace is the index of the first byte of data at or after i that isn't
// JSON whitespace.
func skipSpace(data []byte, i int) int {
	for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r') {
		i++
	}
	return i
}

// skipString is the index just past the string of valid JSON that starts
// at data[i], a quote.
func skipString(data []byte, i int) int {
	for j := i + 1; j < len(data); j++ {
		switch data[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(data)
}

// skipValue is the index just past the value of valid JSON that starts at
// data[i].
func skipValue(data []byte, i int) int {
	if i >= len(data) {
		return i
	}
	switch data[i] {
	case '"':
		return skipString(data, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(data); {
			switch data[j] {
			case '"':
				j = skipString(data, j)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
			j++
		}
		return len(data)
	}
	j := i // a number, true, false or null
	for j < len(data) && strings.IndexByte(",}] \t\n\r", data[j]) < 0 {
		j++
	}
	return j
}

// unquote decodes quoted, a JSON string.
func unquote(quoted []byte) (string, error) {
	if !bytes.ContainsRune(quoted, '\\') {
		return string(quoted[1 : len(quoted)-1]), nil
	}
	var s string
	err := json.Unmarshal(quoted, &s)
	return s, err
}

// Fields returns the JSON keys of t, a struct type, as encoding/json
// encodes them: each exported field by its tag's name, or its own; none for
// a tag of "-"; and the fields of an embedded struct with no tag name in
// t's place, after t's own. A name two fields claim is kept for the
// shallower one, as encoding/json keeps it; of two at one depth, for the
// first, where encoding/json keeps neither, and no struct here has two.
func Fields(t reflect.Type) []Field {
	var out []Field
	names := map[string]bool{}
	for level := []reflect.Type{t}; len(level) > 0; {
		var next []reflect.Type
		for _, lt := range level {
			for i := range lt.NumField() {
				f, embedded, ok := field(lt.Field(i))
				switch {
				case embedded != nil:
					next = append(next, embedded)
				case ok && !names[f.Name]:
					names[f.Name] = true
					out = append(out, f)
				}
			}
		}
		level = next
	}
	return out
}

// field is sf's key, as encoding/json encodes it; or embedded, the struct
// type whose fields it takes in sf's place; or ok false, for a field with no
// key.
func field(sf reflect.StructField) (f Field, embedded reflect.Type, ok bool) {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return Field{}, nil, false
	}
	name, opts, _ := strings.Cut(tag, ",")
	if sf.Anonymous && name == "" {
		if et := deref(sf.Type); et.Kind() == reflect.Struct {
			return Field{}, et, false
		}
	}
	if !sf.IsExported() {
		return Field{}, nil, false
	}
	if name == "" {
		name = sf.Name
	}
	return Field{Name: name, Required: !hasOpt(opts, "omitempty") && !hasOpt(opts, "omitzero"), Type: sf.Type}, nil, true
}

// hasOpt reports whether opts, a json tag's options, holds opt.
func hasOpt(opts, opt string) bool {
	for o := range strings.SplitSeq(opts, ",") {
		if o == opt {
			return true
		}
	}
	return false
}

// Nullable reports whether a field of type t can hold JSON's null: a
// pointer, slice, map or interface, which encoding/json writes as null when
// it is nil and reads null into as nil. Any other type reads null as no
// value at all, so a document that records null for it records nothing.
func Nullable(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		return true
	}
	return false
}

// nests reports whether a value of t has keys of its own to check.
func nests(t reflect.Type) bool {
	t = deref(t)
	if Leaf(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Struct:
		return true
	case reflect.Slice, reflect.Array, reflect.Map:
		return nests(t.Elem())
	}
	return false
}

// Leaf reports whether t decodes itself (json.Unmarshaler,
// encoding.TextUnmarshaler), so its keys, if any, are its own business.
func Leaf(t reflect.Type) bool {
	pt := reflect.PointerTo(t)
	return t.Implements(unmarshalerType) || pt.Implements(unmarshalerType) ||
		t.Implements(textUnmarshalerType) || pt.Implements(textUnmarshalerType)
}

func deref(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// List is keys, paths Missing returns, as a refusal names them: "a",
// "a or b", "a, b or c".
func List(keys []string) string {
	switch len(keys) {
	case 0:
		return ""
	case 1:
		return keys[0]
	}
	return strings.Join(keys[:len(keys)-1], ", ") + " or " + keys[len(keys)-1]
}

func join(at, name string) string {
	if at == "" {
		return name
	}
	return at + "." + name
}

func shown(at string) string {
	if at == "" {
		return "the document"
	}
	return at
}
