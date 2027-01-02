package jsonkeystest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
)

type item struct {
	ID int `json:"id"`
}

type record struct {
	Mark  string          `json:"mark"`
	Name  string          `json:"name"`
	Items []item          `json:"items"`
	ByKey map[string]item `json:"by_key,omitempty"`
	Note  string          `json:"note,omitempty"`
}

var errIncomplete = errors.New("incomplete")

var errNoMark = errors.New("no mark")

// readRecord is a decoder that refuses a record without mark as errNoMark,
// first, and one without any other key it always writes as errIncomplete,
// naming the keys.
func readRecord(data []byte) error {
	var head struct {
		Mark *string `json:"mark"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	if head.Mark == nil {
		return errNoMark
	}
	missing, err := jsonkeys.Missing(data, &record{})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("records no %s: %w", jsonkeys.List(missing), errIncomplete)
	}
	return nil
}

// TestEachRequiredKeyRefused runs the guard against a decoder that refuses
// as it should, at every depth, with a key another check refuses first.
func TestEachRequiredKeyRefused(t *testing.T) {
	doc, err := json.Marshal(record{Mark: "m", Name: "n", Items: []item{{ID: 1}, {ID: 2}},
		ByKey: map[string]item{"a": {ID: 3}}})
	require.NoError(t, err)
	EachRequiredKeyRefused(t, doc, &record{}, readRecord, func(err error) bool { return errors.Is(err, errIncomplete) },
		Elsewhere{Key: "mark", Refused: func(err error) bool { return errors.Is(err, errNoMark) }})
}

// TestWalk pins the keys the guard deletes: each required key the document
// records, at the path jsonkeys.Missing names it by, and the general path
// jsonkeys.Required names it by.
func TestWalk(t *testing.T) {
	doc := []byte(`{"mark":"m","name":"n","items":[{"id":1}],"by_key":{"a":{"id":3}},"note":"x"}`)
	root, err := decode(doc)
	require.NoError(t, err)
	var present []keyAt
	walk(root, reflect.TypeFor[*record](), nil, &present)
	var names, general []string
	for _, k := range present {
		names, general = append(names, k.String()), append(general, k.general())
	}
	assert.Equal(t, []string{"mark", "name", "items", "items[0].id", `by_key["a"].id`}, names)
	assert.Equal(t, []string{"mark", "name", "items", "items[].id", "by_key{}.id"}, general)

	for _, k := range present {
		data, err := k.cut(doc)
		require.NoError(t, err)
		require.True(t, json.Valid(data), "%s", data)
		missing, err := jsonkeys.Missing(data, &record{})
		require.NoError(t, err)
		assert.Equal(t, []string{k.String()}, missing, "removing %s removes it alone", k)
	}
}

// TestCut pins that a cut leaves every other byte as it was: the first,
// a middle and the last member, nested, and in an indented document.
func TestCut(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		key  keyAt
		want string
	}{
		{`{"a":1,"b":2,"c":3}`, keyAt{key: "a"}, `{"b":2,"c":3}`},
		{`{"a":1,"b":2,"c":3}`, keyAt{key: "b"}, `{"a":1,"c":3}`},
		{`{"a":1,"b":2,"c":3}`, keyAt{key: "c"}, `{"a":1,"b":2}`},
		{`{"a":1}`, keyAt{key: "a"}, `{}`},
		{`{"l":[{"x":"}\"","y":2},{"x":3,"y":4}]}`, keyAt{path: []step{{key: "l"}, {index: 1}}, key: "y"},
			`{"l":[{"x":"}\"","y":2},{"x":3}]}`},
		{`{"m":{"k":{"id":1,"n":2}}}`, keyAt{path: []step{{key: "m"}, {key: "k", isMap: true}}, key: "id"},
			`{"m":{"k":{"n":2}}}`},
		{"{\n  \"a\": 1,\n  \"b\": {\"raw\": [1, 2]}\n}", keyAt{key: "b"}, "{\n  \"a\": 1\n}"},
	} {
		got, err := tc.key.cut([]byte(tc.doc))
		require.NoError(t, err, tc.doc)
		assert.Equal(t, tc.want, string(got), tc.doc)
	}
	_, err := keyAt{key: "z"}.cut([]byte(`{"a":1}`))
	assert.Error(t, err, "a key the document doesn't hold")
}

// TestNull pins the guard's null edit (#3170 review, finding 1): the key's
// value, and only it, becomes null.
func TestNull(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		key  keyAt
		want string
	}{
		{`{"a":1,"b":"two","c":3}`, keyAt{key: "b"}, `{"a":1,"b":null,"c":3}`},
		{`{"l":[{"x":"}\"","y":{"z":[1]}}]}`, keyAt{path: []step{{key: "l"}, {index: 0}}, key: "y"},
			`{"l":[{"x":"}\"","y":null}]}`},
		{"{\n  \"a\": true\n}", keyAt{key: "a"}, "{\n  \"a\": null\n}"},
	} {
		got, err := tc.key.null([]byte(tc.doc))
		require.NoError(t, err, tc.doc)
		assert.Equal(t, tc.want, string(got), tc.doc)
	}
	_, err := keyAt{key: "z"}.null([]byte(`{"a":1}`))
	assert.Error(t, err, "a key the document doesn't hold")
}

// TestOtherCheck pins the lookup of a key another check refuses.
func TestOtherCheck(t *testing.T) {
	refused := func(error) bool { return true }
	assert.NotNil(t, otherCheck([]Elsewhere{{Key: "mark", Refused: refused}}, "mark"))
	assert.Nil(t, otherCheck([]Elsewhere{{Key: "mark", Refused: refused}}, "name"))
	assert.Nil(t, otherCheck(nil, "mark"))
}

// pinnedV1 is a record type at schema 1, and pinnedPlanted the same type
// with a field added without omitempty, as a later release might add it.
type pinnedV1 struct {
	ID   string `json:"id"`
	Note string `json:"note,omitempty"`
}

type pinnedPlanted struct {
	ID    string `json:"id"`
	Note  string `json:"note,omitempty"`
	Added int    `json:"added"`
}

// TestRequiredSetPinned pins the guard of #3170 review, finding 2: a record
// type's required set changes only with a step of its schema version.
func TestRequiredSetPinned(t *testing.T) {
	golden := []byte(renderPinned(&pinnedV1{}, "testSchema", "1", []string{"id"}))
	assert.Empty(t, pinnedProblem(&pinnedV1{}, "testSchema", "1", "v1.golden", golden), "the set as pinned")

	problem := pinnedProblem(&pinnedPlanted{}, "testSchema", "1", "v1.golden", golden)
	assert.Contains(t, problem, "added [added], removed []", "a field added without omitempty, at the same schema")
	assert.Contains(t, problem, "testSchema is still 1")
	assert.Contains(t, problem, "make the field optional (omitempty), with its default stated where it is read, "+
		"or step testSchema and decide what becomes of the records at 1")
	assert.Contains(t, problem, "schema 1\nadded\nid\n", "and what to write, once decided")

	problem = pinnedProblem(&pinnedPlanted{}, "testSchema", "2", "v1.golden", golden)
	assert.Contains(t, problem, "testSchema is 2, and v1.golden pins the required set of 1: write it anew, for 2")
	assert.NotContains(t, problem, "is still", "a stepped schema is the way a set changes")

	removed := []byte(renderPinned(&pinnedPlanted{}, "testSchema", "1", []string{"added", "id"}))
	assert.Contains(t, pinnedProblem(&pinnedV1{}, "testSchema", "1", "v1.golden", removed), "added [], removed [added]",
		"a field that gains omitempty changes the set too")

	assert.Contains(t, pinnedProblem(&pinnedV1{}, "testSchema", "1", "none.golden", nil), "none.golden pins no required set")
	assert.Contains(t, pinnedProblem(&pinnedV1{}, "testSchema", "1", "bad.golden", []byte("id\n")), `holds no "schema N" line`)
	assert.Contains(t, pinnedProblem(&pinnedV1{}, "testSchema", "1", "bad.golden", []byte("schema 1 2\nid\n")),
		`holds no "schema N" line`)
	dotted := []byte(renderPinned(&pinnedV1{}, "testVersion", "2.3", []string{"id"}))
	assert.Empty(t, pinnedProblem(&pinnedV1{}, "testVersion", "2.3", "v.golden", dotted), "a version as a string")
	assert.Contains(t, pinnedProblem(&pinnedV1{}, "testVersion", "2.4", "v.golden", dotted),
		"testVersion is 2.4, and v.golden pins the required set of 2.3")
}

// TestComplete pins the completion of a hand-written document (#3170): each
// required key it lacks, at every depth, holds its zero value, as a writer
// writes it, and what it states stays.
func TestComplete(t *testing.T) {
	type leaf struct {
		ID   int    `json:"id"`
		Note string `json:"note,omitempty"`
	}
	type doc struct {
		Name  string          `json:"name"`
		When  time.Time       `json:"when"`
		Inner leaf            `json:"inner"`
		Ptr   *leaf           `json:"ptr"`
		List  []leaf          `json:"list"`
		ByKey map[string]leaf `json:"by_key"`
		Opt   string          `json:"opt,omitempty"`
	}
	got := Complete(t, []byte(`{"name":"n","list":[{"note":"x"}],"by_key":{"a":{}},"ptr":{}}`), &doc{})
	assert.JSONEq(t, `{"name":"n","when":"0001-01-01T00:00:00Z","inner":{"id":0},"ptr":{"id":0},`+
		`"list":[{"id":0,"note":"x"}],"by_key":{"a":{"id":0}}}`, string(got))
	missing, err := jsonkeys.Missing(got, &doc{})
	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.JSONEq(t, `{"name":"","when":"0001-01-01T00:00:00Z","inner":{"id":0},"ptr":null,"list":null,"by_key":null}`,
		string(Complete(t, []byte(`{}`), &doc{})), "a pointer, a list and a map are null, as a writer writes a nil one")
}
