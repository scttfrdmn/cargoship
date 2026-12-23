package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// head2654 answers a HEAD with out, or err, and records the key asked for.
type head2654 struct {
	out   *s3.HeadObjectOutput
	err   error
	asked *string
}

func (h head2654) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	*h.asked = aws.ToString(in.Key)
	return h.out, h.err
}

// TestRepairStoredUnder pins how balance --repair --execute stores the
// repair of a chain the guard let through with no flag (#2654): as its
// content records only when that is how its manifest object, which the
// guard judged against its data, is stored, and otherwise as that object
// is stored. A guard that judged no chain finds no data, so the manifest
// object is the evidence here; the emulator test drives the data's. The
// #2840 review: a HEAD that failed is the run's error, one that shows no
// object a refusal (1); an object S3 reports no encryption for is refused
// (2); and one stored as aws:kms:dsse, or with a Bucket Key, is stored so
// (4), as is one under SSE-KMS naming no key, with its algorithm and S3's
// default key (round 2, 2), not the key the content records. #2841, (2):
// and of a manifest whose content records no key, which was stored as the
// bucket stores objects by default, whatever its evidence showed.
func TestRepairStoredUnder(t *testing.T) {
	const (
		recorded = "arn:aws:kms:us-east-1:111122223333:key/recorded"
		other    = "arn:aws:kms:us-east-1:111122223333:key/other"
		at       = "p/uploads/u1/manifest.json.gz"
	)
	stored := func(alg types.ServerSideEncryption, key string, bucketKey bool) *s3.HeadObjectOutput {
		out := &s3.HeadObjectOutput{ETag: aws.String(`"e1"`), ServerSideEncryption: alg}
		if key != "" {
			out.SSEKMSKeyId = aws.String(key)
		}
		if bucketKey {
			out.BucketKeyEnabled = aws.Bool(true)
		}
		return out
	}
	kms := func(key string) *s3.HeadObjectOutput { return stored(types.ServerSideEncryptionAwsKms, key, false) }
	keyed := func(enc *manifest.EncryptionMetadata) *manifest.Manifest {
		return &manifest.Manifest{UploadID: "u1", Encryption: enc}
	}
	records := keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded})
	for _, tc := range []struct {
		name    string
		m       *manifest.Manifest
		head    head2654
		want    *manifest.StoredSSE
		asks    bool
		wantErr string
		unread  bool   // the error is the run's (*balanceChainUnread), not a refusal
		warns   string // what the warning says, when there is one
	}{
		// #2841, (2): as a manifest that records a key, and as before when
		// nothing shows how it is stored. The #2847 review: never refused,
		// as v0.54.0 never refused it, and said when stored as before.
		{name: "the content records no key, stored under a key", m: keyed(nil), head: head2654{out: kms(other)},
			asks: true, want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: other}},
		{name: "the content records no data key, stored under a key", m: keyed(&manifest.EncryptionMetadata{Enabled: true}),
			head: head2654{out: kms(other)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: other}},
		{name: "the content records no key, stored under SSE-KMS naming no key", m: keyed(nil),
			head: head2654{out: kms("")}, asks: true, want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms}},
		{name: "the content records no key, stored with SSE-S3", m: keyed(nil),
			head: head2654{out: stored(types.ServerSideEncryptionAes256, "", false)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}},
		{name: "the content records no key, stored with no encryption reported", m: keyed(nil),
			head: head2654{out: stored("", "", false)}, asks: true,
			warns: "S3 reports no encryption for its manifest s3://b/" + at},
		{name: "the content records no key, stored again since the read", m: keyed(nil),
			head: head2654{out: &s3.HeadObjectOutput{ETag: aws.String(`"e2"`), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
				SSEKMSKeyId: aws.String(other)}}, asks: true,
			warns: "its manifest s3://b/" + at + " was stored again since balance read it"},
		{name: "the content records no key, a HEAD that fails", m: keyed(nil), head: head2654{err: errors.New("throttled")},
			asks: true, warns: "a HEAD of its manifest s3://b/" + at + " failed: throttled"},
		{name: "the content records no key, a HEAD S3 refuses", m: keyed(nil),
			head: head2654{err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}}, asks: true,
			warns: "a HEAD of its manifest s3://b/" + at + " failed"},
		{name: "a sealed manifest", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded, ManifestEncrypted: true})},
		{name: "stored under the key it records", m: records, head: head2654{out: kms(recorded)}, asks: true},
		{name: "stored under another key", m: records,
			head: head2654{out: stored(types.ServerSideEncryptionAwsKms, other, true)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: other, BucketKey: true}},
		{name: "stored under the key it records, with a Bucket Key", m: records,
			head: head2654{out: stored(types.ServerSideEncryptionAwsKms, recorded, true)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: recorded, BucketKey: true}},
		{name: "stored dual-layer under the key it records", m: records,
			head: head2654{out: stored(types.ServerSideEncryptionAwsKmsDsse, recorded, false)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKmsDsse, KMSKeyID: recorded}},
		{name: "stored under SSE-KMS naming no key", m: records, head: head2654{out: kms("")}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms}},
		{name: "stored dual-layer naming no key", m: records,
			head: head2654{out: stored(types.ServerSideEncryptionAwsKmsDsse, "", false)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKmsDsse}},
		{name: "stored with SSE-S3", m: records,
			head: head2654{out: stored(types.ServerSideEncryptionAes256, "", false)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}},
		{name: "stored with no encryption reported", m: records, head: head2654{out: stored("", "", false)}, asks: true,
			wantErr: "S3 reports no encryption for s3://b/" + at},
		{name: "stored again since the read", m: records,
			head: head2654{out: &s3.HeadObjectOutput{ETag: aws.String(`"e2"`), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
				SSEKMSKeyId: aws.String(other)}}, asks: true, wantErr: "stored its manifest s3://b/" + at + " again"},
		{name: "a HEAD that fails", m: records, head: head2654{err: errors.New("throttled")}, asks: true,
			wantErr: "to tell how that is stored, failed: throttled", unread: true},
		{name: "a HEAD S3 refuses", m: records,
			head: head2654{err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}}, asks: true,
			wantErr: "to tell how that is stored, failed", unread: true},
		{name: "a HEAD that finds nothing", m: records, head: head2654{err: &types.NotFound{}}, asks: true,
			wantErr: "reading how s3://b/" + at + " is stored failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			tc.head.asked = &asked
			g := manifest.NewManifestStorageGuard(nil, "b", "p", "u1")
			src := manifest.ManifestSource{Bucket: "b", Key: at, ETag: `"e1"`}
			var warned strings.Builder
			got, err := repairStoredUnder(context.Background(), &warned, g, tc.head, "b", tc.m, src)
			if tc.warns != "" {
				assert.Equal(t, 1, strings.Count(warned.String(), "Warning: "), "one warning:\n%s", warned.String())
				assert.Contains(t, warned.String(), "Warning: balance --repair stores the repair of u1 as the bucket "+
					"stores objects by default, as before v0.55.0: its manifest records no KMS key for its data")
				assert.Contains(t, warned.String(), tc.warns)
			} else {
				assert.Empty(t, warned.String(), "no warning")
			}
			if tc.asks {
				assert.Equal(t, at, asked, "with no data found under a key, the manifest object is the evidence")
			} else {
				assert.Empty(t, asked, "nothing to judge, so no HEAD")
			}
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Nil(t, got)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Contains(t, err.Error(), "so nothing was changed")
				var unread *balanceChainUnread
				assert.Equal(t, tc.unread, errors.As(err, &unread), "%v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
