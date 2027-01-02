// Package jsonkeystest is the guard of a decoder that refuses a document
// missing a key jsonkeys.Missing requires (#3170).
package jsonkeystest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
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
// refuses doc, and, for each required key doc records, deleted in turn, when
// read doesn't refuse the document without it, or its error doesn't name
// the key. A field added later without omitempty is then checked too, or
// the test fails until its value records it. A key of elsewhere is one whose
// absence another check refuses first, as the format floor refuses a
// document without format_floor: the document without it must be refused as
// its Refused says.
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
		t.Run(name, func(t *testing.T) {
			data, err := k.cut(doc)
			if err != nil {
				t.Fatal(err)
			}
			err = read(data)
			other := otherCheck(elsewhere, name)
			switch {
			case err == nil:
				t.Errorf("a document without %s is read", name)
			case other != nil:
				if !other(err) {
					t.Errorf("a document without %s isn't refused as the check that refuses it first does: %v", name, err)
				}
			case !refused(err):
				t.Errorf("a document without %s is refused, but not as one that lacks a required key: %v", name, err)
			case !strings.Contains(err.Error(), name):
				t.Errorf("the refusal doesn't name %s: %v", name, err)
			}
		})
	}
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

// keyAt is a required key a document records: the path to its object, and
// the key.
type keyAt struct {
	path []step
	key  string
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
			return nil, fmt.Errorf("the document has no %s", k)
		}
	}
	m, ok := memberOf(doc, start, k.key)
	if !ok {
		return nil, fmt.Errorf("the document has no %s", k)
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
			*out = append(*out, keyAt{path: slicesClone(path), key: f.Name})
		}
		walk(val, f.Type, append(slicesClone(path), step{key: f.Name}), out)
	}
}

func slicesClone(p []step) []step { return append([]step(nil), p...) }
