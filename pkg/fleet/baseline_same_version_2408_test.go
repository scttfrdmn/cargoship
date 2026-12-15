package fleet

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// TestBaselineStore_SaveKeepsTheConfigSavedUnderAVersion pins #2408: Save
// refused only a lower version than the one saved, so a different config of
// the same version replaced the saved one. A version names one config (#1337),
// and an agent judging the pulled config against an older one it runs let a
// replayed or unbumped config overwrite the one another process had adopted.
// The same bytes, re-signed or with other pins, are still saved, and a saved
// config that no longer verifies (a rotated key) is still replaced.
func TestBaselineStore_SaveKeepsTheConfigSavedUnderAVersion(t *testing.T) {
	privPEM, pubPEM, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	oldPEM, _, _ := GenerateConfigKeypair()
	oldPriv, _ := LoadConfigPrivateKey(oldPEM)
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	v3 := []byte("id: box\nversion: 3\n")
	v3b := []byte("id: box\nversion: 3\n# another config under version 3\n")
	s, _ := NewBaselineStore(t.TempDir())
	save := func(raw []byte, sig ConfigSignature, links map[string]string) error {
		return s.Save(Baseline{Control: control, WriterID: "w1", Version: 3, Config: raw, Signature: sig, RootLinks: links}, pub)
	}
	saved := func() []byte {
		t.Helper()
		b, err := s.Load(control, "w1", pub)
		if err != nil {
			t.Fatal(err)
		}
		return b.Config
	}

	if err := save(v3, SignBoundConfig(priv, v3, "w1", control), nil); err != nil {
		t.Fatal(err)
	}
	err := save(v3b, SignBoundConfig(priv, v3b, "w1", control), nil)
	if !errors.Is(err, ErrBaselineVersionTaken) {
		t.Fatalf("Save(another version 3) over version 3 = %v, want ErrBaselineVersionTaken", err)
	}
	for _, want := range []string{"holds a different config at version 3", configSHA(v3), configSHA(v3b), "#1337"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q doesn't name %q", err, want)
		}
	}
	if errors.Is(err, ErrBaselineSuperseded) {
		t.Errorf("the refusal %v says the saved one is newer; it is the same version", err)
	}
	if got := saved(); !bytes.Equal(got, v3) {
		t.Errorf("the saved config is %q, want version 3's first config kept", got)
	}

	// The same bytes are no change: re-signed unbound, or with a pin.
	if err := save(v3, SignConfigBytes(priv, v3), map[string]string{"/data": "/srv/data"}); err != nil {
		t.Errorf("Save(version 3's bytes, re-signed, with a pin) = %v, want it saved", err)
	}

	// Signed by a rotated key: it no longer verifies, so it doesn't block.
	s, _ = NewBaselineStore(t.TempDir())
	if err := save(v3b, SignBoundConfig(oldPriv, v3b, "w1", control), nil); err != nil {
		t.Fatal(err)
	}
	if err := save(v3, SignBoundConfig(priv, v3, "w1", control), nil); err != nil {
		t.Errorf("Save(version 3) over an unverified version 3 = %v, want it saved", err)
	}
	if got := saved(); !bytes.Equal(got, v3) {
		t.Errorf("the saved config is %q, want the verified one", got)
	}
}
