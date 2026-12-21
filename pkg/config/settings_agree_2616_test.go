package config

import "testing"

// TestReadFileSettings_UploadHistoryBoolean pins #2618:
// cost_control.upload_history_location is a boolean or a path, and a boolean
// spelled any way the boolean keys take (True, TRUE, yes, on) was read as the
// relative path "True". It is read as a boolean now; false turns the history
// off. A quoted value is a path, as before.
func TestReadFileSettings_UploadHistoryBoolean(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"true", "true"},
		{"True", "true"},
		{"TRUE", "true"},
		{"yes", "true"},
		{"on", "true"},
		{"!!bool true", "true"},
		{"false", ""},
		{"False", ""},
		{"no", ""},
		{"off", ""},
		{"1", "1"},
		{"/var/lib/cargoship/history.json", "/var/lib/cargoship/history.json"},
		{"~/history.json", "~/history.json"},
		{`"True"`, "True"},
		{`"yes"`, "yes"},
		{"!!str on", "on"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, "cost_control:\n  upload_history_location: "+tc.value+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if s.UploadHistory != tc.want {
				t.Fatalf("upload_history_location: %s read as %q, want %q", tc.value, s.UploadHistory, tc.want)
			}
		})
	}
}

// TestManager_ReadsAsTheCommands pins #2616: LoadConfig, which config --show
// and --validate used, decoded the file its own way. It refused the YAML 1.1
// booleans the commands read and enforce (require_encryption: yes) and a
// magika.batch_size the detector defaults, and passed a magika.timeout of 0s
// that every command refuses (CheckConfigFile).
func TestManager_ReadsAsTheCommands(t *testing.T) {
	for _, tc := range []struct {
		name, text    string
		refused       bool
		require, sse  bool
		checkRefusing bool // CheckConfigFile refuses it too
	}{
		{"require_encryption: yes", "security:\n  require_encryption: yes\n", false, true, true, false},
		{"require_encryption: on, sse_encryption: off", "security:\n  require_encryption: on\nstorage:\n  sse_encryption: off\n",
			false, true, false, false},
		{"sse_encryption: n", "storage:\n  sse_encryption: n\n", false, false, false, false},
		{"magika enabled, batch_size 0", "magika:\n  enabled: true\n  batch_size: 0\n", false, false, true, false},
		{"magika timeout 0s", "magika:\n  timeout: 0s\n", true, false, true, true},
		{"magika enabled, timeout -1s", "magika:\n  enabled: true\n  timeout: -1s\n", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			m := NewManager()
			err := m.LoadConfig(p)
			if (err != nil) != tc.refused {
				t.Fatalf("LoadConfig = %v, want refused %t", err, tc.refused)
			}
			if (CheckConfigFile(p) != nil) != tc.checkRefusing {
				t.Fatalf("CheckConfigFile = %v, want refused %t", CheckConfigFile(p), tc.checkRefusing)
			}
			if tc.refused {
				return
			}
			c := m.GetConfig()
			if c.Security.RequireEncryption != tc.require || c.Storage.SSEEncryption != tc.sse {
				t.Fatalf("read require_encryption %t, sse_encryption %t; want %t, %t",
					c.Security.RequireEncryption, c.Storage.SSEEncryption, tc.require, tc.sse)
			}
		})
	}
}
