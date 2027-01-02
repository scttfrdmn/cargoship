package fleet

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
)

// ConfigSigAlgorithm is the only signature algorithm the fleet config trust path
// supports (#614): detached ed25519.
const ConfigSigAlgorithm = "ed25519"

// ConfigSigFormatBound is the only config signature format (ConfigSignature.Format)
// an agent accepts (#1027, #3171): it signs the writer id, the control location the
// agent pulls the config from, and the config bytes. Format 1, or no format, signed
// the config bytes alone, so it verified for any writer it was copied to; it is
// refused.
const ConfigSigFormatBound = 2

// boundDomain separates format-2 messages from any other use of the key.
const boundDomain = "cargoship fleet config signature v2\n"

// ConfigSignature is the detached signature sidecar for a fleet config object. It is
// stored alongside the config (a `.sig` file locally, or a control-prefix object in
// S3) and carries the algorithm and the signing key's id so a mismatched key is caught
// before the (still cryptographically sound) verify.
//
// It also records the writer id and control location it is bound to. Those fields
// only explain a mismatch: an agent verifies against its own writer id and control
// location, never against these.
type ConfigSignature struct {
	Algorithm string `json:"algorithm"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"` // base64 (std) of the raw ed25519 signature

	Format   int    `json:"format,omitempty"`    // ConfigSigFormatBound; any other is refused
	WriterID string `json:"writer_id,omitempty"` // the writer it was signed for
	Control  string `json:"control,omitempty"`   // s3://bucket/<base>/fleet/<id>
}

// ControlLocation is the s3:// URL of a writer's control prefix, as a format-2
// signature binds it.
func ControlLocation(bucket, controlPrefix string) string {
	return "s3://" + bucket + "/" + controlPrefix
}

// GenerateConfigKeypair generates an ed25519 signing keypair, PEM-encoded (PKCS#8
// private, PKIX public). The operator keeps the private key; only the public key is
// baked into an agent at deploy.
func GenerateConfigKeypair() (privPEM, pubPEM []byte, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal private key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal public key: %w", err)
	}
	privPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	pubPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	return privPEM, pubPEM, nil
}

// LoadConfigPrivateKey parses a PEM PKCS#8 ed25519 private key.
func LoadConfigPrivateKey(privPEM []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(privPEM)
	if blk == nil {
		return nil, errors.New("no PEM block in private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	ed, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("not an ed25519 private key (%T)", k)
	}
	return ed, nil
}

// LoadConfigPublicKey parses a PEM PKIX ed25519 public key.
func LoadConfigPublicKey(pubPEM []byte) (ed25519.PublicKey, error) {
	blk, _ := pem.Decode(pubPEM)
	if blk == nil {
		return nil, errors.New("no PEM block in public key")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	ed, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an ed25519 public key (%T)", k)
	}
	return ed, nil
}

// ConfigKeyID is a short, stable identifier for a public key (first 8 bytes of its
// SHA-256, hex). Used to detect a config signed by the wrong key before verifying.
func ConfigKeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(sum[:8])
}

// SignBoundConfig produces a format-2 signature over the config bytes, bound to
// writerID and control (ControlLocation of the prefix the agent pulls from), so
// the config verifies only for that writer at that location (#1027).
func SignBoundConfig(priv ed25519.PrivateKey, data []byte, writerID, control string) ConfigSignature {
	sig := ed25519.Sign(priv, boundMessage(writerID, control, data))
	return ConfigSignature{
		Algorithm: ConfigSigAlgorithm,
		KeyID:     ConfigKeyID(priv.Public().(ed25519.PublicKey)),
		Signature: base64.StdEncoding.EncodeToString(sig),
		Format:    ConfigSigFormatBound,
		WriterID:  writerID,
		Control:   control,
	}
}

// boundMessage is what a format-2 signature signs: the domain, then the writer
// id, the control location and the config, each length-prefixed so no two
// inputs encode alike.
func boundMessage(writerID, control string, data []byte) []byte {
	var b bytes.Buffer
	b.WriteString(boundDomain)
	for _, field := range [][]byte{[]byte(writerID), []byte(control), data} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		b.Write(n[:])
		b.Write(field)
	}
	return b.Bytes()
}

// VerifyConfig is how an agent checks the config it pulled (#1027): s must be a
// format-2 signature that verifies against pub, bound to this agent's writerID and
// control location. It fails closed: an unsupported algorithm or format, a format-1
// signature (#3171), a key-id mismatch, a signature bound elsewhere, or a bad
// signature all return an error.
func VerifyConfig(pub ed25519.PublicKey, data []byte, s ConfigSignature, writerID, control string) error {
	if err := s.CheckFormat(); err != nil {
		return err
	}
	sig, err := decodeSignature(pub, s)
	if err != nil {
		return err
	}
	if s.WriterID != writerID || s.Control != control {
		return fmt.Errorf("config was signed for writer %q at %s, not writer %q at %s; "+
			"a config signed for another writer or location is refused", s.WriterID, s.Control, writerID, control)
	}
	if !ed25519.Verify(pub, boundMessage(writerID, control, data), sig) {
		return errors.New("signature verification failed")
	}
	return nil
}

// CheckFormat refuses s unless it is in the format an agent accepts,
// ConfigSigFormatBound. A format-1 signature, or one with no format, is refused
// with the way on: re-sign the config bound to its writer (#3171).
func (s ConfigSignature) CheckFormat() error {
	switch s.Format {
	case ConfigSigFormatBound:
		return nil
	case 0, 1:
		return errors.New("config signature is format 1, the old format, bound to no writer or control prefix, " +
			"so it would verify for any writer it was copied to; it is refused (#3171). Re-sign the config with " +
			"`cargoship ghostship sign-config --config-url s3://BUCKET/BASE`")
	}
	return fmt.Errorf("unsupported config signature format %d (this cargoship reads format %d); upgrade it",
		s.Format, ConfigSigFormatBound)
}

// VerifyConfigBytes checks a detached signature over data against pub, for a
// local inspection such as `ghostship validate-config`. The signature is checked
// against the writer and location it names, which this does not judge; an agent
// uses VerifyConfig. It fails closed as VerifyConfig does.
func VerifyConfigBytes(pub ed25519.PublicKey, data []byte, s ConfigSignature) error {
	return VerifyConfig(pub, data, s, s.WriterID, s.Control)
}

// decodeSignature checks s's algorithm and key id against pub and returns the
// raw signature.
func decodeSignature(pub ed25519.PublicKey, s ConfigSignature) ([]byte, error) {
	if s.Algorithm != ConfigSigAlgorithm {
		return nil, fmt.Errorf("unsupported signature algorithm %q (want %q)", s.Algorithm, ConfigSigAlgorithm)
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil {
		return nil, fmt.Errorf("decode signature: %w", err)
	}
	if want := ConfigKeyID(pub); s.KeyID != "" && s.KeyID != want {
		return nil, fmt.Errorf("signature key id %s does not match the trusted public key %s", s.KeyID, want)
	}
	return sig, nil
}

// Marshal renders the signature sidecar as indented JSON.
func (s ConfigSignature) Marshal() ([]byte, error) {
	return json.MarshalIndent(s, "", "  ")
}

// ParseConfigSignature parses a signature sidecar.
func ParseConfigSignature(b []byte) (ConfigSignature, error) {
	var s ConfigSignature
	if err := json.Unmarshal(b, &s); err != nil {
		return ConfigSignature{}, fmt.Errorf("parse config signature: %w", err)
	}
	return s, nil
}
