package pipeline

import (
	"strings"
	"testing"
)

func TestWriterPrefix(t *testing.T) {
	tests := []struct {
		name, base, id, want string
	}{
		{"empty id is legacy passthrough", "backups/data", "", "backups/data"},
		{"empty id and empty base", "", "", ""},
		{"folds under base", "backups/data", "lab-nas-1", "backups/data/writers/lab-nas-1"},
		{"empty base yields bare segment", "", "lab-nas-1", "writers/lab-nas-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := WriterPrefix(tt.base, tt.id); got != tt.want {
				t.Errorf("WriterPrefix(%q,%q)=%q, want %q", tt.base, tt.id, got, tt.want)
			}
		})
	}
	// Composes with the uploads/<id> layout: a single fold produces the #520 key.
	if got := WriterPrefix("p", "w1") + "/uploads/u1"; got != "p/writers/w1/uploads/u1" {
		t.Errorf("composed key = %q, want p/writers/w1/uploads/u1", got)
	}
}

func TestSanitizeWriterID(t *testing.T) {
	valid := []string{"lab-nas-1", "w-a3f9c2d1", "home_server", "Synology.Photos", "A.b-c_9", ".hidden", strings.Repeat("x", 63)}
	for _, v := range valid {
		if got, err := SanitizeWriterID(v); err != nil || got != v {
			t.Errorf("SanitizeWriterID(%q)=%q,%v; want it accepted unchanged", v, got, err)
		}
	}
	invalid := []string{"", "a/b", `a\b`, "..", "a..b", "has space", "tab\there", "ctrl\x01", strings.Repeat("x", 64)}
	for _, v := range invalid {
		if _, err := SanitizeWriterID(v); err == nil {
			t.Errorf("SanitizeWriterID(%q) should have errored", v)
		}
	}
}

// TestSanitizeWriterID_Reserved pins #1424: fleet and writers name the
// control and data segments of a fleet's layout, so a writer with one of
// them as its id has a data prefix that can hold other writers' control
// prefixes. Case matters to S3, so Fleet is a different key and allowed.
func TestSanitizeWriterID_Reserved(t *testing.T) {
	for _, id := range []string{"fleet", "writers"} {
		_, err := SanitizeWriterID(id)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("SanitizeWriterID(%q) = %v, want a reserved-id error", id, err)
		}
	}
	for _, id := range []string{"Fleet", "fleet-1", "my-writers"} {
		if _, err := SanitizeWriterID(id); err != nil {
			t.Errorf("SanitizeWriterID(%q) = %v, want it accepted", id, err)
		}
	}
}

// TestSanitizeWriterID_AllowList pins #1028. "." folded to the writers/ prefix
// itself (path.Join), so its policy granted every writer and a scuttle purge
// would delete every writer. "*" and "?" are IAM wildcards in the policy's
// resource, and the rest have meaning in IAM policy variables, shells or URLs.
func TestSanitizeWriterID_AllowList(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want string // substring of the error
	}{
		{".", "dots"},
		{"...", "dots"},
		{"*", "A-Z"},
		{"w*", "A-Z"},
		{"?", "A-Z"},
		{"w?1", "A-Z"},
		{"${aws:username}", "A-Z"},
		{"{a}", "A-Z"},
		{"a$b", "A-Z"},
		{"a@b", "A-Z"},
		{"a:b", "A-Z"},
		{"a+b", "A-Z"},
		{"a=b", "A-Z"},
		{"a,b", "A-Z"},
		{"a~b", "A-Z"},
		{"a%2Fb", "A-Z"},
		{"a#b", "A-Z"},
		{"a[0]", "A-Z"},
		{"naïve", "A-Z"},
		{"ｗ1", "A-Z"}, // fullwidth
	} {
		t.Run(tc.id, func(t *testing.T) {
			_, err := SanitizeWriterID(tc.id)
			if err == nil {
				t.Fatalf("SanitizeWriterID(%q) accepted; want it refused", tc.id)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("SanitizeWriterID(%q) = %v; want an error mentioning %q", tc.id, err, tc.want)
			}
			// Every entry point refuses it: the flag, and the environment.
			if _, err := ResolveWriterID(tc.id, true); err == nil {
				t.Errorf("ResolveWriterID(%q) accepted it", tc.id)
			}
		})
	}
	// A derived id always passes.
	if _, err := SanitizeWriterID(DeriveWriterID()); err != nil {
		t.Errorf("DeriveWriterID() = %q is refused: %v", DeriveWriterID(), err)
	}
}

func TestDeriveWriterID(t *testing.T) {
	a, b := DeriveWriterID(), DeriveWriterID()
	if a != b {
		t.Errorf("DeriveWriterID not deterministic: %q vs %q", a, b)
	}
	if !strings.HasPrefix(a, "w-") || len(a) != len("w-")+8 {
		t.Errorf("DeriveWriterID shape = %q, want w-<8hex>", a)
	}
	if got, err := SanitizeWriterID(a); err != nil || got != a {
		t.Errorf("derived id %q must pass SanitizeWriterID: %v", a, err)
	}
}

func TestResolveWriterID(t *testing.T) {
	// Empty flag + no env => legacy "" (no isolation segment).
	t.Setenv(writerIDEnvVar, "")
	if got, err := ResolveWriterID("", false); err != nil || got != "" {
		t.Errorf("empty => %q,%v; want \"\",nil", got, err)
	}
	// Explicit flag value.
	if got, err := ResolveWriterID("lab-nas-1", true); err != nil || got != "lab-nas-1" {
		t.Errorf("flag => %q,%v; want lab-nas-1", got, err)
	}
	// Env fallback when the flag isn't given.
	t.Setenv(writerIDEnvVar, "env-writer")
	if got, err := ResolveWriterID("", false); err != nil || got != "env-writer" {
		t.Errorf("env => %q,%v; want env-writer", got, err)
	}
	// Flag beats env.
	if got, _ := ResolveWriterID("flag-writer", true); got != "flag-writer" {
		t.Errorf("flag should beat env, got %q", got)
	}
	// #2890: a flag given as "" while the env is set is an error naming
	// both, not the env's id (nor, silently, the single-writer layout).
	if got, err := ResolveWriterID("", true); err == nil || !strings.Contains(err.Error(), `--writer-id ""`) ||
		!strings.Contains(err.Error(), `CARGOSHIP_WRITER_ID is set to "env-writer"`) {
		t.Errorf("--writer-id \"\" with the env set => %q,%v; want an error naming both", got, err)
	}
	// "auto" derives the opaque id.
	if got, err := ResolveWriterID("auto", true); err != nil || got != DeriveWriterID() {
		t.Errorf("auto => %q,%v; want derived id", got, err)
	}
	t.Setenv(writerIDEnvVar, "auto")
	if got, err := ResolveWriterID("", false); err != nil || got != DeriveWriterID() {
		t.Errorf("env auto => %q,%v; want derived id", got, err)
	}
	// With the env unset, a flag given as "" is the single-writer layout.
	t.Setenv(writerIDEnvVar, "")
	if got, err := ResolveWriterID("", true); err != nil || got != "" {
		t.Errorf("--writer-id \"\" with the env unset => %q,%v; want \"\",nil", got, err)
	}
	// Invalid explicit id is an error (never silently rewritten).
	if _, err := ResolveWriterID("bad/id", true); err == nil {
		t.Error("invalid id should error")
	}
}
