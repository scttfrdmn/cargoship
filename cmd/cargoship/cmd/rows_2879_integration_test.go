//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRows_ANewlineInANameStaysInItsRow pins #2879 over the commands that
// list a dataset's files, run as main runs them: list, list --verbose,
// info, dataset diff, and delete's dry run printed a file's path, a key and
// the writer's hostname with termsafe.String's rule, which keeps the newline
// and the tab, so a name a manifest planted under the prefix records
// started a row of its own, which passes for another entry. On a terminal
// each is shown on its line, escaped; piped, stdout is data, and keeps the
// name's bytes, as it keeps all else (#2815).
func TestRows_ANewlineInANameStaysInItsRow(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("rows2879-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)

	// Both versions stored again, as anyone who may PutObject under the
	// prefix can, under a root short enough that list doesn't cut the path,
	// with v2's a.txt named with a newline, and its writer's hostname too.
	plant := func(m *manifest.Manifest, rename string) {
		t.Helper()
		p := *m
		p.SourcePath, p.Hostname = "/r", "host\n  [2] evil.csv"
		p.Files = slices.Clone(m.Files)
		for i := range p.Files {
			p.Files[i].Path = "/r/" + path.Base(p.Files[i].Path)
			if path.Base(p.Files[i].Path) == "a.txt" && rename != "" {
				p.Files[i].Path = "/r/" + rename
			}
		}
		body, err := p.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	plant(v1, "")
	plant(v2, fakeRow2879)
	// And an object under v2's root, which its delete takes.
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(prefix, v2.UploadID, "stray-"+fakeRow2879)),
		Body: bytes.NewReader([]byte("cargoship-test 2879"))})
	require.NoError(t, err)

	url := "s3://" + e.bucket + "/" + prefix
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"list", url + "/uploads/" + v2.UploadID}, "/r/" + escaped2879},
		{[]string{"list", url + "/uploads/" + v2.UploadID, "--verbose"}, "/r/" + escaped2879},
		{[]string{"info", url + "/uploads/" + v2.UploadID}, `host\n  [2] evil.csv`},
		{[]string{"dataset", "diff", url, "--dataset-id", v1.DatasetID, "--from", "1", "--to", "2"}, "/r/" + escaped2879},
		{[]string{"delete", url + "/uploads/" + v2.UploadID, "--dry-run", "--allow-dropping-files"}, "stray-" + escaped2879},
	} {
		args := append(c.args, "--region", testRegion)
		stdout, stderr, err := runAsMain(t, printsTerminal, args...)
		require.NoError(t, err, "%v\nstdout:\n%s\nstderr:\n%s", c.args, stdout, stderr)
		t.Logf("%v\nstdout:\n%s", c.args[:2], stdout)
		assertOneRow2879(t, stdout, c.want, fmt.Sprint(c.args[:2]))

		stdout, stderr, err = runAsMain(t, printsPiped, args...)
		require.NoError(t, err, "%v piped\nstdout:\n%s\nstderr:\n%s", c.args, stdout, stderr)
		assert.Contains(t, stdout, "\n  [2] evil.csv", "%v: piped, stdout keeps the name's bytes", c.args[:2])
	}
}
