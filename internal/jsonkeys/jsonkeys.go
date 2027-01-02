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
	"sync"
)

var (
	errNotObject = errors.New("isn't a JSON object")
	errNotList   = errors.New("isn't a JSON list")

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
	return MissingDecoded(data, v)
}

// MissingDecoded is Missing of data that json.Unmarshal has just read
// without an error, so valid JSON: it reads data once, as Missing does, and
// skips Missing's check that data is valid, another read of it, which a
// manifest of a million entries makes long. Of data that isn't valid, its
// answer is undefined.
func MissingDecoded(data []byte, v any) ([]string, error) {
	if isNull(data) {
		data = []byte("{}") // encoding/json decodes null into a struct as nothing at all
	}
	var w walker
	if _, err := w.value(data, skipSpace(data, 0), descOf(reflect.TypeOf(v))); err != nil {
		return nil, err
	}
	sort.Strings(w.missing)
	return w.missing, nil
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

// walker is one Missing's read of a document. It reads each byte of the
// document once, in place: a value is a subslice of it, never a copy, so a
// large state's summary costs no more than its read (#1924 review round 2).
// And a manifest's million entries cost no allocation each: what it reads
// of a type is worked out once (descOf, infoOf), each depth reuses one
// buffer of what its object records, a key is matched to its field without
// a copy, and a path is written out only for a key that is missing.
type walker struct {
	path    []segment // where the value being read is
	seen    [][]uint8 // per depth, what an object records of each field
	missing []string
}

// What an object records of a field.
const (
	unseen uint8 = iota
	present
	null
)

// segment is one step of a path: a field's or a map key's name, or a list
// element's index.
type segment struct {
	name  string
	index int  // a list element's, when name is "" and key is false
	key   bool // name is a map key
}

// at is the path to the value being read, then name, if it isn't "", as
// Missing writes a path.
func (w *walker) at(name string) string {
	var b strings.Builder
	for _, s := range w.path {
		switch {
		case s.key:
			fmt.Fprintf(&b, "[%q]", s.name)
		case s.name == "":
			fmt.Fprintf(&b, "[%d]", s.index)
		default:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s.name)
		}
	}
	if name != "" {
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(name)
	}
	return b.String()
}

func (w *walker) push(s segment) { w.path = append(w.path, s) }
func (w *walker) pop()           { w.path = w.path[:len(w.path)-1] }

// notA is the error of a value at w.path that isn't the object or list err
// says.
func (w *walker) notA(err error) error { return &pathError{at: shown(w.at("")), err: err} }

// pathError is err, of the value at path at.
type pathError struct {
	at  string
	err error
}

func (e *pathError) Error() string { return e.at + " " + e.err.Error() } // "settings isn't a JSON object"
func (e *pathError) Unwrap() error { return e.err }

// value adds to w.missing the keys the value at data[i], of a type d
// describes, lacks, at w.path, and returns the index just past it. A null
// names no object, and is read no deeper; its field's or item's reader
// judges whether it may be null.
func (w *walker) value(data []byte, i int, d *desc) (int, error) {
	if d.kind == skip || data[i] == 'n' {
		return skipValue(data, i), nil
	}
	switch d.kind {
	case list:
		return w.list(data, i, d.elem)
	case mapOf:
		return w.mapOf(data, i, d.elem)
	}
	return w.object(data, i, d.info)
}

// item reads the item at data[i] of a list or a map, of a type elem
// describes: a null one is missing, unless that type can hold null (#3170
// review, finding 1).
func (w *walker) item(data []byte, i int, elem *desc) (int, error) {
	if data[i] == 'n' && !elem.nullable {
		w.missing = append(w.missing, w.at(""))
		return i + len("null"), nil
	}
	return w.value(data, i, elem)
}

// list is value for a list whose items are of a type elem describes.
func (w *walker) list(data []byte, i int, elem *desc) (int, error) {
	if data[i] != '[' {
		return 0, w.notA(errNotList)
	}
	i = skipSpace(data, i+1)
	for n := 0; i < len(data) && data[i] != ']'; n++ {
		w.push(segment{index: n})
		end, err := w.item(data, i, elem)
		w.pop()
		if err != nil {
			return 0, err
		}
		i = next(data, end)
	}
	return i + 1, nil
}

// mapOf is value for a map whose values are of a type elem describes. A key
// the map repeats, which no encode writes, is read at each.
func (w *walker) mapOf(data []byte, i int, elem *desc) (int, error) {
	if data[i] != '{' {
		return 0, w.notA(errNotObject)
	}
	i = skipSpace(data, i+1)
	for i < len(data) && data[i] != '}' {
		end := skipString(data, i)
		key, err := keyOf(data[i+1:end-1], bytes.IndexByte(data[i+1:end-1], '\\') >= 0)
		if err != nil {
			return 0, w.notA(err)
		}
		w.push(segment{name: key, key: true})
		end, err = w.item(data, skipSpace(data, skipSpace(data, end)+1), elem)
		w.pop()
		if err != nil {
			return 0, err
		}
		i = next(data, end)
	}
	return i + 1, nil
}

// object is value for an object of a struct type whose keys info holds. A
// required key whose value is null is missing, unless its field can hold
// null (#3170 review, finding 1). A key the object repeats, which no encode
// writes, is read at each, and counts as the last records it.
func (w *walker) object(data []byte, i int, info *typeInfo) (int, error) {
	if data[i] != '{' {
		return 0, w.notA(errNotObject)
	}
	depth := len(w.path)
	for len(w.seen) <= depth {
		w.seen = append(w.seen, nil)
	}
	seen := append(w.seen[depth][:0], make([]uint8, len(info.fields))...)
	w.seen[depth] = seen
	descs := info.descs()
	at := 0 // the field an encode writes next
	i = skipSpace(data, i+1)
	for i < len(data) && data[i] != '}' {
		end := skipString(data, i)
		key := data[i+1 : end-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			k, err := keyOf(key, true)
			if err != nil {
				return 0, w.notA(err)
			}
			key = []byte(k)
		}
		f := info.lookup(key, at)
		i = skipSpace(data, skipSpace(data, end)+1) // past the colon
		switch {
		case f < 0:
			i = skipValue(data, i)
		case data[i] == 'n':
			seen[f], at = null, f+1
			i += len("null")
		default:
			seen[f], at = present, f+1
			w.push(segment{name: info.fields[f].Name})
			end, err := w.value(data, i, descs[f])
			w.pop()
			if err != nil {
				return 0, err
			}
			i = end
		}
		i = next(data, i)
	}
	for f, field := range info.fields {
		if field.Required && (seen[f] == unseen || seen[f] == null && !descs[f].nullable) {
			w.missing = append(w.missing, w.at(field.Name))
		}
	}
	return i + 1, nil
}

// next is the index of the next member or item after the one that ends at
// data[i], or of what closes its object or list.
func next(data []byte, i int) int {
	if i = skipSpace(data, i); i < len(data) && data[i] == ',' {
		i = skipSpace(data, i+1)
	}
	return i
}

// desc is what value reads of a type: whether it can hold null, and which
// of a list, a map or an object its value is, or one it skips, whose keys,
// if any, are no field's (a leaf, a string, a number, a list of them).
type desc struct {
	kind     descKind
	nullable bool
	elem     *desc     // of a list's items, or a map's values
	info     *typeInfo // of an object
}

type descKind uint8

const (
	skip descKind = iota
	list
	mapOf
	object
)

var descs sync.Map // reflect.Type to *desc

// descOf is t's desc, worked out once.
func descOf(t reflect.Type) *desc {
	if d, ok := descs.Load(t); ok {
		return d.(*desc)
	}
	d := &desc{nullable: Nullable(t)}
	switch u := deref(t); {
	case !nests(u):
	case u.Kind() == reflect.Slice || u.Kind() == reflect.Array:
		d.kind, d.elem = list, descOf(u.Elem())
	case u.Kind() == reflect.Map:
		d.kind, d.elem = mapOf, descOf(u.Elem())
	default:
		d.kind, d.info = object, infoOf(u)
	}
	actual, _ := descs.LoadOrStore(t, d)
	return actual.(*desc)
}

// typeInfo is what Missing reads of a struct type: its keys (Fields), each
// key's field, and, worked out on its first read, the desc of each field's
// type. A type that holds itself, through a pointer or a list, is read as
// deep as its document goes.
type typeInfo struct {
	fields []Field
	index  map[string]int
	once   sync.Once
	fdescs []*desc
}

var infos sync.Map // reflect.Type to *typeInfo

// infoOf is t's typeInfo, worked out once.
func infoOf(t reflect.Type) *typeInfo {
	if info, ok := infos.Load(t); ok {
		return info.(*typeInfo)
	}
	info := &typeInfo{fields: Fields(t), index: map[string]int{}}
	for i, f := range info.fields {
		info.index[f.Name] = i
	}
	actual, _ := infos.LoadOrStore(t, info)
	return actual.(*typeInfo)
}

// descs is the desc of each field's type.
func (info *typeInfo) descs() []*desc {
	info.once.Do(func() {
		for _, f := range info.fields {
			info.fdescs = append(info.fdescs, descOf(f.Type))
		}
	})
	return info.fdescs
}

// lookup is the index of the field key fills, as encoding/json matches a
// key to a field: by its name exactly, or else under another case; -1 for
// none. hint is the field an encode writes next, which an encode's key is.
func (info *typeInfo) lookup(key []byte, hint int) int {
	if hint < len(info.fields) && string(key) == info.fields[hint].Name {
		return hint
	}
	if i, ok := info.index[string(key)]; ok {
		return i
	}
	for i, f := range info.fields {
		if bytes.EqualFold(key, []byte(f.Name)) {
			return i
		}
	}
	return -1
}

// isNull reports whether data, a valid JSON value, is null.
func isNull(data []byte) bool {
	return bytes.Equal(bytes.TrimSpace(data), []byte("null"))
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
// at data[i], a quote: the first quote after it that an even number of
// backslashes, none included, comes before.
func skipString(data []byte, i int) int {
	for j := i + 1; ; {
		k := bytes.IndexByte(data[j:], '"')
		if k < 0 {
			return len(data)
		}
		q := j + k
		n := 0
		for b := q - 1; b > i && data[b] == '\\'; b-- {
			n++
		}
		if n%2 == 0 {
			return q + 1
		}
		j = q + 1
	}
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

// keyOf decodes key, the bytes between a JSON string's quotes, escaped
// when they hold an escape.
func keyOf(key []byte, escaped bool) (string, error) {
	if !escaped {
		return string(key), nil
	}
	var s string
	err := json.Unmarshal(append(append([]byte{'"'}, key...), '"'), &s)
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
