package fleet

import (
	"reflect"
	"strings"
	"testing"
)

func TestInertWatchPathKeys(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want []InertKey
	}{
		{
			name: "all three, on the first path",
			yaml: `id: box-1
watch_paths:
  - path: /data
    include_patterns: ["*.pdf"]
    min_age: 1h
    recursive: true
  - path: /srv
    exclude_patterns: [".cache"]
`,
			want: []InertKey{
				{Path: "watch_paths[0].include_patterns", Line: 4, Key: "include_patterns", WatchPath: "/data"},
				{Path: "watch_paths[0].min_age", Line: 5, Key: "min_age", WatchPath: "/data"},
				{Path: "watch_paths[0].recursive", Line: 6, Key: "recursive", WatchPath: "/data"},
			},
		},
		{
			name: "a zero value counts: recursive false, an empty include list, min_age 0",
			yaml: `watch_paths:
  - path: /a
  - path: /b
    recursive: false
    include_patterns: []
    min_age: 0s
`,
			want: []InertKey{
				{Path: "watch_paths[1].recursive", Line: 4, Key: "recursive", WatchPath: "/b"},
				{Path: "watch_paths[1].include_patterns", Line: 5, Key: "include_patterns", WatchPath: "/b"},
				{Path: "watch_paths[1].min_age", Line: 6, Key: "min_age", WatchPath: "/b"},
			},
		},
		{
			name: "through a merge key, at the anchor's line",
			yaml: `defaults: &d
  recursive: true
watch_paths:
  - <<: *d
    path: /data
`,
			want: []InertKey{
				{Path: "watch_paths[0].recursive", Line: 2, Key: "recursive", WatchPath: "/data"},
			},
		},
		{
			name: "an aliased watch path entry",
			yaml: `x: &p
  path: /data
  min_age: 1h
watch_paths:
  - *p
`,
			want: []InertKey{
				{Path: "watch_paths[0].min_age", Line: 3, Key: "min_age", WatchPath: "/data"},
			},
		},
		{
			name: "keys that work are not reported",
			yaml: `watch_paths:
  - path: /data
    exclude_patterns: ["*.tmp"]
    storage_class: GLACIER_IR
    follow_root_symlink: true
`,
		},
		{
			name: "the same names outside watch_paths are not reported",
			yaml: `watch_paths:
  - path: /data
archival_rules:
  - name: r
    min_age: 1h
`,
		},
		{name: "no watch paths", yaml: "id: box-1\n"},
		{name: "watch_paths not a list", yaml: "watch_paths: /data\n"},
		{name: "empty document", yaml: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := InertWatchPathKeys([]byte(tt.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestInertWatchPathKeys_InvalidYAML(t *testing.T) {
	if _, err := InertWatchPathKeys([]byte("watch_paths: [\n")); err == nil {
		t.Error("no error for YAML that doesn't parse")
	}
}

func TestInertKey_String(t *testing.T) {
	tests := []struct {
		key  InertKey
		want []string
	}{
		{InertKey{Path: "watch_paths[0].include_patterns", Line: 7, Key: "include_patterns", WatchPath: "/data"},
			[]string{`watch_paths[0].include_patterns: not implemented (line 7), ignored: `,
				`every file under watch path "/data"`, "exclude_patterns works", "remove the key (#710)"}},
		{InertKey{Path: "watch_paths[0].min_age", Line: 8, Key: "min_age", WatchPath: "/data"},
			[]string{"(line 8)", `under watch path "/data" whatever their age`}},
		{InertKey{Path: "watch_paths[2].recursive", Line: 9, Key: "recursive"},
			[]string{"(line 9)", "the whole tree under the watch path"}},
	}
	for _, tt := range tests {
		got := tt.key.String()
		for _, w := range tt.want {
			if !strings.Contains(got, w) {
				t.Errorf("%q does not contain %q", got, w)
			}
		}
	}
	if got := InertKeysSummary([]InertKey{{Path: "a"}, {Path: "b"}}); got != "a, b" {
		t.Errorf("InertKeysSummary = %q", got)
	}
}
