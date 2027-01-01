package config

import (
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
)

// FloorLine is the line that marks a config file as one for v0.58.0 and
// later (#3166): the top-level key floor.Key set to floor.Mark. Every writer
// of a config file writes it, and every reader refuses a file that sets a
// key without it, with floor.Message and the way on, to add the line
// (floorWayOn): a release before v0.58.0 read the file, and this one reads
// it otherwise.
const FloorLine = floor.Key + ": " + floor.Mark

// floorWayOn is the way on from a config file a release before v0.58.0 read
// (#3166 review round 6): floor.ErrBelow's text, the fact alone, gives none,
// and the one it gave, a manifest's, to restore and upload again, doesn't
// work for a config file.
const floorWayOn = "add the top-level line `" + FloorLine + "` to it"

// checkFloor refuses top, the top-level mapping of the YAML config file at
// path, when it sets any key but no format floor (#3166). One that sets no
// key sets nothing, as an empty file, or one of only comments, and needs
// none. The key is matched whatever its case, as the readers fold it, and a
// value that isn't one plain scalar is no marker.
func checkFloor(path string, top *yaml.Node) error {
	if top == nil || top.Kind != yaml.MappingNode || len(top.Content) == 0 {
		return nil
	}
	mark := ""
	for i := 0; i+1 < len(top.Content); i += 2 {
		k, v := yamlkeys.Deref(top.Content[i]), yamlkeys.Deref(top.Content[i+1])
		if k == nil || v == nil || strings.ToLower(k.Value) != floor.Key {
			continue
		}
		if v.Kind == yaml.ScalarNode && v.Tag != "!!null" {
			mark = v.Value
		}
	}
	err := floor.Check(path, mark)
	if errors.Is(err, floor.ErrBelow) {
		return fmt.Errorf("%w; %s", err, floorWayOn)
	}
	return err
}

// checkFloorData is checkFloor of data, the YAML config file at path. Data
// that doesn't parse, or isn't a mapping, is left to the reader, which
// refuses it as that.
func checkFloorData(path string, data []byte) error {
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil
	}
	return checkFloor(path, doc.Content[0])
}

// withFloor sets the format floor in top, the top-level mapping of a config
// file a writer writes, as its first key, unless top sets it already
// (#3166).
func withFloor(top *yaml.Node) {
	for i := 0; i+1 < len(top.Content); i += 2 {
		if strings.ToLower(top.Content[i].Value) == floor.Key {
			top.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: floor.Mark}
			return
		}
	}
	top.Content = append([]*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: floor.Key},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: floor.Mark},
	}, top.Content...)
}
