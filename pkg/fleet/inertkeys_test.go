package fleet

import (
	"reflect"
	"strings"
	"testing"
)

func TestInertKeys(t *testing.T) {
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
		{
			name: "the legacy daemon's settings (#1462), in document order with the watch-path keys",
			yaml: `s3_config:
  bucket: b
  use_transfer_acceleration: false
  concurrency: 15
  multipart_threshold: 1
  multipart_chunk_size: 1
  http_transport: {}
optimization_config:
  enable_bbr: true
watch_paths:
  - path: /data
    min_age: 1h
max_concurrent_jobs: 8
worker_pool_size: 4
reporting_enabled: false
report_interval: 1m
`,
			want: []InertKey{
				{Path: "s3_config.use_transfer_acceleration", Line: 3, Key: "use_transfer_acceleration"},
				{Path: "s3_config.concurrency", Line: 4, Key: "concurrency"},
				{Path: "s3_config.multipart_threshold", Line: 5, Key: "multipart_threshold"},
				{Path: "s3_config.multipart_chunk_size", Line: 6, Key: "multipart_chunk_size"},
				{Path: "s3_config.http_transport", Line: 7, Key: "http_transport"},
				{Path: "optimization_config", Line: 8, Key: "optimization_config"},
				{Path: "watch_paths[0].min_age", Line: 12, Key: "min_age", WatchPath: "/data"},
				{Path: "max_concurrent_jobs", Line: 13, Key: "max_concurrent_jobs"},
				{Path: "worker_pool_size", Line: 14, Key: "worker_pool_size"},
				{Path: "reporting_enabled", Line: 15, Key: "reporting_enabled"},
				{Path: "report_interval", Line: 16, Key: "report_interval"},
			},
		},
		{
			name: "s3_config keys ghostship run reads are not reported, nor the names elsewhere",
			yaml: `s3_config:
  bucket: b
  storage_class: GLACIER_IR
  kms_key_id: k
scan_interval: 5m
archival_rules:
  - name: r
    concurrency: 3
watch_paths:
  - path: /data
`,
		},
		{
			name: "through a merge key into s3_config",
			yaml: `tuning: &t
  concurrency: 4
s3_config:
  <<: *t
  bucket: b
`,
			want: []InertKey{{Path: "s3_config.concurrency", Line: 2, Key: "concurrency"}},
		},
		{name: "no watch paths", yaml: "id: box-1\n"},
		{name: "watch_paths not a list", yaml: "watch_paths: /data\n"},
		{name: "empty document", yaml: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := InertKeys([]byte(tt.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestInertKeys_InvalidYAML(t *testing.T) {
	if _, err := InertKeys([]byte("watch_paths: [\n")); err == nil {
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
		{InertKey{Path: "s3_config.concurrency", Line: 4, Key: "concurrency"},
			[]string{"s3_config.concurrency: not implemented (line 4), ignored: ", "--shard-count",
				"only the legacy ghost-ship daemon reads it", "remove the key (#1462)"}},
		{InertKey{Path: "report_interval", Line: 30, Key: "report_interval"},
			[]string{"(line 30)", "writers/<id>/status.json every cycle", "(#1462)"}},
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
