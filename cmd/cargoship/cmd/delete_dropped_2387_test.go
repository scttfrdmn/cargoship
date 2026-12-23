package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDeleteDrops_NamesArePrintable pins #2387: delete's report of the files
// a delete takes out of a dataset, and its refusal, print what the manifests
// recorded without control characters, as prune's do (#2299 review). A fleet
// writer's credentials can record a path, a dataset ID or a parent upload ID
// that holds a terminal escape or a newline.
func TestDeleteDrops_NamesArePrintable(t *testing.T) {
	d := &deleteDrops{
		dataset:    "ds\x1b]0;t\a",
		uploadID:   "20261214-0001",
		files:      []string{"/src/d\x1b[2J/x\ny", "/src/z"},
		promised:   true,
		keepLast:   2,
		unreadKept: []unreadKept{{uploadID: "20261214-k\x1b[1A", through: "20261214-p\r\n"}},
	}

	var out bytes.Buffer
	d.report(&out, false)
	err := d.refusal("s3://b/p", false)
	require.Error(t, err)

	var gone bytes.Buffer
	(&deleteDrops{uploadID: "20261214-0001", unreadable: "20261214-u\x1b[2K"}).report(&gone, false)

	for name, s := range map[string]string{
		"report":                      out.String(),
		"refusal":                     err.Error(),
		"report of an unread version": gone.String(),
	} {
		assert.NotContains(t, s, "\x1b", name)
		assert.NotContains(t, s, "\a", name)
		assert.NotContains(t, s, "\r", name)
	}
	assert.NotContains(t, err.Error(), "\n", "refusal")
	assert.Contains(t, out.String(), "dataset ds]0;t that holds 2 file(s)")
	assert.Contains(t, out.String(), "no version recorded deleted: /src/d[2J/x y, /src/z.")
	assert.Contains(t, out.String(), "Upload 20261214-k[1A, a version of the dataset")
	assert.Contains(t, out.String(), "runs through upload 20261214-p  , whose manifest")
	assert.Contains(t, err.Error(), "(dataset ID ds]0;t)")
	assert.Contains(t, err.Error(), "deleted: /src/d[2J/x y, /src/z (a kept version")
	assert.Contains(t, err.Error(), "upload 20261214-k[1A, through upload 20261214-p  )")
	assert.NotContains(t, err.Error(), "--dataset-id", "a command for a dataset ID made printable would name another dataset")
	assert.Contains(t, gone.String(), "runs through upload 20261214-u[2K, whose manifest")

	d.dataset = "ds"
	err = d.refusal("s3://b/p", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cargoship dataset prune s3://b/p --dataset-id ds --keep-last 2 --allow-dropping-files",
		"a printable dataset ID keeps the prune it names")
}

// TestDeleteDrops_ThePruneItNamesQuotesTheDatasetID pins #2388's review: a
// dataset ID is whatever a manifest's writer recorded, and a printable one
// that a shell splits, or expands, named a prune of another dataset, or ran
// a command, when the refusal's prune was pasted as it was. It is quoted
// for a POSIX shell, and so is the prefix's URL.
func TestDeleteDrops_ThePruneItNamesQuotesTheDatasetID(t *testing.T) {
	for _, tc := range []struct{ dataset, url, want string }{
		{"other-ds --keep-last 1", "s3://b/p",
			"cargoship dataset prune s3://b/p --dataset-id 'other-ds --keep-last 1' --keep-last 2 --allow-dropping-files"},
		{"ds; touch /tmp/pwned", "s3://b/p",
			"cargoship dataset prune s3://b/p --dataset-id 'ds; touch /tmp/pwned' --keep-last 2 --allow-dropping-files"},
		{"ds$(id)", "s3://b/p", "cargoship dataset prune s3://b/p --dataset-id 'ds$(id)' --keep-last 2 --allow-dropping-files"},
		{"ds`id`", "s3://b/p", "cargoship dataset prune s3://b/p --dataset-id 'ds`id`' --keep-last 2 --allow-dropping-files"},
		{"it's", "s3://b/p", onPlatform(`cargoship dataset prune s3://b/p --dataset-id 'it'\''s' --keep-last 2 --allow-dropping-files`,
			`cargoship dataset prune s3://b/p --dataset-id 'it''s' --keep-last 2 --allow-dropping-files`)},
		{"ds", "s3://b/my data", "cargoship dataset prune 's3://b/my data' --dataset-id ds --keep-last 2 --allow-dropping-files"},
	} {
		d := &deleteDrops{dataset: tc.dataset, uploadID: "20261214-0001", files: []string{"/src/z"}, promised: true, keepLast: 2}
		err := d.refusal(tc.url, false)
		require.Error(t, err, tc.dataset)
		assert.Contains(t, err.Error(), tc.want, tc.dataset)
	}
}

// TestPlanDeleteDrops_AnUnreadableDropIsPrintable pins the error of a plan
// that can't tell what a delete drops (#2388 review): it names the
// dataset ID a manifest recorded, made printable.
func TestPlanDeleteDrops_AnUnreadableDropIsPrintable(t *testing.T) {
	no := new(bool)
	target := dropVersion("v1", "ds\x1b]0;t\a", 1, "", "", no, "a", "b")
	g := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v2", "ds\x1b]0;t\a", 2, "", "v1", no, "a")}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := planDeleteDrops(ctx, target, "v1", g, "p", nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "takes out of its dataset ds]0;t, so nothing was deleted")
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "\a")
}
