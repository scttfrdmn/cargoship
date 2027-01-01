package cmd

import (
	"reflect"
	"testing"
)

// TestPrunedNested_JudgesNoKeptSet pins #3166 review round 17, item 2, and
// rule K: rounds 15 and 16 had each prune build, eagerly, a set of every
// key each manifest it read names, the plan's versions twice, to choose
// between "keep it" and "remove it by hand", with no nested root in sight,
// against the bounded-memory design. A prune says to remove nothing by hand
// now, so what it found of the nested roots holds no such set, nor the
// manifests it read: only the keys the plan's versions name (#2964), and
// the versions whose runs it locks (#3186).
func TestPrunedNested_JudgesNoKeptSet(t *testing.T) {
	typ := reflect.TypeFor[prunedNested]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		switch f.Name {
		case "names", "versions":
			continue
		}
		switch f.Type.Kind() {
		case reflect.Map, reflect.Slice, reflect.Array:
			t.Errorf("prunedNested.%s (%s): a prune's nested look holds no set of what it keeps, nor the manifests "+
				"it read", f.Name, f.Type)
		}
	}
}
