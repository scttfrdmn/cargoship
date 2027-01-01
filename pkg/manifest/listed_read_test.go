package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// listedS3 is an S3 of objects by key, whose GET of a key in gets answers
// that error, and whose HEAD of a key in heads answers that one; a key with
// neither and no object answers NoSuchKey to each. A GET of a key in lengths
// reports that length.
type listedS3 struct {
	objects      map[string][]byte
	gets, heads  map[string]error
	lengths      map[string]int64
	getKeys, hds []string
}

func (s *listedS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	k := aws.ToString(in.Key)
	s.getKeys = append(s.getKeys, k)
	if err := s.gets[k]; err != nil {
		return nil, err
	}
	data, ok := s.objects[k]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	n, ok := s.lengths[k]
	if !ok {
		n = int64(len(data))
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data)), ContentLength: aws.Int64(n)}, nil
}

func (s *listedS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	s.hds = append(s.hds, k)
	if err, ok := s.heads[k]; ok {
		return nil, err
	}
	if _, ok := s.objects[k]; !ok {
		return nil, &smithy.GenericAPIError{Code: "NotFound"}
	}
	return &s3.HeadObjectOutput{}, nil
}

// gz is data gzipped.
func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// deniedKMS is a KMS that refuses every Decrypt with code.
type deniedKMS struct {
	fakeKMS
	code string
}

func (k *deniedKMS) Decrypt(context.Context, *kms.DecryptInput, ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	return nil, &smithy.GenericAPIError{Code: k.code, Message: "cargoship-test 3166 r13"}
}

// TestReadListedManifest_ReadsTheKeyListedAndSaysWhyItCouldnt pins #3166
// review round 13: a nested root's manifest is read at the key listed, a
// rooted /p/... and a pre-#1012 p//uploads/ key too, never at one rebuilt
// from a prefix; a GET's no such key is "gone" only when a HEAD says so too;
// and each failure says why (ListedFault), for the way on from it.
func TestReadListedManifest_ReadsTheKeyListedAndSaysWhyItCouldnt(t *testing.T) {
	ctx := context.Background()
	current, err := (&Manifest{Version: ManifestVersion, UploadID: "B"}).ToJSON()
	require.NoError(t, err)
	later := []byte(`{"version":"2.3","upload_id":"B","required_features":["` + FormatFeatureFloor + `","floor-v0.59"]}`)
	claims, err := (&Manifest{Version: ManifestVersion, UploadID: "B",
		Encryption: &EncryptionMetadata{Enabled: true, ManifestEncrypted: true}}).ToJSON()
	require.NoError(t, err)
	sealedKMS := &fakeKMS{}
	sealedPartial, err := (&Manifest{Version: ManifestVersion, UploadID: "B"}).EncryptedPartialBytes(ctx, sealedKMS, "k")
	require.NoError(t, err)

	const rooted = "/p/uploads/A/sub/uploads/B/"
	const legacy = "p/uploads/A/x//uploads/B/"
	denied := &smithy.GenericAPIError{Code: "AccessDenied"}
	s := &listedS3{
		objects: map[string][]byte{
			rooted + ManifestFileNameGZ:                         gz(t, later),
			legacy + ManifestFileNameGZ:                         gz(t, current),
			"q/uploads/B/" + ManifestFileName:                   current,
			"q/uploads/B/" + ManifestFileNameGZ:                 []byte("not gzip"),
			"q/uploads/C/" + ManifestFileNameGZ:                 gz(t, claims),
			"q/uploads/D/" + PartialEncryptedManifestFileNameGZ: sealedPartial,
			"q/uploads/H/" + ManifestFileNameGZ:                 gz(t, current),
		},
		gets: map[string]error{
			"q/uploads/E/" + ManifestFileNameGZ: denied,
			"q/uploads/F/" + ManifestFileNameGZ: &smithy.GenericAPIError{Code: "SlowDown"},
			"q/uploads/H/" + ManifestFileNameGZ: &types.NoSuchKey{},
		},
		heads: map[string]error{"q/uploads/I/" + ManifestFileNameGZ: denied},
	}
	read := func(key string, sealedBeside bool, k *fakeKMS) error {
		_, err := ReadListedManifest(ctx, s, k, "b", key, "B", sealedBeside)
		return err
	}
	fault := func(t *testing.T, err error) ListedFault {
		t.Helper()
		var e *ListedManifestError
		require.ErrorAs(t, err, &e)
		return e.Fault
	}

	err = read(rooted+ManifestFileNameGZ, false, nil)
	require.ErrorIs(t, err, floor.ErrNewer, "the rooted key listed is read, not p/...")
	assert.Contains(t, err.Error(), "s3://b/"+rooted+ManifestFileNameGZ)
	assert.Equal(t, floor.NewerWayOn, floor.WayOn(err))
	assert.NoError(t, read(legacy+ManifestFileNameGZ, false, nil), "the pre-#1012 key listed is read")
	assert.NoError(t, read("q/uploads/B/"+ManifestFileName, false, nil))

	for _, tc := range []struct {
		name, key    string
		sealedBeside bool
		kms          *fakeKMS
		fault        ListedFault
		text         string
	}{
		{"not gzip", "q/uploads/B/" + ManifestFileNameGZ, false, nil, ListedNotJudged, "exists but could not be read"},
		{"a downgrade", "q/uploads/C/" + ManifestFileNameGZ, false, nil, ListedNotJudged, "no encrypted manifest beside it"},
		{"denied", "q/uploads/E/" + ManifestFileNameGZ, false, nil, ListedGetDenied, "download manifest s3://b/q/uploads/E/"},
		{"throttled", "q/uploads/F/" + ManifestFileNameGZ, false, nil, ListedPassing, "SlowDown"},
		{"gone", "q/uploads/G/" + ManifestFileNameGZ, false, nil, ListedGone, "gone since the listing"},
		{"a GET's no such key the HEAD finds", "q/uploads/H/" + ManifestFileNameGZ, false, nil, ListedPassing,
			"and its HEAD that there is"},
		{"a HEAD S3 refuses", "q/uploads/I/" + ManifestFileNameGZ, false, nil, ListedGetDenied, "and refused its HEAD"},
		{"a sealed partial sealed for another upload", "q/uploads/D/" + PartialEncryptedManifestFileNameGZ, false,
			&fakeKMS{}, ListedNotJudged, "InvalidCiphertextException"},
	} {
		err := read(tc.key, tc.sealedBeside, tc.kms)
		require.Error(t, err, tc.name)
		assert.Equal(t, tc.fault, fault(t, err), "%s: %v", tc.name, err)
		assert.Contains(t, err.Error(), tc.text, tc.name)
		assert.False(t, floor.Refused(err), tc.name)
	}
	assert.NoError(t, read("q/uploads/C/"+ManifestFileNameGZ, true, nil), "a sealed one beside it isn't a downgrade")
	assert.NoError(t, read("q/uploads/D/"+PartialEncryptedManifestFileNameGZ, false, sealedKMS))

	for code, want := range map[string]ListedFault{"AccessDeniedException": ListedKMSDenied,
		"ThrottlingException": ListedPassing, "InvalidCiphertextException": ListedNotJudged,
		"DisabledException": ListedNotJudged} {
		_, err := ReadListedManifest(ctx, s, &deniedKMS{code: code}, "b", "q/uploads/D/"+PartialEncryptedManifestFileNameGZ,
			"B", false)
		assert.Equal(t, want, fault(t, err), code)
	}
	_, err = ReadListedManifest(ctx, s, nil, "b", "q/uploads/B/shard-0/c", "B", false)
	assert.Equal(t, ListedNotJudged, fault(t, err), "no manifest by its name")
	assert.True(t, errors.As(err, new(*ListedManifestError)))
	assert.NotContains(t, s.getKeys, "p/uploads/A/sub/uploads/B/"+ManifestFileNameGZ, "no key is rebuilt")
	assert.NotContains(t, s.getKeys, "p/uploads/A/x/uploads/B/"+ManifestFileNameGZ, "no key is rebuilt")
}

// TestReadListedManifest_JudgesOnlyWhatItReadsWhole pins #3166 review round
// 14, rule I: the nested look is default-deny. A manifest this release reads
// whole is judged, and one a release before v0.58.0 wrote only once it
// decoded whole, or its envelope did; a sealed one of an algorithm or an
// identity binding this release doesn't know is a later release's
// (floor.ErrNewer); anything else, of a name it reads none from, over a
// bound, or that doesn't decode whole, is not judged (ListedNotJudged), with
// no request for a name it doesn't read.
func TestReadListedManifest_JudgesOnlyWhatItReadsWhole(t *testing.T) {
	ctx := context.Background()
	current, err := (&Manifest{Version: ManifestVersion, UploadID: "B"}).ToJSON()
	require.NoError(t, err)
	later := []byte(`{"version":"2.3","upload_id":"B","required_features":["` + FormatFeatureFloor + `","floor-v0.59"]}`)
	below := []byte(`{"version":"2.2","upload_id":"B"}`)
	belowHeaderOnly := []byte(`{"version":"2.2","upload_id":"B","files":"not a list"}`)
	envelope := func(algorithm string, binding int, whole bool) []byte {
		e := map[string]any{"algorithm": algorithm, "kms_key_id": "k"}
		if whole {
			e["encrypted_dek"], e["iv"], e["encrypted_data"] = "AAAA", "AAAA", "AAAA"
		}
		if binding > 0 {
			e["binding_version"] = binding
		}
		data, err := json.Marshal(e)
		require.NoError(t, err)
		return data
	}
	const q = "q/uploads/B/"
	s := &listedS3{
		objects: map[string][]byte{
			q + "manifest.v3.json.zst":                                   []byte("a later release's"),
			q + ManifestFileNameGZ + CompactionBackupSuffix:              gz(t, current),
			"q/uploads/L/" + ManifestFileNameGZ + CompactionBackupSuffix: gz(t, later),
			q + ManifestFileName + ".bak":                                current,
			"q/uploads/O/" + ManifestFileName:                            current,
			"q/uploads/W/" + ManifestFileName:                            below,
			"q/uploads/X/" + ManifestFileName:                            belowHeaderOnly,
			"q/uploads/A/" + EncryptedManifestFileName:                   envelope("AES-256-GCM-SIV", 1, true),
			"q/uploads/V/" + EncryptedManifestFileName:                   envelope("AES-256-GCM", 2, true),
			"q/uploads/N/" + EncryptedManifestFileName:                   envelope("", 1, true),
			"q/uploads/U/" + EncryptedManifestFileName:                   envelope("AES-256-GCM", 0, true),
			"q/uploads/P/" + EncryptedManifestFileName:                   envelope("AES-256-GCM", 0, false),
			"q/uploads/Q/" + PartialEncryptedManifestFileNameGZ:          gz(t, envelope("AES-256-GCM-SIV", 1, true)),
		},
		lengths: map[string]int64{"q/uploads/O/" + ManifestFileName: MaxManifestObjectBytes + 1},
	}
	read := func(key string) error {
		_, err := ReadListedManifest(ctx, s, &fakeKMS{}, "b", key, "B", false)
		return err
	}
	notJudged := func(t *testing.T, key, text string) {
		t.Helper()
		err := read(key)
		var e *ListedManifestError
		require.ErrorAs(t, err, &e, key)
		assert.Equal(t, ListedNotJudged, e.Fault, "%s: %v", key, err)
		assert.False(t, floor.Refused(err), key)
		assert.Contains(t, err.Error(), text, key)
	}

	notJudged(t, q+"manifest.v3.json.zst", "s3://b/"+q+"manifest.v3.json.zst is named as a manifest is, but by no name "+
		"this release reads one from")
	notJudged(t, q+ManifestFileName+".bak", "by no name this release reads one from")
	assert.NotContains(t, s.getKeys, q+"manifest.v3.json.zst", "no name it doesn't read is read")
	assert.NotContains(t, s.getKeys, q+ManifestFileName+".bak", "no name it doesn't read is read")

	assert.NoError(t, read(q+ManifestFileNameGZ+CompactionBackupSuffix), "a compaction's backup is read as its manifest")
	err = read("q/uploads/L/" + ManifestFileNameGZ + CompactionBackupSuffix)
	require.ErrorIs(t, err, floor.ErrNewer, "a later release's backup is a later release's")

	notJudged(t, "q/uploads/O/"+ManifestFileName, "exceeds safety limit")

	err = read("q/uploads/W/" + ManifestFileName)
	require.ErrorIs(t, err, floor.ErrBelow, "a pre-floor manifest that decodes whole is judged")
	notJudged(t, "q/uploads/X/"+ManifestFileName, "it records no format floor, as a release before "+floor.Release+
		" wrote, but doesn't decode as a manifest whole")

	for _, key := range []string{"q/uploads/A/" + EncryptedManifestFileName, "q/uploads/V/" + EncryptedManifestFileName,
		"q/uploads/Q/" + PartialEncryptedManifestFileNameGZ} {
		err := read(key)
		require.ErrorIs(t, err, floor.ErrNewer, "%s: only a later release writes it", key)
		assert.Equal(t, floor.NewerWayOn, floor.WayOn(err), key)
		assert.Contains(t, err.Error(), "s3://b/"+key, key)
	}
	notJudged(t, "q/uploads/N/"+EncryptedManifestFileName, "none recorded")

	err = read("q/uploads/U/" + EncryptedManifestFileName)
	require.ErrorIs(t, err, floor.ErrBelow, "a whole unbound envelope is a release before v0.30.0's")
	notJudged(t, "q/uploads/P/"+EncryptedManifestFileName, "it records no identity binding, as a release before "+
		"v0.30.0 wrote, but isn't a whole envelope")
}
