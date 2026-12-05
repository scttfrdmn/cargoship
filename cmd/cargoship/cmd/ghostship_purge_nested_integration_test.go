//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
