package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadFileSettings_2708RefusesARegionThatIsntText pins #2708, 4: a
// number or a boolean as aws.region is no region's name on any store, and
// was read as the text "12", which every command sent on, to
// s3.12.amazonaws.com. It is refused, as a file that can't be parsed is. A
// quoted one is text, which the commands judge (IsRegionName in
// pkg/aws/config).
func TestLoadFileSettings_2708RefusesARegionThatIsntText(t *testing.T) {
	for _, tc := range []struct {
		value, want string // want "" is read
	}{
		{"12", "aws.region takes a region's name, such as us-east-1, not the number 12"},
		{"1.5", "not the number 1.5"},
		{"true", "not the boolean true"},
		{"!!int 7", "not the number 7"},
		{`"12"`, ""},
		{"us-east-1", ""},
		{"garage", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(path, []byte(floored("aws:\n  region: "+tc.value+"\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := LoadFileSettings(path)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if want := strings.Trim(tc.value, `"`); s.Region != want {
					t.Errorf("Region = %q, want %q", s.Region, want)
				}
				return
			}
			if err == nil {
				t.Fatalf("read as %q", s.Region)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "line 2") {
				t.Errorf("err = %v, want it to say %q and the line", err, tc.want)
			}
		})
	}
}
