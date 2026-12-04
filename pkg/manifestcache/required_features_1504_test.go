package manifestcache

import (
	"strings"
	"testing"
	"time"
)

// TestLoadRefusesAnUnknownRequiredFeature pins #1504 for the cache: Load
// decoded the cached manifest with json.Unmarshal, past manifest.FromJSON's
// checks, so an entry a newer cargoship cached, for a manifest that requires a
// format feature this one doesn't know, was used as the previous version
// anyway. It is refused like the manifest itself, "this archive needs a newer
// cargoship", and so is a manifest from a newer major format version.
func TestLoadRefusesAnUnknownRequiredFeature(t *testing.T) {
	m := testManifest()
	m.Version = "2.3"
	m.RequiredFeatures = []string{"cargoship-test-future-layout"}
	newer := testManifest()
	newer.Version = "3.0"

	for name, tc := range map[string]struct {
		save func(*Store, Key) error
		want string
	}{
		"an unknown required feature": {func(s *Store, k Key) error { return s.Save(k, m, "test") }, "this archive needs a newer cargoship"},
		"a newer major version":       {func(s *Store, k Key) error { return s.Save(k, newer, "test") }, "upgrade cargoship"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			if err := tc.save(s, k); err != nil {
				t.Fatalf("Save: %v", err)
			}
			for form, load := range map[string]func() error{
				"Load":         func() error { _, err := s.Load(k, time.Hour); return err },
				"LoadIdentity": func() error { _, err := s.LoadIdentity(k); return err },
			} {
				err := load()
				if err == nil {
					t.Errorf("%s used a cached manifest this cargoship can't read", form)
					continue
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: error %q doesn't say %q", form, err, tc.want)
				}
			}
		})
	}
}
