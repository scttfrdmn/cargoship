package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestBaselineStore(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	raw := []byte("id: box\nversion: 4\n")
	b := Baseline{Control: control, WriterID: "w1", Version: 4, Config: raw,
		Signature: SignBoundConfig(priv, raw, "w1", control), AdoptedAt: time.Now().UTC()}

	dir := filepath.Join(t.TempDir(), "state")
	s, err := NewBaselineStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.Load(control, "w1", pub); !errors.Is(err, ErrNoBaseline) {
		t.Fatalf("empty store: err = %v, want ErrNoBaseline", err)
	}
	if err := s.Save(b, pub); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(control, "w1", pub)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Version != 4 || string(got.Config) != string(raw) || got.Signature.Format != ConfigSigFormatBound {
		t.Errorf("loaded %+v", got)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.Path(control, "w1"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("baseline mode = %v, want it private to the agent", fi.Mode().Perm())
		}
	}

	// Each writer and control location has its own baseline.
	if _, err := s.Load(control, "w2", pub); !errors.Is(err, ErrNoBaseline) {
		t.Errorf("another writer: err = %v, want ErrNoBaseline", err)
	}
	if _, err := s.Load(ControlLocation("bucket", ControlPrefix("other", "w1")), "w1", pub); !errors.Is(err, ErrNoBaseline) {
		t.Errorf("another control location: err = %v, want ErrNoBaseline", err)
	}

	// A baseline that no longer verifies (a rotated signing key) is
	// ErrBaselineUnverified, returned with the baseline: it still records what
	// the writer adopted (#1337).
	_, otherPEM, _ := GenerateConfigKeypair()
	other, _ := LoadConfigPublicKey(otherPEM)
	got, err = s.Load(control, "w1", other)
	if !errors.Is(err, ErrBaselineUnverified) || errors.Is(err, ErrNoBaseline) {
		t.Errorf("rotated key: err = %v, want ErrBaselineUnverified", err)
	}
	if got == nil || got.Version != 4 || string(got.Config) != string(raw) || got.Signature.Format != ConfigSigFormatBound {
		t.Errorf("rotated key: loaded %+v, want the saved baseline", got)
	}

	// A damaged file records nothing: an error, with no baseline.
	if err := os.WriteFile(s.Path(control, "w1"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(control, "w1", pub)
	if err == nil || !strings.Contains(err.Error(), "parse") || errors.Is(err, ErrBaselineUnverified) || got != nil {
		t.Errorf("damaged file: %+v, err = %v, want only a parse error", got, err)
	}
}

func TestBaselineStore_RefusesAFileForAnotherWriter(t *testing.T) {
	privPEM, pubPEM, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	s, _ := NewBaselineStore(t.TempDir())
	c1 := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	c2 := ControlLocation("bucket", ControlPrefix("nas", "w2"))
	raw := []byte("id: box\n")
	if err := s.Save(Baseline{Control: c2, WriterID: "w2", Config: raw, Signature: SignBoundConfig(priv, raw, "w2", c2)}, pub); err != nil {
		t.Fatal(err)
	}
	// w2's file placed where w1's belongs.
	if err := os.Rename(s.Path(c2, "w2"), s.Path(c1, "w1")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(c1, "w1", pub)
	if err == nil || !strings.Contains(err.Error(), `writer "w2"`) || errors.Is(err, ErrBaselineUnverified) || got != nil {
		t.Errorf("%+v, err = %v, want only a refusal naming the other writer", got, err)
	}
}

func TestDefaultBaselineDir(t *testing.T) {
	d, err := DefaultBaselineDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(filepath.ToSlash(d), "/.cargoship/fleet-baseline") {
		t.Errorf("DefaultBaselineDir = %q, want it under ~/.cargoship", d)
	}
}
