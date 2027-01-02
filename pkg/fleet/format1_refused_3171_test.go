package fleet

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// format1Signature signs data as a release before v0.46.0 did: over the bytes
// alone, bound to no writer or control location, in format 0 (absent) or 1.
func format1Signature(priv ed25519.PrivateKey, data []byte, format int) ConfigSignature {
	return ConfigSignature{
		Algorithm: ConfigSigAlgorithm,
		KeyID:     ConfigKeyID(priv.Public().(ed25519.PublicKey)),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)),
		Format:    format,
	}
}

// assertFormat1Refusal checks err is the refusal of a format-1 signature,
// naming the format and the command that re-signs the config.
func assertFormat1Refusal(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "format 1")
	assert.Contains(t, err.Error(), "cargoship ghostship sign-config --config-url")
}

// TestVerifyConfigBytes_RefusesAFormat1Signature pins #3171: a format-1
// signature, over the config bytes alone, verified for any writer it was
// copied to (#1027). It is refused, in either spelling (no format, or 1),
// with the way on: re-sign the config bound to its writer.
func TestVerifyConfigBytes_RefusesAFormat1Signature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	raw := []byte("format_floor: v0.58\nid: box-1\nversion: 3\n")
	for _, format := range []int{0, 1} {
		t.Run(map[int]string{0: "no format", 1: "format 1"}[format], func(t *testing.T) {
			assertFormat1Refusal(t, VerifyConfigBytes(pub, raw, format1Signature(priv, raw, format)))
		})
	}
}

// TestPullSignedConfig_RefusesAFormat1Signature: the agent's pull refuses
// one, so it adopts nothing signed that way (#3171).
func TestPullSignedConfig_RefusesAFormat1Signature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	cp := ControlPrefix("backups", "w1")
	raw := []byte("format_floor: v0.58\nid: box-1\nversion: 3\n")
	sigBytes, err := format1Signature(priv, raw, 0).Marshal()
	require.NoError(t, err)
	api := &fakeReadAPI{objects: map[string][]byte{ConfigKey(cp): raw, ConfigSigKey(cp): sigBytes}}
	got, err := PullSignedConfig(context.Background(), api, "bucket", cp, "w1", pub)
	assertFormat1Refusal(t, err)
	assert.Nil(t, got, "no config is produced")
}

// TestBaselineStore_AFormat1BaselineDoesntVerify: a baseline a release
// before the reset saved with a format-1 signature doesn't verify, so it is
// no fallback; it still guards (ErrBaselineUnverified, #1337).
func TestBaselineStore_AFormat1BaselineDoesntVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	store, err := NewBaselineStore(t.TempDir())
	require.NoError(t, err)
	control := ControlLocation("bucket", ControlPrefix("backups", "w1"))
	raw := []byte("format_floor: v0.58\nid: box-1\nversion: 3\n")
	b := Baseline{WriterID: "w1", Control: control, Version: 3, Config: raw,
		Signature: format1Signature(priv, raw, 1), AdoptedAt: time.Now()}
	data, err := json.Marshal(b)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store.Path(control, "w1"), data, 0o600))
	_, err = store.Load(control, "w1", pub)
	require.ErrorIs(t, err, ErrBaselineUnverified)
	assertFormat1Refusal(t, err)
}

// TestWriterStatus_UnfinishedUploadCountIsAPlainValue pins #3171: every
// heartbeat the format floor lets through comes from an agent that counts its
// unfinished uploads, so the count is a plain value, written when 0 too, and
// a heartbeat without it counts none.
func TestWriterStatus_UnfinishedUploadCountIsAPlainValue(t *testing.T) {
	data, err := json.Marshal(WriterStatus{WriterID: "w1"})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"unfinished_upload_count":0`)

	var st WriterStatus
	require.NoError(t, json.Unmarshal([]byte(`{"writer_id":"w1","sources":[]}`), &st))
	data, err = json.Marshal(st)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(data), `"unfinished_upload_count":0`), "a heartbeat without it counts none: %s", data)
}

// TestScuttleWriterIAM_ACaseVariantLeavesAPolicyOfItsOwnName pins #3171: a
// scuttle of NAS1, whose user IAM finds is writer nas1's, no longer deletes a
// policy of NAS1's own name that no principal holds. Only a mint before
// v0.55.0 (#2711) left one so; a current mint deletes the policy it created
// when it finds that user, or names it for the operator to delete.
func TestScuttleWriterIAM_ACaseVariantLeavesAPolicyOfItsOwnName(t *testing.T) {
	f, _ := orphanedCaseVariant(0)
	err := ScuttleWriterIAM(context.Background(), f, "NAS1")
	var cv *CaseVariantError
	require.ErrorAs(t, err, &cv)
	assert.True(t, cv.Scuttle)
	assert.Empty(t, cv.Deleted)
	assert.NotContains(t, err.Error(), "deleted policy")
	assert.Len(t, f.policies, 1, "the scuttle deletes nothing beside another writer's user")
	user, keys, _, _ := f.identity("nas1")
	assert.Equal(t, "cargoship-writer-nas1", user, "nas1's user is kept")
	assert.Equal(t, 1, keys, "and its access key")
}
