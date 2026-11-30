package manifest

import (
	"errors"
	"fmt"
)

// ManifestSource is the manifest object a read used, and its form (#1039).
type ManifestSource struct {
	// Bucket and Key locate the object that was read.
	Bucket, Key string
	// Encrypted is true for the KMS-encrypted form. Its AEAD authenticates it,
	// and it is bound to its upload (CSH-SEC-004). Nothing authenticates a
	// plaintext manifest.
	Encrypted bool
}

// Form describes the manifest's form.
func (s ManifestSource) Form() string {
	if s.Encrypted {
		return "encrypted (KMS envelope, authenticated)"
	}
	return "plaintext (not authenticated)"
}

// String describes the form and the object read, for verify and info.
func (s ManifestSource) String() string {
	return fmt.Sprintf("%s, s3://%s/%s", s.Form(), s.Bucket, s.Key)
}

// ErrManifestDowngrade marks a plaintext manifest refused because it records
// manifest encryption (#1039).
var ErrManifestDowngrade = errors.New("refusing a possible downgrade to a plaintext manifest")

// manifestEncryptionClaim returns what in m says its manifest was encrypted,
// or "" when nothing does. Data encryption alone (--kms-key-id without
// --encrypt-manifest) is not a claim: that upload's manifest is plaintext.
func manifestEncryptionClaim(m *Manifest) string {
	e := m.Encryption
	switch {
	case e == nil:
		return ""
	case e.ManifestEncrypted:
		return "manifest_encrypted: true"
	case e.ManifestKMSKeyID != "":
		return "a manifest_kms_key_id"
	case e.EncryptedDEK != "":
		return "an encrypted_dek"
	case e.Algorithm != "":
		return "a manifest encryption algorithm"
	}
	return ""
}
