package cmd

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// legacyKeptJSON is a resume's pipeline.Result.LegacyKept in a --json
// result (#2312): the objects it found and kept under its upload at keys a
// direct upload before v0.44.0 stored its files at, which no manifest names.
// They stay billed until removed by hand, and the budget doesn't count them.
type legacyKeptJSON struct {
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
	// ByClass is the objects and bytes in each class S3 lists them in.
	ByClass map[string]legacyKeptClass `json:"by_class"`
	// KeysFile is the file their keys are listed in, one per line; empty
	// when it couldn't be written.
	KeysFile string `json:"keys_file,omitempty"`
}

// legacyKeptClass is a class's objects and bytes in legacyKeptJSON.
type legacyKeptClass struct {
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// legacyKeptOf is k as a --json result holds it: nil when the resume kept
// none.
func legacyKeptOf(k pipeline.LegacyKept) *legacyKeptJSON {
	if k.Objects == 0 {
		return nil
	}
	out := &legacyKeptJSON{Objects: k.Objects, Bytes: k.Bytes, KeysFile: k.KeysFile,
		ByClass: make(map[string]legacyKeptClass, len(k.ByClass))}
	for class, t := range k.ByClass {
		out.ByClass[string(class)] = legacyKeptClass{Objects: t.Objects, Bytes: t.Bytes}
	}
	return out
}

// printLegacyKept writes the summary's line of k, what a resume kept of a
// direct upload's copies from before v0.44.0 (#2312), to w: nothing when it
// kept none. The sweep's warning on stderr says what they are, and how to
// remove them. #2988 review, round 5: the line is marked ⚠️, as they stay
// billed, and the budget doesn't count them.
func printLegacyKept(w io.Writer, k pipeline.LegacyKept) {
	if k.Objects == 0 {
		return
	}
	var by []string
	for _, class := range slices.Sorted(maps.Keys(k.ByClass)) {
		by = append(by, fmt.Sprintf("%s %s", class, humanize.IBytes(uint64(max(k.ByClass[class].Bytes, 0)))))
	}
	where := "their keys couldn't be listed in a file"
	if k.KeysFile != "" {
		where = "keys in " + k.KeysFile
	}
	_, _ = fmt.Fprintf(w, "⚠️ Kept, pre-v0.44.0: %d %s (%s) no manifest names, not removed; %s\n", k.Objects,
		plural(int(k.Objects), "object", "objects"), strings.Join(by, ", "), where)
}
