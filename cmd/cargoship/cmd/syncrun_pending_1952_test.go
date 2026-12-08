package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRecordPending_KMS pins #1952 review M8 and G3: the record of a version
// a cycle couldn't confirm it stored says its manifest's ETag may not be the
// MD5 of its bytes when the writer's config names a KMS key, when S3
// reported SSE-KMS on a write of the cycle, or on one of the cycle that
// stored the entry, as for a bucket whose default encryption is SSE-KMS.
func TestRecordPending_KMS(t *testing.T) {
	for _, tc := range []struct {
		name               string
		kmsKeyID           string
		reported, entryKMS bool
		want               bool
	}{
		{name: "no KMS key, and none reported"},
		{name: "a KMS key in the config", kmsKeyID: "arn:aws:kms:us-west-2:111122223333:key/k", want: true},
		{name: "SSE-KMS reported on the cycle's writes", reported: true, want: true},
		{name: "SSE-KMS reported on the writes that stored the entry", entryKMS: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/share/data", writerID: "w1",
				manifestCache: store}
			p.enc.kmsKeyID = tc.kmsKeyID
			k := cacheKeyFor(p)
			require.NoError(t, store.Save(k, &manifest.Manifest{UploadID: "u1", DatasetID: "u1", VersionOrdinal: 1},
				"test", manifestcache.WithKMS(tc.entryKMS)))
			var reports kmsReports
			reports.seen.Store(tc.reported)
			key := "writers/w1/uploads/u2/manifest.json.gz"
			u := &pipeline.ManifestUnconfirmedError{Bucket: "b", Key: key,
				Sent: manifest.ObjectStamp{Key: key, Size: 3, ETag: `"0123"`}}

			note := recordPending(p, deltaSourceCache, &manifest.Manifest{UploadID: "u2", PreviousManifestID: "u1"}, u,
				&reports)
			assert.Contains(t, note, "the next cycle lists s3://b/"+key)
			pend, m, ok, err := store.LoadPending(k)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, manifestcache.Pending{Base: "u1", Sent: u.Sent, KMS: tc.want}, pend)
			assert.Equal(t, "u2", m.UploadID)
		})
	}
}

// TestRecordPending_NothingForACycleThatReadS3 pins that a cycle that read
// its manifests records nothing: the next one sees the version in S3.
func TestRecordPending_NothingForACycleThatReadS3(t *testing.T) {
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/share/data", writerID: "w1", manifestCache: store}
	key := "writers/w1/uploads/u2/manifest.json.gz"
	u := &pipeline.ManifestUnconfirmedError{Bucket: "b", Key: key, Sent: manifest.ObjectStamp{Key: key, Size: 3}}
	assert.Empty(t, recordPending(p, deltaSourceS3, &manifest.Manifest{UploadID: "u2"}, u, nil))
	_, _, ok, err := store.LoadPending(cacheKeyFor(p))
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestReportsKMS pins which responses #1952 review G3 takes for SSE-KMS:
// those of writes that report aws:kms or aws:kms:dsse.
func TestReportsKMS(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result any
		want   bool
	}{
		{name: "a PUT under aws:kms", result: &s3.PutObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms},
			want: true},
		{name: "a PUT under aws:kms:dsse", result: &s3.PutObjectOutput{
			ServerSideEncryption: types.ServerSideEncryptionAwsKmsDsse}, want: true},
		{name: "a part under aws:kms", result: &s3.UploadPartOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms},
			want: true},
		{name: "a multipart upload created under aws:kms", result: &s3.CreateMultipartUploadOutput{
			ServerSideEncryption: types.ServerSideEncryptionAwsKms}, want: true},
		{name: "a multipart upload completed under aws:kms", result: &s3.CompleteMultipartUploadOutput{
			ServerSideEncryption: types.ServerSideEncryptionAwsKms}, want: true},
		{name: "a copy under aws:kms", result: &s3.CopyObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms},
			want: true},
		{name: "a PUT under AES256", result: &s3.PutObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAes256}},
		{name: "a PUT that reports none", result: &s3.PutObjectOutput{}},
		{name: "a read of an object under aws:kms", result: &s3.GetObjectOutput{
			ServerSideEncryption: types.ServerSideEncryptionAwsKms}},
		{name: "no result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, reportsKMS(tc.result))
		})
	}
}

// TestKMSReports_Observe pins that the client observe returns reports a
// write's SSE-KMS, and that a nil client stays nil.
func TestKMSReports_Observe(t *testing.T) {
	var none kmsReports
	assert.Nil(t, none.observe(nil))
	assert.False(t, (*kmsReports)(nil).reported())

	respond := func(sse types.ServerSideEncryption) *s3.Client {
		answer := middleware.InitializeMiddlewareFunc("answer", func(context.Context, middleware.InitializeInput,
			middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			return middleware.InitializeOutput{Result: &s3.PutObjectOutput{ServerSideEncryption: sse}},
				middleware.Metadata{}, nil
		})
		return s3.New(s3.Options{Region: "us-west-2", Credentials: aws.AnonymousCredentials{},
			APIOptions: []func(*middleware.Stack) error{func(st *middleware.Stack) error {
				return st.Initialize.Add(answer, middleware.After)
			}}})
	}
	for _, tc := range []struct {
		sse  types.ServerSideEncryption
		want bool
	}{
		{sse: types.ServerSideEncryptionAes256},
		{sse: types.ServerSideEncryptionAwsKms, want: true},
	} {
		t.Run(string(tc.sse), func(t *testing.T) {
			var r kmsReports
			_, err := r.observe(respond(tc.sse)).PutObject(context.Background(), &s3.PutObjectInput{
				Bucket: aws.String("b"), Key: aws.String("k")})
			require.NoError(t, err)
			assert.Equal(t, tc.want, r.reported())
		})
	}
}
