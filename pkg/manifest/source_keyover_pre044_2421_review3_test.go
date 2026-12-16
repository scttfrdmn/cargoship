package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_APlaintextVersionBeforeV044IsJudgedByTheKeyItRecords
// pins #2421's review 3, item 1. Before v0.44.0 an upload --incremental
// --kms-key-id K without --encrypt-manifest, over an --encrypt-manifest
// version, stored its data under K and recorded K, but stored its plaintext
// manifest under the bucket's default encryption. keyOver judged the key the
// encrypted version below is sealed under against that default: in a bucket
// whose default is a KMS key D (or aws/s3, which S3 reports by its ARN), a
// dataset under K alone was refused as a move from K to D, by every read and
// by the commands that read only manifests, with K trusted too; and a real
// move from K to K2 named D, so trusting K and K2 didn't pass. A manifest
// written before v0.44.0, as S3 dates it, is now judged by the key it
// records. S3's LastModified can't be set back, so a version stored since
// keeps being judged by how its manifest is stored, and the encrypted one
// below stored again under another key is still refused, as is one below a
// manifest of that age under SSE-S3, which no KMS key judged before (the
// review's nit 2).
func TestManifestStorageGuard_APlaintextVersionBeforeV044IsJudgedByTheKeyItRecords(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine-two"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	since44 := kmsManifestsSince.Add(24 * time.Hour) // before v0.52.0
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption, when time.Time) *storedObject { o := at(e, when); return &o }
	sealed := func(id string, e ObjectEncryption, d *storedObject) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(e, now), data: d, claim: e.KMSKeyID}
	}
	// v2 as that incremental stored it: its manifest under def, written
	// when, its data under key, recording claim.
	plain := func(def ObjectEncryption, when time.Time, key ObjectEncryption, claim string) chainVersion {
		return chainVersion{id: "v2", manifest: at(def, when), data: data(key, when), claim: claim}
	}
	// S3 reports the AWS managed key's ARN, which looks like any other.
	for _, def := range []ObjectEncryption{
		{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/bucket-default"},
		{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-managed-s3"},
	} {
		for _, tc := range []struct {
			name  string
			chain []chainVersion
			read  string
			trust []string
			// refused is the encrypted version refused, "" for none, sealed
			// under from; to is the key the plaintext version over it, v2,
			// is judged by.
			refused  string
			from, to string
			// note is in a read's notes when nothing is refused.
			note string
		}{
			{name: "the same key throughout, a plaintext HEAD",
				chain: []chainVersion{plain(def, pre44, k, k.KMSKeyID), sealed("v1", k, data(k, now))},
				read:  chunkOf("v1"), note: "before v0.44.0"},
			{name: "the same key throughout, below an encrypted HEAD",
				chain: []chainVersion{sealed("v3", k, data(k, now)), plain(def, pre44, k, k.KMSKeyID),
					sealed("v1", k, data(k, now))},
				read: chunkOf("v1")},
			{name: "a move from K to K2, both trusted",
				chain: []chainVersion{plain(def, pre44, k2, k2.KMSKeyID), sealed("v1", k, data(k, now))},
				read:  chunkOf("v1"), trust: []string{k.KMSKeyID, k2.KMSKeyID}, note: "trusted on request"},
			{name: "a move from K to K2, only K2 trusted",
				chain: []chainVersion{plain(def, pre44, k2, k2.KMSKeyID), sealed("v1", k, data(k, now))},
				read:  chunkOf("v1"), trust: []string{k2.KMSKeyID}, refused: "v1", from: k.KMSKeyID, to: k2.KMSKeyID},
			{name: "v1 stored again under another key, naming no data",
				chain: []chainVersion{plain(def, pre44, k, k.KMSKeyID), sealed("v1", other, nil)},
				read:  chunkOf("v2"), trust: []string{k.KMSKeyID}, refused: "v1", from: other.KMSKeyID, to: k.KMSKeyID},
			{name: "v1 stored again under another key, below an encrypted HEAD",
				chain: []chainVersion{sealed("v3", k, data(k, now)), plain(def, pre44, k, k.KMSKeyID),
					sealed("v1", other, nil)},
				read: chunkOf("v2"), trust: []string{k.KMSKeyID}, refused: "v1", from: other.KMSKeyID, to: k.KMSKeyID},
			// A recorded alias: TestManifestStorageGuard_APre044VersionThatRecordsAnAliasIsRefusedUntilTheKeyBelowIsTrusted.
		} {
			t.Run(def.KMSKeyID+"/"+tc.name, func(t *testing.T) {
				checkPre044(t, tc.chain, tc.read, tc.trust, tc.refused, tc.from, tc.to, def.KMSKeyID, tc.note)
			})
		}

		// Since v0.44.0 CargoShip stores such a manifest under its data key:
		// what one records doesn't vouch for one stored otherwise. A read
		// refuses it against its data (#1560), and the commands that read
		// only manifests as a change of key to the key it is stored under.
		t.Run(def.KMSKeyID+"/one written since v0.44.0 is judged by how its manifest is stored", func(t *testing.T) {
			ctx := context.Background()
			chain := []chainVersion{plain(def, since44, k, k.KMSKeyID), sealed("v1", k, data(k, now))}
			f, c := buildChain(chain)
			require.Error(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).TrustKeys([]string{k.KMSKeyID}).CheckHead(ctx))
			f, c = buildChain(chain)
			_, err := CheckManifestKeys(ctx, f, c, []string{k.KMSKeyID})
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), "--trust-manifest-key "+k.KMSKeyID+" --trust-manifest-key "+def.KMSKeyID)
			assert.NotContains(t, err.Error(), "records its data under")
		})
	}

	// Nit 2: a manifest of that age under SSE-S3, its data under K, was
	// judged by no key at all, so v1 stored again under another key, naming
	// no data, passed with the v0.44.0 note, and its files dropped out.
	for _, tc := range []struct {
		name     string
		chain    []chainVersion
		read     string
		refused  string
		from, to string
	}{
		{name: "under SSE-S3, v1 stored again under another key",
			chain: []chainVersion{plain(sses3, pre44, k, k.KMSKeyID), sealed("v1", other, nil)},
			read:  chunkOf("v2"), refused: "v1", from: other.KMSKeyID, to: k.KMSKeyID},
		{name: "under SSE-S3, below an encrypted HEAD, v1 stored again under another key",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain(sses3, pre44, k, k.KMSKeyID),
				sealed("v1", other, nil)},
			read: chunkOf("v2"), refused: "v1", from: other.KMSKeyID, to: k.KMSKeyID},
		{name: "under SSE-S3, the same key",
			chain: []chainVersion{plain(sses3, pre44, k, k.KMSKeyID), sealed("v1", k, data(k, now))},
			read:  chunkOf("v1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPre044(t, tc.chain, tc.read, []string{k.KMSKeyID}, tc.refused, tc.from, tc.to, "", "before v0.44.0")
		})
	}
}

// checkPre044 runs chain through each judge of it (runPre044Judges), with
// trust: each refuses encrypted upload refused as a change of key from from
// to to, naming neither the bucket's default key def; or, with refused "",
// each passes, a read with note among its notes.
func checkPre044(t *testing.T, chain []chainVersion, read string, trust []string, refused, from, to, def, note string) {
	t.Helper()
	check := func(t *testing.T, what string, err error, notes []string, wantNote string) {
		t.Helper()
		joined := strings.Join(notes, "\n")
		if refused == "" {
			require.NoError(t, err, what)
			if wantNote != "" {
				assert.Contains(t, joined, wantNote, what)
			}
			if len(trust) > 1 {
				assert.Contains(t, joined, "trusted on request (--trust-manifest-key ", what)
			}
			return
		}
		require.Error(t, err, what)
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, what)
		msg := err.Error()
		for _, s := range []string{"upload " + refused + "'s encrypted manifest", "upload v2, which builds on it",
			"--trust-manifest-key " + from + " --trust-manifest-key " + to, "a change of key is trusted only when both keys are"} {
			assert.Contains(t, msg, s, what)
		}
		if def != "" && def != to {
			assert.NotContains(t, msg, def, what+": the bucket's default key is no key of the dataset")
		}
		if def != to {
			assert.Contains(t, msg, "records its data under "+to, what)
			assert.Contains(t, msg, "before v0.44.0", what)
		}
	}

	for _, r := range runPre044Judges(t, chain, read, trust) {
		check(t, r.what, r.err, r.notes, r.note(note))
	}
}

// pre044Judged is one judge's verdict on a chain: its error and notes.
type pre044Judged struct {
	what  string
	err   error
	notes []string
	// meta says it is a command that reads only manifests: it notes what a
	// read notes of the key a version records, not of its data.
	meta bool
}

// note is the note r is expected to have, of a read's note.
func (r pre044Judged) note(note string) string {
	if r.meta {
		return ""
	}
	return note
}

// runPre044Judges runs chain through each judge of it, with trust: CheckHead,
// a restore's read of read (the guard's error, when the read is refused), and
// the metadata readers' CheckManifestKeys and CheckListedManifestKeys.
func runPre044Judges(t *testing.T, chain []chainVersion, read string, trust []string) []pre044Judged {
	t.Helper()
	ctx := context.Background()
	var runs []pre044Judged

	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).TrustKeys(trust)
	runs = append(runs, pre044Judged{what: "verify", err: g.CheckHead(ctx), notes: g.Notes()})

	f, c = buildChain(chain)
	g = NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).TrustKeys(trust).FailReads()
	_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(read)})
	if err != nil && g.Err() != nil {
		err = g.Err()
	}
	runs = append(runs, pre044Judged{what: "restore", err: err, notes: g.Notes()})

	f, c = buildChain(chain)
	notes, err := CheckManifestKeys(ctx, f, c, trust)
	runs = append(runs, pre044Judged{what: "dvc export", err: err, notes: notes, meta: true})

	// The dataset commands judge what each listed manifest records.
	f, c = buildChain(chain)
	manifests := make([]*Manifest, 0, len(chain))
	srcs := map[string]ManifestSource{}
	for i, v := range chain {
		m := &Manifest{UploadID: v.id, Prefix: "p"}
		if i+1 < len(chain) {
			m.PreviousManifestID = chain[i+1].id
		}
		if v.claim != "" {
			m.Encryption = &EncryptionMetadata{DataKMSKeyID: v.claim}
		}
		manifests = append(manifests, m)
		srcs[v.id] = c.versions[c.index[v.id]].src
	}
	notes, err = CheckListedManifestKeys(ctx, f, manifests, srcs, trust)
	return append(runs, pre044Judged{what: "dataset list", err: err, notes: notes, meta: true})
}

// TestCheckManifestKeys_AHEADThatFailsIsNoKeyToTrust pins #2421's review 3,
// item 5. When the metadata readers' HEAD of a plaintext manifest over an
// encrypted one failed, the error said it couldn't check that manifest
// against how its data is stored, which they never read, and dvc export
// told the user to pass --trust-manifest-key, which can't clear it. It now
// says which manifest it couldn't judge against which key, and that no key
// trusted gets past it.
func TestCheckManifestKeys_AHEADThatFailsIsNoKeyToTrust(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	d := storedObject{k, now}
	chain := []chainVersion{{id: "v2", manifest: storedObject{k, now}, data: &d, claim: k.KMSKeyID},
		{id: "v1", encrypted: true, manifest: storedObject{k, now}, data: &d, claim: k.KMSKeyID}}
	f, c := buildChain(chain)
	f.headErr = map[string]error{UploadKey("p", "v2", ManifestFileNameGZ): errors.New("SlowDown: reduce your request rate")}

	_, err := CheckManifestKeys(context.Background(), f, c, []string{k.KMSKeyID})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrManifestUnchecked)
	assert.NotErrorIs(t, err, ErrManifestKeyNotTrusted)
	msg := err.Error()
	for _, s := range []string{"upload v2's plaintext manifest", "upload v1", k.KMSKeyID, "HEAD s3://b/",
		"no --trust-manifest-key"} {
		assert.Contains(t, msg, s)
	}
	assert.NotContains(t, msg, "how its data is stored", "these commands read no data")
}

// TestManifestKeyError_TheKeylessRefusalKeepsAFullVersionEncrypted pins
// #2421's review 3, item 6: the keyless refusal offered a bare sync --force,
// which over a plaintext HEAD writes a plaintext full version. It names the
// dataset's key and --encrypt-manifest, as the upgrading notes do.
func TestManifestKeyError_TheKeylessRefusalKeepsAFullVersionEncrypted(t *testing.T) {
	k := "arn:aws:kms:us-west-2:111122223333:key/mine"
	e := &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.encrypted.json.gz", Key: k,
		Want: "arn:aws:kms:us-west-2:111122223333:key/bucket-default", Over: "v2", Keyless: true}
	assert.Contains(t, e.Error(), "A full version (sync --force --kms-key-id "+k+" --encrypt-manifest) builds on neither")
}
