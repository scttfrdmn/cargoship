package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_ClaimOverComparesKeysNotSpellings pins #2727.
// claimOver judges a plaintext version over an encrypted one, when none of
// the data below it is seen under a KMS key, by the key the encrypted
// version records its data under: what was given to --kms-key-id, a key ARN,
// a bare key ID or an alias. It compared that with the key a HEAD of the
// plaintext manifest reports as strings, and S3 reports a key ARN. So a
// version recording a bare key ID, stored under that key, was refused as
// stored under another key when written since v0.52.0, and noted as one when
// written before. It compares keys now (encryption.SameKey), and a writer
// compares its own alias by the key it resolved it to (WriterKeys), with no
// request. A reader makes no request to resolve an alias here, so one that
// records an alias is judged as before.
func TestManifestStorageGuard_ClaimOverComparesKeysNotSpellings(t *testing.T) {
	const alias = "alias/dataset"
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := "arn:aws:kms:us-west-2:111122223333:key/two"
	recent := kmsManifestsSince.Add(time.Hour)
	fresh := plaintextOverEncryptedSince.Add(time.Hour)
	before := plaintextOverEncryptedSince.Add(-time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	writeOnly := map[string]error{chunkOf("v1"): denied, chunkOf("v2"): denied}
	const overNote = "whose manifest is encrypted. It was written on"

	tests := []struct {
		name       string
		claim      string    // what v1 and v2 record, as --kms-key-id was given
		written    time.Time // when S3 stored v2's manifest
		reader     bool      // CheckHead of a deletion-only v2, v1's data gone; else a write-only CheckChain
		writerKeys []string
		trustKeys  []string
		refused    bool   // v2 is refused as stored under another key than v1 records
		note       string // a note holds it; "" for none
	}{
		{name: "a bare key ID, written since v0.52.0", claim: "one", written: fresh},
		{name: "a bare key ID, written before v0.52.0", claim: "one", written: before},
		{name: "a bare key ID, written since v0.52.0, read", claim: "one", written: fresh, reader: true},
		{name: "a bare key ID, written before v0.52.0, read", claim: "one", written: before, reader: true},
		{name: "a writer given the bare key ID", claim: "one", written: fresh, writerKeys: []string{"one"}},
		{name: "the key's ARN, as before", claim: k1.KMSKeyID, written: fresh},
		{name: "another key's bare ID is still refused", claim: "two", written: fresh, refused: true},
		{name: "another key's bare ID, written before v0.52.0, is still noted", claim: "two", written: before,
			note: overNote},

		// An alias: a writer resolved its own with the request it seals
		// under it with (encryption.ResolveKey), and gives the key first.
		{name: "a writer's own alias, resolved to the key", claim: alias, written: fresh,
			writerKeys: []string{k1.KMSKeyID, alias}},
		{name: "a writer's own alias, resolved to the key, written before v0.52.0", claim: alias, written: before,
			writerKeys: []string{k1.KMSKeyID, alias}},
		{name: "a writer's own alias, which names another key now", claim: alias, written: fresh,
			writerKeys: []string{k2, alias}, trustKeys: []string{k1.KMSKeyID}, refused: true},
		{name: "a writer's own alias it couldn't resolve, as before", claim: alias, written: fresh,
			writerKeys: []string{alias}, trustKeys: []string{k1.KMSKeyID}, refused: true},
		{name: "a writer's own alias after two keys, as before", claim: alias, written: fresh,
			writerKeys: []string{k1.KMSKeyID, k2, alias}, refused: true},
		{name: "a writer given another alias, as before", claim: alias, written: fresh,
			writerKeys: []string{k1.KMSKeyID, "alias/other"}, refused: true},
		{name: "an alias, read: as before", claim: alias, written: fresh, reader: true, refused: true},
		{name: "an alias, read, written before v0.52.0: as before", claim: alias, written: before, reader: true,
			note: overNote},
		{name: "an alias, write-only with no keys: as before", claim: alias, written: before, note: overNote},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v2 := chainVersion{id: "v2", manifest: at(k1, tc.written), data: data(k1), claim: tc.claim}
			if tc.reader {
				v2.data = nil // a deletion-only version, which names no data of its own
			}
			f, chain := buildChain([]chainVersion{v2,
				{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1), claim: tc.claim}})
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain)
			if len(tc.writerKeys) > 0 {
				g.WriterKeys(tc.writerKeys)
			}
			if len(tc.trustKeys) > 0 {
				g.TrustKeys(tc.trustKeys)
			}
			check := func() error { return g.CheckChain(context.Background()) }
			if tc.reader {
				// v1's data is gone, so none below v2 is seen under a KMS
				// key.
				delete(f.objects, chunkOf("v1"))
				check = func() error { return g.CheckHead(context.Background()) }
			} else {
				f.headErr = writeOnly
			}
			err := check()
			notes := strings.Join(g.Notes(), "\n")
			if tc.refused {
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, err, &ue, notes)
				assert.Equal(t, "v2", ue.UploadID)
				assert.True(t, ue.Claimed)
				assert.Equal(t, "v1", ue.Over)
				return
			}
			require.NoError(t, err, notes)
			if tc.note == "" {
				assert.NotContains(t, notes, overNote)
				return
			}
			assert.Contains(t, notes, tc.note)
		})
	}
}
