package manifest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_Withhold pins #2465 review, N1: a read the guard
// withholds, with FailReads, fails with the error it was given and sends no
// request, as one JudgeStored refused does. It refuses no manifest, so Err
// doesn't report it, and the other objects are read. Without FailReads, as
// verify --deep reads, it changes nothing.
func TestManifestStorageGuard_Withhold(t *testing.T) {
	const prefix, id = "p", "20261216-aaaa"
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	held, other := UploadKey(prefix, id, "files/a.txt"), UploadKey(prefix, id, "files/b.txt")
	objects := map[string]storedObject{held: {sses3, recent}, other: {sses3, recent},
		UploadKey(prefix, id, ManifestFileNameGZ): {sses3, recent}}
	why := errors.New("cargoship-test 2458: the restore didn't price this read")
	get := func(g *ManifestStorageGuard, key string) error {
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
		return err
	}

	f := &gettingFakeS3{storageFakeS3: &storageFakeS3{objects: objects}}
	g := NewManifestStorageGuard(f, "b", prefix, id)
	g.FailReads()
	g.Withhold(held, why)
	assert.Equal(t, why, get(g, held), "the read fails with why it was withheld")
	assert.Zero(t, f.gets.Load(), "and sends no request")
	require.NoError(t, get(g, other), "another object is read")
	assert.EqualValues(t, 1, f.gets.Load())
	assert.NoError(t, g.Err(), "a withheld read isn't a refusal of the manifest")

	f = &gettingFakeS3{storageFakeS3: &storageFakeS3{objects: objects}}
	g = NewManifestStorageGuard(f, "b", prefix, id)
	g.Withhold(held, why)
	require.NoError(t, get(g, held), "without FailReads the read goes ahead")
	assert.EqualValues(t, 1, f.gets.Load())
}
