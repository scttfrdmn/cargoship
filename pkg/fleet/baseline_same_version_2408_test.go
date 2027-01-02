package fleet

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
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
	for _, want := range []string{"holds a different config at version 3", "this config sha256 " + ConfigDigest(v3b) + "; saved baseline sha256 " + ConfigDigest(v3), "#1337"} {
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

	// The same bytes are no change: re-signed bound, or with a pin.
	if err := save(v3, SignBoundConfig(priv, v3, "w1", control), map[string]string{"/data": "/srv/data"}); err != nil {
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

// TestBaselineStore_SaveReplacesAFormat1Baseline: a baseline saved with a
// format-1 signature, as an agent before the reset saved one, no longer
// verifies (#3171), so a save replaces it, as it replaces one signed by a
// rotated key. The #2408 review's refusal of an unbound save over a bound
// baseline is gone with format 1: nothing unbound is adopted.
func TestBaselineStore_SaveReplacesAFormat1Baseline(t *testing.T) {
	privPEM, pubPEM, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	oldPEM, _, _ := GenerateConfigKeypair()
	oldPriv, _ := LoadConfigPrivateKey(oldPEM)
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	raw := func(version int) []byte { return fmt.Appendf(nil, "id: box\nversion: %d\n", version) }
	bound := func(key ed25519.PrivateKey, version int) ConfigSignature {
		return SignBoundConfig(key, raw(version), "w1", control)
	}
	unbound := func(key ed25519.PrivateKey, version int) ConfigSignature {
		return format1Signature(key, raw(version), 0)
	}
	var s *BaselineStore
	save := func(version int, sig ConfigSignature) error {
		return s.Save(Baseline{Control: control, WriterID: "w1", Version: version, Config: raw(version), Signature: sig}, pub)
	}
	saved := func(t *testing.T) *Baseline {
		t.Helper()
		b, err := s.Load(control, "w1", pub)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("over a format-1 baseline", func(t *testing.T) {
		s, _ = NewBaselineStore(t.TempDir())
		for _, step := range []struct {
			version int
			sig     ConfigSignature
		}{{3, unbound(priv, 3)}, {4, unbound(priv, 4)}, {4, bound(priv, 4)}} {
			if err := save(step.version, step.sig); err != nil {
				t.Errorf("Save(version %d, format %d) = %v, want it saved", step.version, step.sig.Format, err)
			}
		}
		if b := saved(t); b.Version != 4 || b.Signature.Format != ConfigSigFormatBound {
			t.Errorf("the saved baseline is version %d, format %d; want version 4, bound", b.Version, b.Signature.Format)
		}
	})

	t.Run("over a rotated key's bound baseline", func(t *testing.T) {
		s, _ = NewBaselineStore(t.TempDir())
		if err := save(3, bound(oldPriv, 3)); err != nil {
			t.Fatal(err)
		}
		if err := save(3, bound(priv, 3)); err != nil {
			t.Errorf("Save(version 3) over an unverified version 3 = %v, want it saved", err)
		}
	})
}
