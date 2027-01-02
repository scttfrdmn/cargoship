package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSweepNamed_KeepsANestedOrSharedObjectAnotherUploadNames pins #2422.
// Two of the sweep's lines call an object deletable: keptNested's, for one
// in an upload root below this upload's that holds no manifest, and
// cleanedLeft's, for a second copy under the prefix cleaned. Both printed
// before keptNamed (#2381) ran, which ran only on what the sweep would
// delete. So an object another upload's manifest names, as a version
// `cargoship dataset prune` compacted names the objects of the versions it
// removed, was called one you can delete, and counted. Now those objects go
// through keptNamed before either line prints: one another manifest names is
// kept as that upload's data, and not counted; when the manifests can't all
// be read, each is kept and counted, and none is called deletable. A run's
// sweep and a cycle's alike.
func TestSweepNamed_KeepsANestedOrSharedObjectAnotherUploadNames(t *testing.T) {
	started := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	for _, tc := range []struct {
		name, prefix string
		m            *manifest.Manifest
		key          string // the object V's manifest names
		under        string // where keptNamed's line says it is
	}{
		{
			name: "a second copy under the prefix cleaned", prefix: "x//y",
			m: &manifest.Manifest{Files: []manifest.FileEntry{
				{Path: "/src/b.txt", S3Key: "x//y/uploads/u/files/b.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}},
			key: "x/y/uploads/u/files/b.txt", under: "s3://b/x/y/uploads/u/files/",
		},
		{
			// The round-6 review of #2359's reproduction.
			name: "in a root below the upload's own", prefix: "p", m: &manifest.Manifest{},
			key: "p/uploads/u/files/wp/uploads/2025/y.jpg", under: "s3://b/p/uploads/u/",
		},
		{
			name: "in a root below, under the prefix cleaned", prefix: "x//y", m: &manifest.Manifest{},
			key: "x/y/uploads/u/files/wp/uploads/2025/y.jpg", under: "s3://b/x/y/uploads/u/files/",
		},
	} {
		for _, cycle := range []bool{false, true} {
			who := "a run"
			if cycle {
				who = "a cycle"
			}
			sweep := func(t *testing.T, names otherNames) (*Pipeline, *legacySweep, string) {
				t.Helper()
				objects := []types.Object{object(tc.key, 3, before)}
				for _, e := range tc.m.Files {
					objects = append(objects, object(e.S3Key, 1, before))
				}
				f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}}
				p := sweepPipeline(started)
				p.config.S3Prefix = tc.prefix
				p.directUploader = &DirectUploaderStage{}
				if cycle {
					p.config.SyncCycle = resume.CycleGhostship
				}
				stderr := captureStderr(t, func() { p.sweepNamed(context.Background(), f, tc.m, names) })
				return p, f, stderr
			}

			t.Run(tc.name+", "+who+", named", func(t *testing.T) {
				p, f, stderr := sweep(t, func(context.Context) (map[string][]string, error) {
					return map[string][]string{tc.key: {"V"}}, nil
				})
				assert.Empty(t, f.deleted)
				assert.NotContains(t, stderr, "you can delete")
				assert.Contains(t, stderr, "⚠️  Kept 1 object (3 B) under "+tc.under+" that this upload's manifest "+
					"doesn't name: upload V names it, so it is its data")
				assert.Contains(t, stderr, "Leave it: s3://b/"+tc.key+"\n")
				assert.Empty(t, p.undeleted, "the budget counts none: it is V's")
			})

			t.Run(tc.name+", "+who+", manifests it can't read", func(t *testing.T) {
				p, f, stderr := sweep(t, func(context.Context) (map[string][]string, error) {
					return nil, errors.New("read the manifest of upload V: AccessDenied")
				})
				assert.Empty(t, f.deleted)
				assert.NotContains(t, stderr, "you can delete")
				assert.Contains(t, stderr, "couldn't all be read to check that none names it (read the manifest of "+
					"upload V: AccessDenied)")
				assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 3,
					Stored: 3}}, p.undeleted, "counted once, as one the sweep couldn't check")
			})
		}
	}
}
