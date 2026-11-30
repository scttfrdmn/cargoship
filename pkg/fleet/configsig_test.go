package fleet

import (
	"strings"
	"testing"
)

func TestConfigSign_VerifyRoundTrip(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	priv, err := LoadConfigPrivateKey(privPEM)
	if err != nil {
		t.Fatalf("load private: %v", err)
	}
	pub, err := LoadConfigPublicKey(pubPEM)
	if err != nil {
		t.Fatalf("load public: %v", err)
	}

	data := []byte("id: box-1\nversion: 7\n")
	sig := SignConfigBytes(priv, data)
	if sig.Algorithm != ConfigSigAlgorithm {
		t.Errorf("algorithm = %q", sig.Algorithm)
	}
	if sig.KeyID != ConfigKeyID(pub) {
		t.Errorf("key id mismatch: sig %s vs pub %s", sig.KeyID, ConfigKeyID(pub))
	}
	if err := VerifyConfigBytes(pub, data, sig); err != nil {
		t.Errorf("verify of good signature failed: %v", err)
	}
}

func TestConfigVerify_TamperedBytesFail(t *testing.T) {
	privPEM, pubPEM, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)

	sig := SignConfigBytes(priv, []byte("watch_paths:\n  - path: /data\n"))
	if err := VerifyConfigBytes(pub, []byte("watch_paths:\n  - path: /etc\n"), sig); err == nil {
		t.Fatal("verify should fail on tampered bytes")
	}
}

func TestConfigVerify_WrongKeyFails(t *testing.T) {
	priv1PEM, _, _ := GenerateConfigKeypair()
	_, pub2PEM, _ := GenerateConfigKeypair()
	priv1, _ := LoadConfigPrivateKey(priv1PEM)
	pub2, _ := LoadConfigPublicKey(pub2PEM)

	data := []byte("id: box-1\n")
	sig := SignConfigBytes(priv1, data)
	err := VerifyConfigBytes(pub2, data, sig)
	if err == nil {
		t.Fatal("verify should fail against the wrong public key")
	}
	// The key-id guard catches it before the crypto check.
	if !strings.Contains(err.Error(), "key id") {
		t.Errorf("expected a key-id mismatch error, got: %v", err)
	}
}

func TestConfigVerify_UnsupportedAlgorithm(t *testing.T) {
	_, pubPEM, _ := GenerateConfigKeypair()
	pub, _ := LoadConfigPublicKey(pubPEM)
	err := VerifyConfigBytes(pub, []byte("x"), ConfigSignature{Algorithm: "rsa", Signature: "AAAA"})
	if err == nil || !strings.Contains(err.Error(), "unsupported signature algorithm") {
		t.Errorf("want unsupported-algorithm error, got: %v", err)
	}
}

func TestConfigSignature_JSONRoundTrip(t *testing.T) {
	privPEM, _, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	sig := SignConfigBytes(priv, []byte("data"))
	b, err := sig.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := ParseConfigSignature(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got != sig {
		t.Errorf("round-trip mismatch: %+v vs %+v", got, sig)
	}
}

func TestLoadKeys_RejectNonPEMAndWrongType(t *testing.T) {
	if _, err := LoadConfigPublicKey([]byte("not pem")); err == nil {
		t.Error("expected error for non-PEM public key")
	}
	if _, err := LoadConfigPrivateKey([]byte("not pem")); err == nil {
		t.Error("expected error for non-PEM private key")
	}
	// A public key fed to the private-key loader must be rejected.
	_, pubPEM, _ := GenerateConfigKeypair()
	if _, err := LoadConfigPrivateKey(pubPEM); err == nil {
		t.Error("expected error loading a public key as a private key")
	}
}

// TestBoundConfigSignature pins #1027's format 2: the writer id and control
// location are inside the signed message, so a field can't move between them.
func TestBoundConfigSignature(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	data := []byte("id: box\n")

	sig := SignBoundConfig(priv, data, "ab", "s3://b/c")
	if !sig.Bound() || sig.WriterID != "ab" || sig.Control != "s3://b/c" {
		t.Fatalf("sig = %+v", sig)
	}
	if bound, err := VerifyConfig(pub, data, sig, "ab", "s3://b/c"); err != nil || !bound {
		t.Fatalf("VerifyConfig = %v, %v", bound, err)
	}
	if err := VerifyConfigBytes(pub, data, sig); err != nil {
		t.Errorf("VerifyConfigBytes on a bound signature: %v", err)
	}
	// Splitting the same characters differently between the fields.
	moved := sig
	moved.WriterID, moved.Control = "a", "bs3://b/c"
	if _, err := VerifyConfig(pub, data, moved, "a", "bs3://b/c"); err == nil {
		t.Error("a signature must not verify with its fields re-split")
	}
	if _, err := VerifyConfig(pub, []byte("id: evil\n"), sig, "ab", "s3://b/c"); err == nil {
		t.Error("a bound signature must still cover the config bytes")
	}
	// A format-1 signature over the bound message's bytes isn't a bound one.
	if bound, err := VerifyConfig(pub, data, SignConfigBytes(priv, data), "ab", "s3://b/c"); err != nil || bound {
		t.Errorf("format 1: bound=%v err=%v, want unbound and valid", bound, err)
	}

	future := sig
	future.Format = 3
	if _, err := VerifyConfig(pub, data, future, "ab", "s3://b/c"); err == nil || !strings.Contains(err.Error(), "format 3") {
		t.Errorf("unknown format: err = %v", err)
	}

	// The sidecar round-trips its binding.
	out, err := sig.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseConfigSignature(out)
	if err != nil || back != sig {
		t.Errorf("round trip = %+v, %v; want %+v", back, err, sig)
	}
	// An old sidecar has no format and stays format 1.
	old, err := ParseConfigSignature([]byte(`{"algorithm":"ed25519","key_id":"k","signature":"AAAA"}`))
	if err != nil || old.Bound() {
		t.Errorf("old sidecar = %+v, %v", old, err)
	}
}
