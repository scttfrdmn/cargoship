//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_BuildsOnTheChainHeadAfterAClockStep pins #1453: sync built on the
// version with the newest CreatedAt, which comes from the writer's clock. A
// version written after the clock stepped back (an NTP correction, a NAS
// booting with a stale clock) carries an older time than its parent, so the
// next sync built on the parent: the dataset forked, the version number
// repeated, and every change since the parent was uploaded again.
func TestSync_BuildsOnTheChainHeadAfterAClockStep(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "clock-step"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	touch := func(name, body string, minutes int) {
		t.Helper()
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		mt := time.Now().Add(time.Duration(minutes) * time.Minute)
		require.NoError(t, os.Chtimes(p, mt, mt))
	}

	require.NoError(t, e.sync(t, src, prefix))
	touch("a.txt", "cargoship-test a, v2\n", 5)
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)

	// v2 was written by a clock an hour behind v1's.
	v2.CreatedAt = v1.CreatedAt.Add(-time.Hour)
	require.NoError(t, v2.UploadToS3(ctx, e.s3, true))

	touch("b.txt", "cargoship-test b, v3\n", 10)
	require.NoError(t, e.sync(t, src, prefix))
	var v3 = deletionTestVersions(t, e, prefix)
	require.Len(t, v3, 3)
	var head = v3[len(v3)-1] // the newest by CreatedAt is the one just written
	assert.Equal(t, v2.UploadID, head.PreviousManifestID, "the sync must build on v2, the chain head")
	assert.Equal(t, 3, head.VersionOrdinal)
	assert.Len(t, head.Files, 1, "only b.txt changed since v2")
}
