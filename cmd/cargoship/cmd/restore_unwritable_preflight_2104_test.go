package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// retrievalsS3 reports every key as a 1 GiB GLACIER object with no restore,
// and records the key of each RestoreObject call.
type retrievalsS3 struct{ requested []string }

func (f *retrievalsS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(1 << 30)}, nil
}

func (f *retrievalsS3) RestoreObject(_ context.Context, in *s3.RestoreObjectInput,
	_ ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	f.requested = append(f.requested, aws.ToString(in.Key))
	return &s3.RestoreObjectOutput{}, nil
}

// unwritable2104 is an upload from a Linux source in three Glacier chunks:
// c0 holds only CON, c1 holds ok.txt and "d /f.txt", and c2 holds only
// x?y.txt and a\b.txt. Windows can create none of them but ok.txt.
func unwritable2104() (*manifest.SelectiveExtractor, []string) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}, {ID: 2, S3Key: "c2.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/CON", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/ok.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/d /f.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/x?y.txt", Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
			{Path: `/src/a\b.txt`, Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
		}}
	se := manifest.NewSelectiveExtractor(m, nil, 0).SetFlatten(false)
	return se, []string{"/src/CON", "/src/ok.txt", "/src/d /f.txt", "/src/x?y.txt", `/src/a\b.txt`}
}

// retrievalsFor runs a restore's Glacier pre-flight of keys, and its
// requests, and returns the keys a retrieval was requested for.
func retrievalsFor(t *testing.T, keys []string) []string {
	t.Helper()
	ctx := context.Background()
	client := &retrievalsS3{}
	gr := s3pkg.NewGlacierRestorer(client, 0)
	report, err := glacierPreflight(ctx, gr, "b", keys, s3pkg.RestoreTierStandard, 0)
	require.NoError(t, err)
	require.NoError(t, requestGlacierRestores(ctx, gr, "b", report, s3pkg.RestoreTierStandard))
	return client.requested
}

// TestGlacierPreflight_NoRetrievalForAFileThatWillFail pins #2104 on every
// platform. A restore fails a file whose name the destination can't create
// before it fetches anything for it (#2072), but a restore from Glacier had
// already requested, and paid for, the retrieval of its chunk. Now the
// pre-flight says which files will fail, and why, and requests no retrieval
// of a chunk that only they need. A chunk that another file needs is still
// requested. The refusals here stand for what Windows' rules give.
func TestGlacierPreflight_NoRetrievalForAFileThatWillFail(t *testing.T) {
	se, targets := unwritable2104()
	refusal := func(target string) manifest.RefusedTarget {
		return manifest.RefusedTarget{Target: target, Err: errors.New("refusing to restore " + target + ": the reason")}
	}
	refused := []manifest.RefusedTarget{refusal("/src/CON"), refusal("/src/d /f.txt"), refusal("/src/x?y.txt"),
		refusal(`/src/a\b.txt`)}

	for _, dryRun := range []bool{false, true} {
		var out bytes.Buffer
		keys := keysPastUnwritable(&out, se, targets, refused, dryRun)
		assert.Equal(t, []string{"c1.tar.zst"}, retrievalsFor(t, keys), "only the chunk ok.txt needs is retrieved")
		will := "will fail"
		if dryRun {
			will = "would fail"
		}
		assert.Contains(t, out.String(), "4 file(s) "+will+": the destination can't create their names, so nothing is "+
			"fetched for them, and no Glacier retrieval is requested for a chunk only they need:\n")
		for _, r := range refused {
			assert.Contains(t, out.String(), "     "+r.Err.Error()+"\n")
		}
	}

	var out bytes.Buffer
	keys := keysPastUnwritable(&out, se, []string{"CON", "/src/x?y.txt"}, []manifest.RefusedTarget{refusal("CON"),
		refusal("/src/x?y.txt")}, false)
	assert.Empty(t, retrievalsFor(t, keys), "with every file refused, nothing is retrieved")

	out.Reset()
	keys = keysPastUnwritable(&out, se, targets, nil, false)
	assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, retrievalsFor(t, keys))
	assert.Empty(t, out.String(), "nothing refused, nothing said")
}

// TestKeysPastUnwritable_ListsTwentyAndCountsTheRest pins the note's list:
// as a dry run lists copies (maxListedCopies), it names the first 20 refused
// files and counts the rest, so a tree of many such names doesn't flood the
// terminal. The count line still gives them all.
func TestKeysPastUnwritable_ListsTwentyAndCountsTheRest(t *testing.T) {
	se, targets := unwritable2104()
	var refused []manifest.RefusedTarget
	for i := range maxListedCopies + 2 {
		refused = append(refused, manifest.RefusedTarget{Target: fmt.Sprintf("/src/n%02d", i),
			Err: fmt.Errorf("refusing to restore /src/n%02d: the reason", i)})
	}
	var out bytes.Buffer
	keysPastUnwritable(&out, se, targets, refused, false)
	assert.Contains(t, out.String(), fmt.Sprintf("%d file(s) will fail", maxListedCopies+2))
	assert.Equal(t, maxListedCopies, strings.Count(out.String(), "     refusing to restore "), "%s", out.String())
	assert.Contains(t, out.String(), fmt.Sprintf("refusing to restore /src/n%02d: the reason\n", maxListedCopies-1))
	assert.NotContains(t, out.String(), fmt.Sprintf("/src/n%02d", maxListedCopies))
	assert.True(t, strings.HasSuffix(out.String(), "     and 2 more\n"), "%s", out.String())
}

// TestGlacierPreflight_WhatThisDestinationCantCreate pins #2104 end to end
// on Windows, through the rules a restore applies there
// (SelectiveExtractor.UnwritableTargets): CON's chunk, and the one x?y.txt
// and a\b.txt need, aren't retrieved. Elsewhere every name can be created,
// so every chunk is.
func TestGlacierPreflight_WhatThisDestinationCantCreate(t *testing.T) {
	se, targets := unwritable2104()
	var out bytes.Buffer
	refused := se.UnwritableTargets(targets, t.TempDir())
	keys := keysPastUnwritable(&out, se, targets, refused, false)
	got := retrievalsFor(t, keys)
	if runtime.GOOS != "windows" {
		assert.Empty(t, refused)
		assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, got)
		return
	}
	assert.Equal(t, []string{"c1.tar.zst"}, got, "%s", out.String())
	assert.Contains(t, out.String(), "4 file(s) will fail")
	for _, want := range []string{`refusing to restore "/src/CON": Windows can't create it: the file name "CON"`,
		`refusing to restore "/src/d /f.txt": Windows can't create it: the directory name "d "`,
		`refusing to restore "/src/x?y.txt": Windows can't create it: the file name "x?y.txt"`,
		`refusing to restore "/src/a\\b.txt": Windows can't create it: the file name "a\\b.txt"`} {
		assert.Contains(t, out.String(), want)
	}
}
