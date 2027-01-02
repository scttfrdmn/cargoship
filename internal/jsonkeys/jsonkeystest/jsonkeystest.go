// Package jsonkeystest is the guard of a decoder that refuses a document
// missing a key jsonkeys.Missing requires (#3170).
package jsonkeystest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
)

// EachRequiredKeyRefused checks a decoder against the keys of v's type. doc
// is a valid document of that type, as its writer writes it. read decodes
// a document as the decoder under test does, and refused reports whether
// its error is the refusal of a document that lacks a required key.
//
// It fails when doc lacks a required key, when doc records no value of a
// required key at some depth jsonkeys.Required reaches, so nothing checks
// that key (the test's value must fill each nested struct), when read
// refuses doc, and, for each required key doc records, deleted in turn, and
// then, unless its type can hold null (jsonkeys.Nullable), set to null,
// when read doesn't refuse the document, or its error doesn't name the key.
// A field added later without omitempty is then checked too, or the test
// fails until its value records it; RequiredSetPinned fails too, until its
// schema version is stepped. A key of elsewhere is one whose absence
// another check refuses first, as the format floor refuses a document
// without format_floor: the document without it, or with null for it, must
// be refused as its Refused says.
func EachRequiredKeyRefused(t *testing.T, doc []byte, v any, read func(doc []byte) error, refused func(error) bool,
	elsewhere ...Elsewhere) {
	t.Helper()
	missing, err := jsonkeys.Missing(doc, v)
	if err != nil || len(missing) > 0 {
		t.Fatalf("the valid document lacks %v (%v)", missing, err)
	}
	if err := read(doc); err != nil {
		t.Fatalf("the valid document is refused: %v", err)
	}
	root, err := decode(doc)
	if err != nil {
		t.Fatal(err)
	}
	var present []keyAt
	walk(root, reflect.TypeOf(v), nil, &present)
	covered := map[string]bool{}
	for _, k := range present {
		covered[k.general()] = true
	}
	for _, p := range jsonkeys.Required(v) {
		if !covered[p] {
			t.Errorf("the valid document records no %s, so nothing checks that it is required: fill it in", p)
		}
	}
	for _, k := range present {
		name := k.String()
		check := func(t *testing.T, edit func([]byte) ([]byte, error), how string) {
			data, err := edit(doc)
			if err != nil {
				t.Fatal(err)
			}
			err = read(data)
			other := otherCheck(elsewhere, name)
			switch {
			case err == nil:
				t.Errorf("a document %s %s is read", how, name)
			case other != nil:
				if !other(err) {
					t.Errorf("a document %s %s isn't refused as the check that refuses it first does: %v", how, name, err)
				}
			case !refused(err):
				t.Errorf("a document %s %s is refused, but not as one that lacks a required key: %v", how, name, err)
			case !strings.Contains(err.Error(), name):
				t.Errorf("the refusal doesn't name %s: %v", name, err)
			}
		}
		t.Run(name, func(t *testing.T) { check(t, k.cut, "without") })
		if !k.nullable {
			// #3170 review, finding 1: encoding/json reads null into it as
			// no value at all, the zero value a missing key decodes to.
			t.Run(name+"=null", func(t *testing.T) { check(t, k.null, "with null for") })
		}
	}
}

// Complete returns doc, a JSON document of v's type that a test writes by
// hand, with each key it lacks that every encode of the type writes, at
// every depth, added with the encoding of its field's zero value, as a
// writer writes a value that leaves the field zero (#3170). A test whose
// subject is another part of a document states that part alone; a reader's
// refusal of a document without a required key is EachRequiredKeyRefused's
// subject. The document is encoded again, its members in key order, its
// numbers as written.
func Complete(t *testing.T, doc []byte, v any) []byte {
	t.Helper()
	root, err := decode(doc)
	if err != nil {
		t.Fatalf("complete the document: %v", err)
	}
	fill(root, reflect.TypeOf(v))
	out, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("complete the document: %v", err)
	}
	return out
}

// fill adds to node, a decoded value of t, each required key of t it
// lacks, at every depth, with the encoding of its zero value.
func fill(node any, t reflect.Type) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if node == nil || jsonkeys.Leaf(t) {
		return
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		items, _ := node.([]any)
		for _, item := range items {
			fill(item, t.Elem())
		}
	case reflect.Map:
		items, _ := node.(map[string]any)
		for _, item := range items {
			fill(item, t.Elem())
		}
	case reflect.Struct:
		obj, _ := node.(map[string]any)
		if obj == nil {
			return
		}
		for _, f := range jsonkeys.Fields(t) {
			val, ok := obj[f.Name]
			switch {
			case ok:
				fill(val, f.Type)
			case f.Required:
				zero, err := json.Marshal(reflect.Zero(f.Type).Interface())
				if err == nil {
					obj[f.Name] = json.RawMessage(zero)
				}
			}
		}
	}
}

// RequiredSetPinned is the guard of a record type's required set (#3170
// review, finding 2): the keys every encode of v's type writes
// (jsonkeys.Required) are those the golden file pins to the schema version
// schema, the value of the constant named schemaName. It fails when they
// differ and the golden file pins the same version: a field added without
// omitempty, or that lost it, makes every record an earlier release wrote
// lack its key, and the reader refuse each one at once. Such a field is
// either optional, with its default stated where it is read, or comes with
// a step of the constant and a decision about the records at the old
// version. It fails too when the constant was stepped, until the golden
// file is written anew, and it prints the file's content either way. The
// version is a number (resume.StateSchema) or a string
// (manifest.ManifestVersion, "2.3"), written as fmt writes it.
func RequiredSetPinned[S ~int | ~string](t *testing.T, v any, schemaName string, schema S, golden string) {
	t.Helper()
	data, err := os.ReadFile(golden) // #nosec G304 -- a test's own golden file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if problem := pinnedProblem(v, schemaName, fmt.Sprint(schema), golden, data); problem != "" {
		t.Fatal(problem)
	}
}

// pinnedProblem is what RequiredSetPinned fails with, "" when the golden
// file, golden's content data (nil when there is none), pins v's required
// set at schema.
func pinnedProblem(v any, schemaName, schema, golden string, data []byte) string {
	got := jsonkeys.Required(v)
	rendered := renderPinned(v, schemaName, schema, got)
	if data == nil {
		return fmt.Sprintf("%s pins no required set: write it as\n%s", golden, rendered)
	}
	pinned, keys, ok := parsePinned(data)
	switch {
	case !ok:
		return fmt.Sprintf("%s holds no \"schema N\" line: write it as\n%s", golden, rendered)
	case pinned != schema:
		return fmt.Sprintf("%s is %s, and %s pins the required set of %s: write it anew, for %s, as\n%s",
			schemaName, schema, golden, pinned, schema, rendered)
	case slices.Equal(keys, got):
		return ""
	}
	added, removed := diff(keys, got), diff(got, keys)
	return fmt.Sprintf("the keys every %T records changed (added %v, removed %v), and %s is still %s. Every "+
		"record an earlier release wrote lacks an added key, and is refused as damaged: make the field optional "+
		"(omitempty), with its default stated where it is read, or step %s and decide what becomes of the "+
		"records at %s, then write %s as\n%s", v, added, removed, schemaName, schema, schemaName, schema, golden, rendered)
}

// renderPinned is the golden file of v's required set, keys, at schema.
func renderPinned(v any, schemaName, schema string, keys []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# The keys every %T records (jsonkeys.Required), pinned to %s (#3170).\n", v, schemaName)
	fmt.Fprintf(&b, "# A change to them comes with a step of %s: see the jsonkeys package doc.\n", schemaName)
	fmt.Fprintf(&b, "schema %s\n", schema)
	for _, k := range keys {
		b.WriteString(k + "\n")
	}
	return b.String()
}

// parsePinned reads a golden file of a required set: its schema version and
// its keys, sorted.
func parsePinned(data []byte) (schema string, keys []string, ok bool) {
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "schema "):
			schema = strings.TrimSpace(strings.TrimPrefix(line, "schema "))
			if schema == "" || strings.ContainsAny(schema, " \t") {
				return "", nil, false
			}
			ok = true
		default:
			keys = append(keys, line)
		}
	}
	sort.Strings(keys)
	return schema, keys, ok
}

// diff is the keys of b that a lacks.
func diff(a, b []string) []string {
	var out []string
	for _, k := range b {
		if !slices.Contains(a, k) {
			out = append(out, k)
		}
	}
	return out
}

// Elsewhere is a required key, a path as jsonkeys.Missing writes it, whose
// absence a check before the key check refuses: Refused reports whether an
// error is that refusal.
type Elsewhere struct {
	Key     string
	Refused func(error) bool
}

// otherCheck is the Refused of name's Elsewhere, or nil.
func otherCheck(elsewhere []Elsewhere, name string) func(error) bool {
	for _, e := range elsewhere {
		if e.Key == name {
			return e.Refused
		}
	}
	return nil
}

// step is one step of a path into a document: a key of an object, an
// index of a list (key ""), or a key of a map (isMap).
type step struct {
	key   string
	index int
	isMap bool
}

// keyAt is a required key a document records: the path to its object, the
// key, and whether its type can hold null (jsonkeys.Nullable).
type keyAt struct {
	path     []step
	key      string
	nullable bool
}

// String is the path as jsonkeys.Missing writes it.
func (k keyAt) String() string {
	var b strings.Builder
	for _, s := range k.path {
		switch {
		case s.isMap:
			fmt.Fprintf(&b, "[%q]", s.key)
		case s.key == "":
			fmt.Fprintf(&b, "[%d]", s.index)
		default:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s.key)
		}
	}
	if b.Len() > 0 {
		b.WriteByte('.')
	}
	b.WriteString(k.key)
	return b.String()
}

// general is the path as jsonkeys.Required writes it.
func (k keyAt) general() string {
	var b strings.Builder
	for _, s := range k.path {
		switch {
		case s.isMap:
			b.WriteString("{}")
		case s.key == "":
			b.WriteString("[]")
		default:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s.key)
		}
	}
	if b.Len() > 0 {
		b.WriteByte('.')
	}
	b.WriteString(k.key)
	return b.String()
}

// cut returns doc, a valid JSON document, without the key, and every other
// byte as it was, so a digest a record keeps of a value in it, as a cache
// entry's manifest_sha256 of its manifest, still matches: the document
// lacks the key, and nothing else tells it from a valid one.
func (k keyAt) cut(doc []byte) ([]byte, error) {
	m, err := k.member(doc)
	if err != nil {
		return nil, err
	}
	from, to := m.start, m.end
	if after := skipSpace(doc, to); after < len(doc) && doc[after] == ',' {
		to = after + 1 // the comma after it
	} else if m.comma >= 0 {
		from = m.comma // the last member: the comma before it
	}
	out := append([]byte(nil), doc[:from]...)
	return append(out, doc[to:]...), nil
}

// null returns doc, a valid JSON document, with null for the key's value,
// and every other byte as it was, as cut keeps them.
func (k keyAt) null(doc []byte) ([]byte, error) {
	m, err := k.member(doc)
	if err != nil {
		return nil, err
	}
	out := append(append([]byte(nil), doc[:m.value]...), "null"...)
	return append(out, doc[m.end:]...), nil
}

// member is where the key is in doc, a valid JSON document.
func (k keyAt) member(doc []byte) (member, error) {
	start := skipSpace(doc, 0) // the value at the path so far
	for _, s := range k.path {
		var ok bool
		if s.key == "" && !s.isMap {
			start, ok = element(doc, start, s.index)
		} else {
			var m member
			m, ok = memberOf(doc, start, s.key)
			start = m.value
		}
		if !ok {
			return member{}, fmt.Errorf("the document has no %s", k)
		}
	}
	m, ok := memberOf(doc, start, k.key)
	if !ok {
		return member{}, fmt.Errorf("the document has no %s", k)
	}
	return m, nil
}

// member is where a member of an object is in a document: from its key to
// the end of its value, its value's start, and the comma before it, or -1.
type member struct {
	start, end, value, comma int
}

// memberOf finds the member named key of the object at doc[at:].
func memberOf(doc []byte, at int, key string) (member, bool) {
	if at >= len(doc) || doc[at] != '{' {
		return member{}, false
	}
	comma := -1
	for i := skipSpace(doc, at+1); i < len(doc) && doc[i] != '}'; {
		kend := skipString(doc, i)
		var name string
		if json.Unmarshal(doc[i:kend], &name) != nil {
			return member{}, false
		}
		v := skipSpace(doc, skipSpace(doc, kend)+1) // past the colon
		vend := skipValue(doc, v)
		if name == key {
			return member{start: i, end: vend, value: v, comma: comma}, true
		}
		i = skipSpace(doc, vend)
		if i < len(doc) && doc[i] == ',' {
			comma = i
			i = skipSpace(doc, i+1)
		}
	}
	return member{}, false
}

// element finds the start of element n of the list at doc[at:].
func element(doc []byte, at, n int) (int, bool) {
	if at >= len(doc) || doc[at] != '[' {
		return 0, false
	}
	for i, j := skipSpace(doc, at+1), 0; i < len(doc) && doc[i] != ']'; j++ {
		if j == n {
			return i, true
		}
		i = skipSpace(doc, skipValue(doc, i))
		if i < len(doc) && doc[i] == ',' {
			i = skipSpace(doc, i+1)
		}
	}
	return 0, false
}

func skipSpace(doc []byte, i int) int {
	for i < len(doc) && strings.IndexByte(" \t\n\r", doc[i]) >= 0 {
		i++
	}
	return i
}

// skipString is the index just past the string that starts at doc[i].
func skipString(doc []byte, i int) int {
	for j := i + 1; j < len(doc); j++ {
		switch doc[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(doc)
}

// skipValue is the index just past the value that starts at doc[i].
func skipValue(doc []byte, i int) int {
	switch {
	case i >= len(doc):
		return i
	case doc[i] == '"':
		return skipString(doc, i)
	case doc[i] == '{' || doc[i] == '[':
		depth := 0
		for j := i; j < len(doc); {
			switch doc[j] {
			case '"':
				j = skipString(doc, j)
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
		return len(doc)
	}
	j := i
	for j < len(doc) && strings.IndexByte(",}] \t\n\r", doc[j]) < 0 {
		j++
	}
	return j
}

func decode(doc []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(doc))
	d.UseNumber()
	var v any
	return v, d.Decode(&v)
}

// walk adds to out each required key of t that node, a decoded value of
// t, records, at path.
func walk(node any, t reflect.Type, path []step, out *[]keyAt) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if node == nil || jsonkeys.Leaf(t) {
		return
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		items, _ := node.([]any)
		for i, item := range items {
			walk(item, t.Elem(), append(slicesClone(path), step{index: i}), out)
		}
		return
	case reflect.Map:
		items, _ := node.(map[string]any)
		keys := make([]string, 0, len(items))
		for k := range items {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walk(items[k], t.Elem(), append(slicesClone(path), step{key: k, isMap: true}), out)
		}
		return
	case reflect.Struct:
	default:
		return
	}
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	for _, f := range jsonkeys.Fields(t) {
		val, ok := obj[f.Name]
		if !ok {
			continue
		}
		if f.Required {
			*out = append(*out, keyAt{path: slicesClone(path), key: f.Name, nullable: jsonkeys.Nullable(f.Type)})
		}
		walk(val, f.Type, append(slicesClone(path), step{key: f.Name}), out)
	}
}

func slicesClone(p []step) []step { return append([]step(nil), p...) }
