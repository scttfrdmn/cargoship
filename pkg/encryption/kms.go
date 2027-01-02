// Package encryption provides KMS envelope encryption for CargoShip manifests (Issue #163)
package encryption

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// Binding scheme constants (CSH-SEC-004). CurrentBindingVersion is stamped into
// every newly-encrypted manifest; the app/purpose/scheme values are folded into
// the KMS EncryptionContext and GCM AAD so the ciphertext is bound to the upload
// it belongs to.
const (
	CurrentBindingVersion = 1
	bindingApplication    = "cargoship"
	bindingPurpose        = "manifest"
)

// ManifestIdentity is the archive identity an encrypted manifest is bound to.
// Scheme v1 binds the upload ID only: it is unique per upload and travels with
// the archive, so it defeats cross-upload substitution while surviving a
// legitimate copy/rename to another bucket or prefix (#335). Bucket/prefix are
// deliberately NOT bound.
type ManifestIdentity struct {
	UploadID string
}

// encryptionContext returns the KMS EncryptionContext for this identity. KMS
// enforces that the DEK can only be unwrapped with the identical context, so a
// manifest encrypted for a different upload cannot be decrypted here.
func (id ManifestIdentity) encryptionContext() map[string]string {
	return map[string]string{
		"application": bindingApplication,
		"purpose":     bindingPurpose,
		"v":           fmt.Sprintf("%d", CurrentBindingVersion),
		"upload_id":   id.UploadID,
	}
}

// aad returns the AES-GCM additional authenticated data for this identity: the
// same key/value pairs as the KMS context, serialized canonically (keys sorted,
// "k=v\n") so encrypt and decrypt produce byte-identical AAD. GCM authenticates
// but does not encrypt the AAD; a mismatch fails gcm.Open.
func (id ManifestIdentity) aad() []byte {
	ctx := id.encryptionContext()
	keys := make([]string, 0, len(ctx))
	for k := range ctx {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b []byte
	for _, k := range keys {
		b = append(b, k...)
		b = append(b, '=')
		b = append(b, ctx[k]...)
		b = append(b, '\n')
	}
	return b
}

// KMSClient defines the interface for KMS operations needed for encryption
type KMSClient interface {
	GenerateDataKey(ctx context.Context, params *kms.GenerateDataKeyInput, optFns ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error)
	Decrypt(ctx context.Context, params *kms.DecryptInput, optFns ...func(*kms.Options)) (*kms.DecryptOutput, error)
}

// KMSEncryptor handles KMS envelope encryption for manifests
type KMSEncryptor struct {
	kmsClient KMSClient
	kmsKeyID  string
}

// NewKMSEncryptor creates a new KMS encryptor
func NewKMSEncryptor(kmsClient KMSClient, kmsKeyID string) *KMSEncryptor {
	return &KMSEncryptor{
		kmsClient: kmsClient,
		kmsKeyID:  kmsKeyID,
	}
}

// EncryptedManifest represents an encrypted manifest with envelope encryption
type EncryptedManifest struct {
	// Algorithm used for encryption
	Algorithm string `json:"algorithm"`

	// KMS key ID used to encrypt the data key
	KMSKeyID string `json:"kms_key_id"`

	// Base64-encoded encrypted data encryption key (DEK)
	EncryptedDEK string `json:"encrypted_dek"`

	// Base64-encoded initialization vector (IV/nonce) for AES-GCM
	IV string `json:"iv"`

	// Base64-encoded encrypted manifest data
	EncryptedData string `json:"encrypted_data"`

	// BindingVersion is nonzero when the manifest is cryptographically bound to
	// its archive identity via KMS EncryptionContext + GCM AAD (CSH-SEC-004).
	// Absent/0 marks an unbound manifest, which a release before v0.30.0
	// wrote: it is refused (the format floor, #3166).
	BindingVersion int `json:"binding_version,omitempty"`
}

// EncryptManifest encrypts manifest JSON using KMS envelope encryption
//
// Envelope encryption flow:
// 1. Generate a data encryption key (DEK) using KMS GenerateDataKey
// 2. Encrypt the manifest JSON with the DEK using AES-256-GCM
// 3. Store the encrypted DEK (encrypted by KMS) in the output
// 4. Return encrypted manifest with metadata
func (e *KMSEncryptor) EncryptManifest(ctx context.Context, manifestJSON []byte, id ManifestIdentity) (*EncryptedManifest, error) {
	// Step 1: Generate data encryption key using KMS, bound to the archive
	// identity via EncryptionContext so the DEK can only be unwrapped for this
	// upload (CSH-SEC-004).
	generateOutput, err := e.kmsClient.GenerateDataKey(ctx, &kms.GenerateDataKeyInput{
		KeyId:             aws.String(e.kmsKeyID),
		KeySpec:           "AES_256", // 256-bit AES key
		EncryptionContext: id.encryptionContext(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to generate data key from KMS: %w", err)
	}

	// Plaintext DEK (32 bytes for AES-256)
	plaintextDEK := generateOutput.Plaintext

	// Encrypted DEK (encrypted by KMS using the CMK)
	encryptedDEK := generateOutput.CiphertextBlob

	// Step 2: Encrypt manifest JSON with AES-256-GCM using the DEK
	block, err := aes.NewCipher(plaintextDEK)
	if err != nil {
		return nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCM mode: %w", err)
	}

	// Generate random IV (nonce) for GCM
	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, fmt.Errorf("failed to generate IV: %w", err)
	}

	// Encrypt the manifest JSON. GCM provides authenticated encryption; the
	// identity AAD binds the ciphertext to this upload as a second layer beyond
	// the KMS EncryptionContext (CSH-SEC-004).
	encryptedData := gcm.Seal(nil, iv, manifestJSON, id.aad())

	// #912: record the key KMS actually used (its ARN), not the string the caller
	// passed. That is often an alias, and an alias can later be re-pointed to a
	// new key (AWS's manual-rotation procedure). Decrypt naming the alias then
	// fails with IncorrectKeyException, so every older manifest became unreadable.
	keyID := aws.ToString(generateOutput.KeyId)
	if keyID == "" {
		keyID = e.kmsKeyID
	}

	// Step 3: Return encrypted manifest with metadata
	return &EncryptedManifest{
		Algorithm:      "AES-256-GCM",
		KMSKeyID:       keyID,
		EncryptedDEK:   base64.StdEncoding.EncodeToString(encryptedDEK),
		IV:             base64.StdEncoding.EncodeToString(iv),
		EncryptedData:  base64.StdEncoding.EncodeToString(encryptedData),
		BindingVersion: CurrentBindingVersion,
	}, nil
}

// DecryptManifest decrypts an encrypted manifest using KMS envelope encryption
//
// Decryption flow:
// 1. Decrypt the data encryption key (DEK) using KMS Decrypt
// 2. Decrypt the manifest data using the DEK with AES-256-GCM
// 3. Return the plaintext manifest JSON
//
// It authenticates the manifest as sealed for expected by someone who could
// use the KMS key that unwrapped its data key, whichever key that is; see
// DecryptManifestWithKey for the key.
func (e *KMSEncryptor) DecryptManifest(ctx context.Context, encrypted *EncryptedManifest, expected ManifestIdentity) ([]byte, error) {
	plain, _, err := e.DecryptManifestWithKey(ctx, encrypted, expected)
	return plain, err
}

// shownMark is s, a field an envelope records, quoted, and cut to 32
// characters, as an error repeats what nothing authenticates.
func shownMark(s string) string {
	if r := []rune(s); len(r) > 32 {
		s = string(r[:32]) + "…"
	}
	return strconv.Quote(s)
}

// DecryptManifestWithKey is DecryptManifest, also returning the KMS key that
// unwrapped the manifest's data key, as KMS reported it: a key ARN (#2300).
//
// That is the key the envelope authenticates the manifest under, and the
// only one: anyone who may use some KMS key the reader may decrypt with can
// seal a manifest that decrypts, so a reader must judge the key, not just
// that the manifest decrypted. The envelope's own KMSKeyID is what its writer
// chose to record and is never returned as the key, except when KMS reported
// none and that ID names one key, which KMS then checked the data key
// against (Decrypt's KeyId). keyID is "" when neither says which key it was.
func (e *KMSEncryptor) DecryptManifestWithKey(ctx context.Context, encrypted *EncryptedManifest,
	expected ManifestIdentity) (plain []byte, keyID string, err error) {
	// Validate algorithm. #3166 review round 14: one this release doesn't
	// know, and an identity binding later than the one it writes, are a
	// later release's envelope, as only a later release writes one: refused
	// as a later release's (floor.Later), whose way on is to upgrade. An
	// envelope with no algorithm is none at all.
	switch {
	case encrypted.Algorithm == "":
		return nil, "", fmt.Errorf("unsupported encryption algorithm: none recorded (expected AES-256-GCM)")
	case encrypted.Algorithm != "AES-256-GCM":
		return nil, "", floor.Later(fmt.Errorf("unsupported encryption algorithm %s (this release reads AES-256-GCM)",
			shownMark(encrypted.Algorithm)))
	case encrypted.BindingVersion > CurrentBindingVersion:
		return nil, "", floor.Later(fmt.Errorf("encrypted manifest with identity binding v%d, which this release "+
			"doesn't know (it reads v%d)", encrypted.BindingVersion, CurrentBindingVersion))
	case encrypted.BindingVersion < 0:
		// #3166 review round 15: no release writes one, so it is no
		// release's before v0.30.0, and no floor refusal.
		return nil, "", fmt.Errorf("encrypted manifest with identity binding v%d, which no release writes",
			encrypted.BindingVersion)
	}

	// #3166: an unbound manifest (binding_version 0), which a release before
	// v0.30.0 wrote, is refused, as everything a release before v0.58.0 wrote
	// is (the format floor). It was decrypted with no context, so nothing
	// bound it to the upload it claims. #3166 review round 6: with a
	// manifest's way on (floor.ManifestRefusal).
	if encrypted.BindingVersion < 1 {
		return nil, "", floor.ManifestRefusal("encrypted manifest with no identity binding (binding_version 0)")
	}
	// CSH-SEC-004: a bound manifest is decrypted only under the identity the
	// caller independently expects (the upload it is fetching). A bound manifest
	// with no expected upload_id can't be verified — fail closed.
	if expected.UploadID == "" {
		return nil, "", fmt.Errorf("encrypted manifest is identity-bound (v%d) but no expected upload identity was provided", encrypted.BindingVersion)
	}
	kmsContext := expected.encryptionContext()
	aad := expected.aad()

	// Decode base64-encoded fields
	encryptedDEK, err := base64.StdEncoding.DecodeString(encrypted.EncryptedDEK)
	if err != nil {
		return nil, "", fmt.Errorf("failed to decode encrypted DEK: %w", err)
	}

	iv, err := base64.StdEncoding.DecodeString(encrypted.IV)
	if err != nil {
		return nil, "", fmt.Errorf("failed to decode IV: %w", err)
	}

	encryptedData, err := base64.StdEncoding.DecodeString(encrypted.EncryptedData)
	if err != nil {
		return nil, "", fmt.Errorf("failed to decode encrypted data: %w", err)
	}

	// Step 1: Decrypt the DEK using KMS. For a bound manifest the same
	// EncryptionContext used at encrypt time is required; KMS refuses the unwrap
	// if it doesn't match, so a substituted manifest from another upload fails.
	//
	// #912: KeyId is passed only when it names a specific key, where it is a
	// useful check. A symmetric ciphertext identifies its own key, so for an alias
	// (stored by manifests written before #912) it is omitted: the alias may point
	// at a different key now, and naming it would make KMS refuse.
	in := &kms.DecryptInput{CiphertextBlob: encryptedDEK, EncryptionContext: kmsContext}
	if isSpecificKeyID(encrypted.KMSKeyID) {
		in.KeyId = aws.String(encrypted.KMSKeyID)
	}
	decryptOutput, err := e.kmsClient.Decrypt(ctx, in)
	if err != nil {
		return nil, "", fmt.Errorf("failed to decrypt DEK using KMS: %w", err)
	}

	plaintextDEK := decryptOutput.Plaintext
	keyID = aws.ToString(decryptOutput.KeyId)
	if keyID == "" && isSpecificKeyID(encrypted.KMSKeyID) {
		keyID = encrypted.KMSKeyID // KMS checked the data key against it (KeyId)
	}

	// Step 2: Decrypt the manifest data using AES-256-GCM
	block, err := aes.NewCipher(plaintextDEK)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create GCM mode: %w", err)
	}

	// Decrypt and authenticate under the identity AAD; a mismatch fails
	// authentication here even if the DEK unwrapped.
	manifestJSON, err := gcm.Open(nil, iv, encryptedData, aad)
	if err != nil {
		return nil, "", fmt.Errorf("failed to decrypt manifest data (authentication failed): %w", err)
	}

	return manifestJSON, keyID, nil
}

// EncryptManifestBytes is a convenience function that encrypts manifest bytes
// bound to id (CSH-SEC-004).
func EncryptManifestBytes(ctx context.Context, kmsClient KMSClient, kmsKeyID string, manifestJSON []byte, id ManifestIdentity) (*EncryptedManifest, error) {
	encryptor := NewKMSEncryptor(kmsClient, kmsKeyID)
	return encryptor.EncryptManifest(ctx, manifestJSON, id)
}

// DecryptManifestBytes is a convenience function that decrypts manifest bytes.
// expected is the archive identity the caller independently knows (from the
// location it is fetching); a bound manifest is decrypted only under it
// (CSH-SEC-004).
func DecryptManifestBytes(ctx context.Context, kmsClient KMSClient, encrypted *EncryptedManifest, expected ManifestIdentity) ([]byte, error) {
	encryptor := NewKMSEncryptor(kmsClient, encrypted.KMSKeyID)
	return encryptor.DecryptManifest(ctx, encrypted, expected)
}

// DecryptManifestBytesWithKey is DecryptManifestBytes, also returning the KMS
// key that unwrapped the manifest's data key (DecryptManifestWithKey, #2300).
func DecryptManifestBytesWithKey(ctx context.Context, kmsClient KMSClient, encrypted *EncryptedManifest,
	expected ManifestIdentity) (plain []byte, keyID string, err error) {
	return NewKMSEncryptor(kmsClient, encrypted.KMSKeyID).DecryptManifestWithKey(ctx, encrypted, expected)
}

// SameKey reports whether KMS key identifiers a and b name the same key
// (#2300): the same string; or a key ARN and a key ID of the same key, as an
// SDK or an emulator may report one; or two ARNs of one multi-region key's
// replicas (its "mrk-" key ID in two regions of one account), which share
// their key material. An alias names whichever key it points at now, so it
// is the same key only as the same alias. Empty is no key.
func SameKey(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ka, oka := parseKeyID(a)
	kb, okb := parseKeyID(b)
	switch {
	case !oka || !okb || ka.id != kb.id:
		return false
	case ka.account == "" || kb.account == "":
		return true // a bare key ID, of the caller's account
	case ka.partition != kb.partition || ka.account != kb.account:
		return false
	}
	return ka.region == kb.region || strings.HasPrefix(ka.id, "mrk-")
}

// NamesOneKey reports whether id names one KMS key, by its key ARN or key
// ID, as SameKey compares them; an alias doesn't, nor does anything else.
func NamesOneKey(id string) bool {
	_, ok := parseKeyID(id)
	return ok && id != ""
}

// ResolveKey returns the KMS key keyID names (#2364). That is keyID itself
// when it names one key (NamesOneKey), with no request. For an alias it is
// the ARN of the key the alias points at now, as KMS reports it for a data
// key generated under the alias, as EncryptManifest generates one for a
// manifest of id: a writer that seals manifests under the alias is allowed
// that request, which it may not be for kms:DescribeKey. The data key is
// discarded.
func ResolveKey(ctx context.Context, c KMSClient, keyID string, id ManifestIdentity) (string, error) {
	if NamesOneKey(keyID) {
		return keyID, nil
	}
	if c == nil || keyID == "" {
		return "", fmt.Errorf("resolve KMS key %q: a KMS client and key are required", keyID)
	}
	out, err := c.GenerateDataKey(ctx, &kms.GenerateDataKeyInput{KeyId: aws.String(keyID), KeySpec: "AES_256",
		EncryptionContext: id.encryptionContext()})
	if err != nil {
		return "", fmt.Errorf("resolve KMS key %s: %w", keyID, err)
	}
	clear(out.Plaintext)
	resolved := aws.ToString(out.KeyId)
	if !NamesOneKey(resolved) {
		return "", fmt.Errorf("resolve KMS key %s: KMS didn't report which key it names", keyID)
	}
	return resolved, nil
}

// keyName is a KMS key ID, and for a key ARN, where the key is.
type keyName struct {
	partition, region, account, id string
}

// parseKeyID splits a key ARN (arn:PARTITION:kms:REGION:ACCOUNT:key/ID) or a
// bare key ID; ok is false for an alias or anything else.
func parseKeyID(s string) (keyName, bool) {
	if !strings.HasPrefix(s, "arn:") {
		if strings.ContainsAny(s, ":/") {
			return keyName{}, false
		}
		return keyName{id: s}, true
	}
	parts := strings.SplitN(s, ":", 6)
	if len(parts) != 6 || parts[2] != "kms" || parts[1] == "" || parts[4] == "" {
		return keyName{}, false
	}
	id, ok := strings.CutPrefix(parts[5], "key/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return keyName{}, false
	}
	return keyName{partition: parts[1], region: parts[3], account: parts[4], id: id}, true
}

// isSpecificKeyID reports whether id names one KMS key (a key ARN or key ID)
// rather than an alias, which can be re-pointed. Empty is not specific.
func isSpecificKeyID(id string) bool {
	if id == "" || strings.HasPrefix(id, "alias/") || strings.Contains(id, ":alias/") {
		return false
	}
	return true
}
