//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
)

// TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheControlPrefix pins a
// review finding on #1610. `scuttle w1 --purge-data s3://B/nas` deleted all of
// nas/fleet/w1/, writer w1's control prefix. A fleet whose base is
// nas/fleet/w1, which ValidateBase refuses since #1610 but which an older
// layout can hold, keeps its chunks and manifests there, and they went too.
// The control prefix holds only the writer's config and its signature, so the
// purge deletes those two keys from it, and names what it left.
func TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheControlPrefix(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: scuttle calls IAM too
	ctx := context.Background()
	purged := []string{
		"nas/writers/w1/uploads/u1/manifest.json",
		"nas/writers/w1/status.json",
		"nas/fleet/w1/config.yaml",
		"nas/fleet/w1/config.yaml.sig",
	}
	kept := []string{
		"nas/fleet/w1/writers/inner/uploads/u2/shard-00/chunk-0000.tar.zst", // the nested fleet's data
		"nas/fleet/w1/writers/inner/status.json",
		"nas/fleet/w1/fleet/inner/config.yaml", // and its config
		"nas/writers/w10/status.json",          // another writer of the fleet
		"nas/fleet/w10/config.yaml",
	}
	for _, key := range append(append([]string{}, purged...), kept...) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader("x")})
		require.NoError(t, err)
	}

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)

	exists := func(key string) bool {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		return err == nil
	}
	for _, key := range purged {
		if exists(key) {
			t.Errorf("the purge left writer w1's %s", key)
		}
	}
	for _, key := range kept {
		if !exists(key) {
			t.Errorf("the purge deleted %s, which isn't writer w1's", key)
		}
	}
	if !strings.Contains(out, "nas/fleet/w1/writers/inner/status.json") {
		t.Errorf("the purge doesn't name what it left under w1's control prefix:\n%s", out)
	}
}

// putPurgeTestKeys puts a one-byte object at each of keys.
func putPurgeTestKeys(t *testing.T, e *uploadEmulator, keys ...string) {
	t.Helper()
	for _, key := range keys {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader("x")})
		require.NoError(t, err)
	}
}

// purgeTestKeyExists reports whether key is in the emulator's bucket.
func purgeTestKeyExists(e *uploadEmulator, key string) bool {
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	return err == nil
}

// TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheDataPrefix pins a review
// finding on #1662, the data-prefix twin of the one above. `scuttle w1
// --purge-data s3://B/nas` deleted all of nas/writers/w1/. A fleet whose base
// is nas/writers/w1, which ValidateBase refuses since #1424 but which an older
// layout can hold, keeps its writers' data under nas/writers/w1/writers/ and
// their configs under nas/writers/w1/fleet/, and they went too. The purge
// leaves those two, and names what it left.
func TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheDataPrefix(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: scuttle calls IAM too
	purged := []string{
		"nas/writers/w1/uploads/u1/manifest.json",
		"nas/writers/w1/uploads/u1/shard-00/chunk-0000.tar.zst",
		"nas/writers/w1/status.json",
		"nas/fleet/w1/config.yaml",
	}
	kept := []string{
		"nas/writers/w1/writers/inner/uploads/u2/shard-00/chunk-0000.tar.zst", // the nested fleet's data
		"nas/writers/w1/writers/inner/status.json",
		"nas/writers/w1/fleet/inner/config.yaml", // and its config
		"nas/writers/w10/status.json",            // another writer of the fleet
	}
	putPurgeTestKeys(t, e, purged...)
	putPurgeTestKeys(t, e, kept...)

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	for _, key := range purged {
		if purgeTestKeyExists(e, key) {
			t.Errorf("the purge left writer w1's %s", key)
		}
	}
	for _, key := range kept {
		if !purgeTestKeyExists(e, key) {
			t.Errorf("the purge deleted %s, which isn't writer w1's", key)
		}
	}
	if !strings.Contains(out, "nas/writers/w1/writers/inner/status.json") || !strings.Contains(out, "nas/writers/w1/fleet/inner/config.yaml") {
		t.Errorf("the purge doesn't name what it left under w1's data prefix:\n%s", out)
	}
	if !strings.Contains(out, "Purged 4 object(s)") {
		t.Errorf("the purge doesn't count what it deleted:\n%s", out)
	}
}

// TestPurgeS3Keys_DoesNotListTheControlPrefix pins a review finding on #1662:
// purgeS3Keys listed every object under the control prefix to delete two
// keys, so a fleet nested there, with all its chunks, was listed in full. It
// now finds and deletes the two keys, then lists a few objects to name what
// is left.
func TestPurgeS3Keys_DoesNotListTheControlPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	const sample = 11 // the most it lists to name what is left: 10, and one to tell there are more
	_, control, keys := fleetPurgeTargets("nas", "w1")
	putPurgeTestKeys(t, e, keys...)
	var nested []string
	for i := range 30 {
		nested = append(nested, fmt.Sprintf("nas/fleet/w1/writers/inner/uploads/u%02d/manifest.json", i))
	}
	putPurgeTestKeys(t, e, nested...)

	var mu sync.Mutex
	var lists []s3.ListObjectsV2Input
	client := s3.New(e.s3.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(middleware.InitializeMiddlewareFunc("recordList",
				func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (
					middleware.InitializeOutput, middleware.Metadata, error) {
					if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok {
						mu.Lock()
						lists = append(lists, *l)
						mu.Unlock()
					}
					return next.HandleInitialize(ctx, in)
				}), middleware.Before)
		})
	})

	n, left, err := purgeS3Keys(context.Background(), client, e.bucket, control, keys)
	require.NoError(t, err)
	if n != 2 {
		t.Errorf("deleted %d object(s), want the config and its signature", n)
	}
	for _, key := range keys {
		if purgeTestKeyExists(e, key) {
			t.Errorf("the purge left %s", key)
		}
	}
	for _, key := range nested {
		if !purgeTestKeyExists(e, key) {
			t.Errorf("the purge deleted %s", key)
		}
	}
	if len(left) == 0 || len(left) > sample {
		t.Errorf("left = %d key(s), want a sample of at most %d", len(left), sample)
	}
	for _, l := range lists {
		if l.MaxKeys == nil || *l.MaxKeys > sample {
			t.Errorf("listed %s with MaxKeys %v, which reads the whole control prefix", aws.ToString(l.Prefix), l.MaxKeys)
		}
	}
}
