package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// mixedRootsJSON is the mixed_source_roots field of `info --json` and `list
// --json` (#1827): how the files of an upload's dataset don't share one
// source root (#1713), as their warning on stderr says it. Roots is each
// root its version chain records and the versions that record it, newest
// first; or, for a chain whose versions agree (a compacted one), Outside is
// the files outside the root it records. The field is left out when the
// files share one root.
type mixedRootsJSON struct {
	Roots   []mixedRootJSON  `json:"roots,omitempty"`
	Outside *outsideRootJSON `json:"outside_root,omitempty"`
}

// mixedRootJSON is one root of mixedRootsJSON.Roots.
type mixedRootJSON struct {
	SourcePath string   `json:"source_path"`
	UploadIDs  []string `json:"upload_ids"`
}

// outsideRootJSON is mixedRootsJSON.Outside: the root the dataset records,
// how many of its files aren't under it, and the first of them in path order.
type outsideRootJSON struct {
	SourcePath string `json:"source_path"`
	Files      int    `json:"files"`
	First      string `json:"first"`
}

// asJSON is mr as mixed_source_roots; nil when the files share one root.
func (mr mixedRoots) asJSON() *mixedRootsJSON {
	switch {
	case len(mr.roots) > 0:
		out := &mixedRootsJSON{}
		for _, r := range mr.roots {
			out.Roots = append(out.Roots, mixedRootJSON{SourcePath: r.SourcePath, UploadIDs: r.UploadIDs})
		}
		return out
	case mr.outside.Files > 0:
		return &mixedRootsJSON{Outside: &outsideRootJSON{SourcePath: mr.outside.SourcePath, Files: mr.outside.Files,
			First: mr.outside.First}}
	}
	return nil
}

// withJSONField returns doc, a JSON object as json.MarshalIndent writes it
// with no prefix and a two-space indent, with key set to value as its last
// member. The members before it, and their order, are doc's. `info --json`
// prints the version's manifest as stored, as manifest.ToJSON writes it, and
// adds mixed_source_roots to it this way (#1827).
func withJSONField(doc []byte, key string, value any) ([]byte, error) {
	body := bytes.TrimRight(doc, "\n")
	if !bytes.HasSuffix(body, []byte("}")) {
		return nil, fmt.Errorf("add %s: not a JSON object", key)
	}
	k, err := json.Marshal(key)
	if err != nil {
		return nil, fmt.Errorf("add %s: %w", key, err)
	}
	v, err := json.MarshalIndent(value, "  ", "  ")
	if err != nil {
		return nil, fmt.Errorf("add %s: %w", key, err)
	}
	head := bytes.TrimRight(body[:len(body)-1], " \n")
	var out bytes.Buffer
	out.Write(head)
	if !bytes.HasSuffix(head, []byte("{")) {
		out.WriteByte(',')
	}
	out.WriteString("\n  ")
	out.Write(k)
	out.WriteString(": ")
	out.Write(v)
	out.WriteString("\n}")
	if !json.Valid(out.Bytes()) {
		return nil, fmt.Errorf("add %s: the result isn't valid JSON", key)
	}
	return out.Bytes(), nil
}
