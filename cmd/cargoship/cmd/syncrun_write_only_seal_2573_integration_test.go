//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AWriteOnlyWriterSealsOverItsOwnPlaintextDataset pins #2573's
// review round 3, B1, on the emulator. A write-only fleet writer, whose role
// (#1561's manifestObjectsOnly, the policy `ghostship init --mint` mints) may
// read its manifests but no data, wrote its dataset under KMS key K with
// plaintext manifests, then turned on encrypt_manifest. Every HEAD of data is
// a 403 to it, and since #2569 a writer refused a version below the one it
// would seal whose data it didn't see, whatever was trusted: so cycle 2, and
// every cycle after it, was refused, where main and v0.53.0 build on it. Such
// a version is judged by the key its manifest records now, with a note. Reads
// are unchanged: a reader that may read the data reads the chain, and with a
// data object of the plaintext version really deleted, refuses the sealed
// versions over it, whatever is trusted (#2569).
func TestRunOneSync_AWriteOnlyWriterSealsOverItsOwnPlaintextDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2573 a\n", "b.txt": "cargoship-test 2573 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: key, kmsClient: e.kms}

	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "cycle 1, plaintext manifests")
	require.NotNil(t, res.Result)
	v1 := res.Result.UploadID
	require.Empty(t, encryptedVersions(t, e, p.prefix))

	p.enc.encryptManifest = true // encrypt_manifest turned on
	for i, name := range []string{"c2.txt", "c3.txt"} {
		cycle := i + 2
		touchFile(t, src, name, "cargoship-test 2573 "+name+"\n", time.Now().Add(-time.Hour))
		res, err := runOneSync(ctx, p)
		require.NoError(t, err, "cycle %d, encrypt_manifest on: a write-only writer builds on its own dataset", cycle)
		require.NotNil(t, res.Result, "cycle %d writes a version", cycle)
		if cycle == 2 {
			// The heartbeat's note says what the writer couldn't check.
			assert.Contains(t, res.ParentNote, "this writer couldn't check the data of upload "+v1)
			assert.Contains(t, res.ParentNote, "judged by the key its manifest records ("+key+")")
			assert.NotContains(t, res.ParentNote, "s3:GetObject", "a write-only writer may read no data, by design")
		}
	}
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 2, "cycles 2 and 3 are sealed")
	head := ev[0]
	if head.UploadID == ev[1].PreviousManifestID {
		head = ev[1]
	}
	require.NotEqual(t, v1, head.PreviousManifestID, "the head builds on cycle 2's version")
	url := "s3://" + e.bucket + "/" + p.prefix + "/uploads/" + head.UploadID

	// A reader that may read the data checks what the writer couldn't.
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, "the data is there, under K:\n%s", out)
	assert.Contains(t, out, "Deep verification PASS")

	// With cycle 1's data really gone, reads refuse the sealed versions over
	// it, whatever is trusted.
	from := p.prefix + "/uploads/" + v1 + "/"
	var gone []string
	for _, k := range e.keysUnder(t, p.prefix, v1) {
		if !isFinalManifestName(strings.TrimPrefix(k, from)) {
			gone = append(gone, k)
		}
	}
	require.NotEmpty(t, gone, "cycle 1 stored data")
	e.deleteKeys(t, gone...)
	trusting := []string{"--trust-manifest-key", key, "--trust-plaintext-manifest"}
	out, err = runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, trusting...)...)
	t.Log(out)
	assertUnseenRefused2569(t, out, err, v1)
	assert.NotContains(t, out, "Deep verification PASS")
	own := ownFiles2569(t, e, p.prefix, head.UploadID)
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region", testRegion},
		trusting...)...)
	t.Log(out)
	require.Error(t, err, "restore of %s, the head's own file:\n%s", own[0], out)
	assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
	assertUnseenRefused2569(t, err.Error(), err, v1)
	assertNoFiles(t, dest)
}
