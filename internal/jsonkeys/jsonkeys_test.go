package jsonkeys

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type inner struct {
	ID   int    `json:"id"`
	Note string `json:"note,omitempty"`
}

type Embedded struct {
	Shared string `json:"shared"`
}

type doc struct {
	Embedded
	Name    string            `json:"name"`
	Count   int               `json:"count"`
	Flag    bool              `json:"flag,omitempty"`
	When    time.Time         `json:"when"`
	Later   time.Time         `json:"later,omitzero"`
	Raw     json.RawMessage   `json:"raw"`
	Skipped string            `json:"-"`
	Untag   string            //nolint:tagliatelle // a field without a tag is keyed by its name
	Inner   inner             `json:"inner"`
	Ptr     *inner            `json:"ptr,omitempty"`
	List    []inner           `json:"list,omitempty"`
	ByName  map[string]inner  `json:"by_name,omitempty"`
	Strings []string          `json:"strings"`
	Labels  map[string]string `json:"labels"`
	hidden  string
}

// full is a doc whose every key is present, nested ones included.
const full = `{"shared":"s","name":"n","count":0,"when":"2027-01-01T00:00:00Z","raw":{"any":1},"Untag":"u",
"inner":{"id":1},"ptr":{"id":2},"list":[{"id":3},{"id":4}],"by_name":{"a":{"id":5}},"strings":null,
"labels":{}}`

// TestMissing pins #3170's presence check: the keys a document lacks that
// every encode of its type writes, at every depth, as paths, and none that
// an encode may leave out.
func TestMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want []string
	}{
		{name: "none", edit: func(map[string]any) {}},
		{name: "a top-level key", edit: func(m map[string]any) { delete(m, "count") }, want: []string{"count"}},
		{name: "a zero value is present", edit: func(m map[string]any) { m["count"] = 0; m["name"] = "" }},
		{name: "the keys of an embedded struct", edit: func(m map[string]any) { delete(m, "shared") },
			want: []string{"shared"}},
		{name: "a field without a tag, by its name", edit: func(m map[string]any) { delete(m, "Untag") },
			want: []string{"Untag"}},
		{name: "a key matched under another case, as encoding/json matches it",
			edit: func(m map[string]any) { m["NAME"] = m["name"]; delete(m, "name") }},
		{name: "omitempty, omitzero and - are not required", edit: func(m map[string]any) {
			for _, k := range []string{"flag", "later", "ptr", "list", "by_name"} {
				delete(m, k)
			}
		}},
		{name: "a nested struct", edit: func(m map[string]any) { delete(m["inner"].(map[string]any), "id") },
			want: []string{"inner.id"}},
		{name: "through a pointer", edit: func(m map[string]any) { delete(m["ptr"].(map[string]any), "id") },
			want: []string{"ptr.id"}},
		{name: "a list's items", edit: func(m map[string]any) {
			delete(m["list"].([]any)[1].(map[string]any), "id")
		}, want: []string{"list[1].id"}},
		{name: "a map's values", edit: func(m map[string]any) {
			delete(m["by_name"].(map[string]any)["a"].(map[string]any), "id")
		}, want: []string{`by_name["a"].id`}},
		// #3170 review, finding 1: encoding/json reads null into a field
		// that can't hold it as no value at all.
		{name: "null of a field that can hold it names no object", edit: func(m map[string]any) {
			m["ptr"], m["raw"], m["strings"], m["labels"] = nil, nil, nil, nil
		}},
		{name: "null of a struct is missing", edit: func(m map[string]any) { m["inner"] = nil },
			want: []string{"inner"}},
		{name: "null of a leaf, a number or a string is missing", edit: func(m map[string]any) {
			m["when"], m["count"], m["name"] = nil, nil, nil
		}, want: []string{"count", "name", "when"}},
		{name: "null of a nested key is missing", edit: func(m map[string]any) {
			m["inner"].(map[string]any)["id"] = nil
		}, want: []string{"inner.id"}},
		{name: "a null item of a list or a map of structs is missing", edit: func(m map[string]any) {
			m["list"].([]any)[0] = nil
			m["by_name"].(map[string]any)["a"] = nil
		}, want: []string{`by_name["a"]`, "list[0]"}},
		{name: "null of a key that isn't required is nothing", edit: func(m map[string]any) { m["flag"] = nil }},
		{name: "a leaf's own keys are its own", edit: func(m map[string]any) { m["raw"] = map[string]any{} }},
		{name: "sorted", edit: func(m map[string]any) { delete(m, "when"); delete(m, "count"); delete(m, "raw") },
			want: []string{"count", "raw", "when"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			require.NoError(t, json.Unmarshal([]byte(full), &m))
			tc.edit(m)
			data, err := json.Marshal(m)
			require.NoError(t, err)
			got, err := Missing(data, &doc{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestMissing_WhatAnEncodeWrites pins the premise: an encode of any value
// of the type, its zero value too, records every key Missing requires.
func TestMissing_WhatAnEncodeWrites(t *testing.T) {
	for _, v := range []doc{{}, {Inner: inner{ID: 1}, Ptr: &inner{}, List: []inner{{}},
		ByName: map[string]inner{"k": {}}, Later: time.Now(), Flag: true, hidden: "an unexported field has no key"}} {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		got, err := Missing(data, &v)
		require.NoError(t, err)
		assert.Empty(t, got, "%s", data)
	}
}

// TestMissing_NotAnObject pins that a document, or a value its type reads
// as an object or a list of them, that isn't one is an error, which the
// caller's own decode names.
func TestMissing_NotAnObject(t *testing.T) {
	for _, data := range []string{`[]`, `"x"`, `{`, `{"inner":[1]}`, `{"list":{"a":1}}`, `{"by_name":[1]}`} {
		_, err := Missing([]byte(data), &doc{})
		assert.Error(t, err, data)
	}
	got, err := Missing([]byte(`null`), &doc{})
	require.NoError(t, err)
	assert.Equal(t, []string{"Untag", "count", "inner", "labels", "name", "raw", "shared", "strings", "when"}, got,
		"null, which encoding/json decodes into a struct as nothing at all, lacks every key (#3170 review, finding 1)")
}

// TestMissing_ReadsTheDocumentAsWritten pins the in-place read: keys with
// escapes, strings that hold what delimits a value, a repeated key, and
// indentation, as encoding/json reads them.
func TestMissing_ReadsTheDocumentAsWritten(t *testing.T) {
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(full), &m))
	m["name"] = `a "quoted" } ] , \ value`
	m["Untag"] = `ends in a backslash \` // "...\\": the quote after two backslashes ends it
	m["shared"] = `\"`                   // "\\\"": the one after three doesn't
	m["raw"] = map[string]any{"s": "}]\"", "l": []any{1.5e3, true, false, nil, map[string]any{}}}
	data, err := json.MarshalIndent(m, "", "\t")
	require.NoError(t, err)
	got, err := Missing(data, &doc{})
	require.NoError(t, err)
	assert.Empty(t, got, "%s", data)

	escaped := bytes.Replace(data, []byte(`"count"`), []byte(`"co\u0075nt"`), 1)
	got, err = Missing(escaped, &doc{})
	require.NoError(t, err)
	assert.Empty(t, got, "a key with an escape is the key it decodes to")

	repeated := bytes.Replace(data, []byte(`"inner": {`), []byte(`"inner": {"id": 1}, "inner": {`), 1)
	require.NotEqual(t, data, repeated)
	repeated = bytes.Replace(repeated, []byte(`"inner": {`+"\n\t\t\"id\": 1\n\t}"), []byte(`"inner": {}`), 1)
	got, err = Missing(repeated, &doc{})
	require.NoError(t, err)
	assert.Equal(t, []string{"inner.id"}, got, "a repeated key, which no encode writes, is read at each")
}

// TestRequired pins the general paths of every required key.
func TestRequired(t *testing.T) {
	assert.Equal(t, []string{"Untag", "by_name{}.id", "count", "inner", "inner.id", "labels", "list[].id", "name", "ptr.id",
		"raw", "shared", "strings", "when"}, Required(&doc{}))

	type cycle struct {
		ID   int    `json:"id"`
		Next *cycle `json:"next"`
	}
	assert.Equal(t, []string{"id", "next"}, Required(&cycle{}), "a type that holds itself is walked once")
}

// TestFields pins the keys of a struct type as encoding/json encodes them.
func TestFields(t *testing.T) {
	type dup struct {
		Embedded
		Shared string `json:"shared,omitempty"`
	}
	got := Fields(reflect.TypeFor[dup]())
	require.Len(t, got, 1)
	assert.Equal(t, "shared", got[0].Name)
	assert.False(t, got[0].Required, "the shallower of two fields that claim a name, as encoding/json takes it")
}

// TestList pins how a refusal names the keys.
func TestList(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		want string
	}{
		{nil, ""},
		{[]string{"a"}, "a"},
		{[]string{"a", "b"}, "a or b"},
		{[]string{"a", "b", "c"}, "a, b or c"},
	} {
		assert.Equal(t, tc.want, List(tc.keys))
	}
}
