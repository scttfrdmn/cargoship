package fleet

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// keysFixture exercises the parts of yaml.v3's field matching the walk mirrors.
type keysFixture struct {
	Name     string                `yaml:"name"`
	Untagged int                   // key "untagged"
	Skipped  string                `yaml:"-"`
	Inline   keysInline            `yaml:",inline"`
	Nested   *keysNested           `yaml:"nested,omitempty"`
	List     []keysNested          `yaml:"list"`
	ByName   map[string]keysNested `yaml:"by_name"`
	Self     selfDecoding          `yaml:"self"`
	Any      any                   `yaml:"any"`
	Wait     time.Duration         `yaml:"wait"`
	private  string                // unexported: takes no key
}

var _ = keysFixture{}.private // the field exists only to show it takes no key

type keysInline struct {
	Flat string `yaml:"flat"`
}

type keysNested struct {
	Path string `yaml:"path"`
}

// selfDecoding takes any keys: it decodes itself.
type selfDecoding struct{}

func (*selfDecoding) UnmarshalYAML(*yaml.Node) error { return nil }

func TestUnknownKeys(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []string // UnknownKey.String() of each, in order
	}{
		{name: "empty document", doc: ""},
		{name: "all known", doc: "name: a\nuntagged: 1\nflat: x\nnested:\n  path: p\nlist:\n  - path: q\nby_name:\n  k:\n    path: r\n" +
			"self:\n  anything: 1\nany:\n  whatever: 2\nwait: 5m\n"},
		{name: "top level, with a suggestion", doc: "nmae: a\n", want: []string{"nmae: unknown key (line 1), ignored; did you mean name?"}},
		{name: "top level, nothing close", doc: "name: a\ntrack_deletes: true\n", want: []string{"track_deletes: unknown key (line 2), ignored"}},
		{name: "a dash-tagged field takes no key", doc: "skipped: x\n", want: []string{"skipped: unknown key (line 1), ignored"}},
		{name: "unexported field takes no key", doc: "private: x\n", want: []string{"private: unknown key (line 1), ignored"}},
		{name: "nested pointer", doc: "nested:\n  paht: p\n", want: []string{"nested.paht: unknown key (line 2), ignored; did you mean path?"}},
		{name: "sequence index", doc: "list:\n  - path: a\n  - path: b\n    pth: c\n",
			want: []string{"list[1].pth: unknown key (line 4), ignored; did you mean path?"}},
		{name: "map value", doc: "by_name:\n  box:\n    paths: x\n", want: []string{"by_name.box.paths: unknown key (line 3), ignored; did you mean path?"}},
		{name: "several, in document order", doc: "zzz: 1\nname: a\nnested:\n  qqq: 2\nyyy: 3\n",
			want: []string{"zzz: unknown key (line 1), ignored", "nested.qqq: unknown key (line 4), ignored", "yyy: unknown key (line 5), ignored"}},
		{name: "merge key", doc: "base: &b\n  path: x\n  bogus: y\nlist:\n  - <<: *b\n", want: []string{
			"base: unknown key (line 1), ignored",
			"list[0].bogus: unknown key (line 3), ignored",
		}},
		{name: "second document", doc: "name: a\n---\nname: b\n", want: []string{
			"(document 2): a second YAML document (line 2), ignored: a config is one document",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := UnknownKeys([]byte(tc.doc), &keysFixture{})
			if err != nil {
				t.Fatalf("UnknownKeys: %v", err)
			}
			var gotS []string
			for _, k := range got {
				gotS = append(gotS, k.String())
			}
			if strings.Join(gotS, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(gotS, "\n"), strings.Join(tc.want, "\n"))
			}
			// The decoder is the authority: whatever it calls unknown, so do we.
			dec := yaml.NewDecoder(bytes.NewReader([]byte(tc.doc)))
			dec.KnownFields(true)
			strictErr := dec.Decode(&keysFixture{})
			if strictErr != nil && strings.Contains(strictErr.Error(), "not found in type") != (len(got) > 0) {
				t.Errorf("KnownFields decode says %v; UnknownKeys found %d", strictErr, len(got))
			}
		})
	}
}

func TestUnknownKeys_Errors(t *testing.T) {
	if _, err := UnknownKeys([]byte("name: [unclosed\n"), &keysFixture{}); err == nil {
		t.Error("malformed YAML must be an error")
	}
	if _, err := UnknownKeys([]byte("name: a\n"), nil); err == nil {
		t.Error("a nil target must be an error")
	}
	// A type mismatch is the decoder's error to report, not an unknown key.
	got, err := UnknownKeys([]byte("untagged: notanumber\n"), &keysFixture{})
	if err != nil || len(got) != 0 {
		t.Errorf("type mismatch: got %v, %v; want no unknown keys", got, err)
	}
}

// TestUnknownKeys_FallsBackToTheDecoder covers a walk that finds nothing where
// the decoder found an unknown key: the decoder's finding is still reported.
func TestUnknownKeys_FallsBackToTheDecoder(t *testing.T) {
	keys, err := strictUnknownFields([]byte("name: a\nbogus: 1\n"), reflect.TypeOf(keysFixture{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].Path != "bogus" || keys[0].Line != 2 {
		t.Errorf("strictUnknownFields = %+v, want bogus at line 2", keys)
	}
}

// TestUnknownKeys_GhostshipConfig runs the #1306 repro against the real fleet
// config type: every struct it reaches (s3_config, optimization_config,
// watch_paths, archival_rules) is checked.
func TestUnknownKeys_GhostshipConfig(t *testing.T) {
	doc := `id: box-1
s3_config:
  bucket: b
  regoin: us-west-2
  http_transport:
    enablehttp2: true
    bogus: 1
optimization_config:
  enable_bbr: true
  chunk_size_mb: 32
watch_paths:
  - path: /data
    exclude_pattern: [".ssh"]
archival_rules:
  - name: r
    shedule: daily
track_deletes: true
scan_interval: 1h
`
	got, err := UnknownKeys([]byte(doc), &launch.GhostShipConfig{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"s3_config.regoin: unknown key (line 4), ignored",
		"s3_config.http_transport.bogus: unknown key (line 7), ignored",
		"optimization_config.chunk_size_mb: unknown key (line 10), ignored",
		"watch_paths[0].exclude_pattern: unknown key (line 13), ignored; did you mean exclude_patterns?",
		"archival_rules[0].shedule: unknown key (line 16), ignored; did you mean schedule?",
		"track_deletes: unknown key (line 17), ignored",
	}
	var gotS []string
	for _, k := range got {
		gotS = append(gotS, k.String())
	}
	if strings.Join(gotS, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(gotS, "\n"), strings.Join(want, "\n"))
	}
	if s := UnknownKeysSummary(got); !strings.HasPrefix(s, "s3_config.regoin, s3_config.http_transport.bogus,") {
		t.Errorf("UnknownKeysSummary = %q", s)
	}
}
