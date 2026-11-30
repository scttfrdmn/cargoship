package fleet

import (
	"context"
	"strings"
	"testing"
)

func TestControlPrefix(t *testing.T) {
	if got := ControlPrefix("backups", "w1"); got != "backups/fleet/w1" {
		t.Errorf("ControlPrefix = %q, want backups/fleet/w1", got)
	}
	if got := ConfigKey("backups/fleet/w1"); got != "backups/fleet/w1/config.yaml" {
		t.Errorf("ConfigKey = %q", got)
	}
	if got := ConfigSigKey("backups/fleet/w1"); got != "backups/fleet/w1/config.yaml.sig" {
		t.Errorf("ConfigSigKey = %q", got)
	}
}

// signedConfigObjects returns a fakeReadAPI serving a signed config under
// controlPrefix, plus the public key that verifies it.
func signedConfigObjects(t *testing.T, controlPrefix string, configBytes []byte) (*fakeReadAPI, []byte) {
	t.Helper()
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	sig := SignConfigBytes(priv, configBytes)
	sigBytes, _ := sig.Marshal()
	api := &fakeReadAPI{objects: map[string][]byte{
		ConfigKey(controlPrefix):    configBytes,
		ConfigSigKey(controlPrefix): sigBytes,
	}}
	return api, pubPEM
}

func TestPullSignedConfig_HappyPath(t *testing.T) {
	cp := ControlPrefix("backups", "w1")
	want := []byte("id: box-1\nversion: 3\n")
	api, pubPEM := signedConfigObjects(t, cp, want)
	pub, _ := LoadConfigPublicKey(pubPEM)

	got, err := PullSignedConfig(context.Background(), api, "bucket", cp, "w1", pub)
	if err != nil {
		t.Fatalf("PullSignedConfig: %v", err)
	}
	if string(got.Raw) != string(want) {
		t.Errorf("config bytes = %q, want %q", got.Raw, want)
	}
	if got.Bound {
		t.Error("a format-1 signature is not bound")
	}
}

// TestPullSignedConfig_Bound pins #1027: a format-2 signature verifies only for
// the writer and control location it was signed for.
func TestPullSignedConfig_Bound(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	raw := []byte("id: box-1\nversion: 3\n")
	serve := func(cp string, sig ConfigSignature) *fakeReadAPI {
		sigBytes, _ := sig.Marshal()
		return &fakeReadAPI{objects: map[string][]byte{ConfigKey(cp): raw, ConfigSigKey(cp): sigBytes}}
	}
	w1 := ControlPrefix("nas", "w1")
	w2 := ControlPrefix("nas", "w2")
	signed := SignBoundConfig(priv, raw, "w1", ControlLocation("bucket", w1))

	got, err := PullSignedConfig(context.Background(), serve(w1, signed), "bucket", w1, "w1", pub)
	if err != nil {
		t.Fatalf("PullSignedConfig: %v", err)
	}
	if !got.Bound || string(got.Raw) != string(raw) {
		t.Errorf("got bound=%v raw=%q", got.Bound, got.Raw)
	}

	for _, tc := range []struct {
		name, bucket, cp, writer string
	}{
		{"copied to another writer's prefix", "bucket", w2, "w2"},
		{"pulled by another writer from the same prefix", "bucket", w1, "w2"},
		{"copied to another bucket", "other-bucket", w1, "w1"},
		{"copied under another base", "bucket", ControlPrefix("other", "w1"), "w1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PullSignedConfig(context.Background(), serve(tc.cp, signed), tc.bucket, tc.cp, tc.writer, pub)
			if err == nil || !strings.Contains(err.Error(), "signed for writer") {
				t.Fatalf("err = %v, want a refusal naming the writer it was signed for", err)
			}
		})
	}

	// Rewriting the claimed writer in the sidecar doesn't help: the signature
	// covers the writer id.
	forged := signed
	forged.WriterID, forged.Control = "w2", ControlLocation("bucket", w2)
	if _, err := PullSignedConfig(context.Background(), serve(w2, forged), "bucket", w2, "w2", pub); err == nil {
		t.Fatal("a sidecar relabelled for another writer must not verify")
	}
	// Nor does relabelling it as format 1.
	downgraded := signed
	downgraded.Format, downgraded.WriterID, downgraded.Control = 0, "", ""
	if _, err := PullSignedConfig(context.Background(), serve(w2, downgraded), "bucket", w2, "w2", pub); err == nil {
		t.Fatal("a bound signature relabelled as format 1 must not verify")
	}
}

func TestPullSignedConfig_TamperedFails(t *testing.T) {
	cp := ControlPrefix("backups", "w1")
	api, pubPEM := signedConfigObjects(t, cp, []byte("id: box-1\n"))
	pub, _ := LoadConfigPublicKey(pubPEM)

	// Swap the config object for different bytes: signature no longer matches.
	api.objects[ConfigKey(cp)] = []byte("id: evil\nwatch_paths:\n  - path: /etc\n")

	if _, err := PullSignedConfig(context.Background(), api, "bucket", cp, "w1", pub); err == nil {
		t.Fatal("PullSignedConfig must fail on a tampered config")
	}
}

func TestPullSignedConfig_WrongKeyFails(t *testing.T) {
	cp := ControlPrefix("backups", "w1")
	api, _ := signedConfigObjects(t, cp, []byte("id: box-1\n"))
	// A different key that did not sign the config.
	_, otherPubPEM, _ := GenerateConfigKeypair()
	otherPub, _ := LoadConfigPublicKey(otherPubPEM)

	if _, err := PullSignedConfig(context.Background(), api, "bucket", cp, "w1", otherPub); err == nil {
		t.Fatal("PullSignedConfig must fail against the wrong public key")
	}
}

func TestPullSignedConfig_MissingObjectsFail(t *testing.T) {
	cp := ControlPrefix("backups", "w1")
	_, pubPEM, _ := GenerateConfigKeypair()
	pub, _ := LoadConfigPublicKey(pubPEM)

	// No config object at all.
	empty := &fakeReadAPI{objects: map[string][]byte{}}
	if _, err := PullSignedConfig(context.Background(), empty, "bucket", cp, "w1", pub); err == nil {
		t.Fatal("missing config should fail")
	}

	// Config present, signature missing.
	cfgOnly := &fakeReadAPI{objects: map[string][]byte{ConfigKey(cp): []byte("id: x\n")}}
	if _, err := PullSignedConfig(context.Background(), cfgOnly, "bucket", cp, "w1", pub); err == nil {
		t.Fatal("missing signature should fail")
	}
}
