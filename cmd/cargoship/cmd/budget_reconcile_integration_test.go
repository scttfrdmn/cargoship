//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// `budget reconcile` against the emulator (#1477): an out-of-band delete, a
// class transition, a missing prefix and a missing bucket, each
// idempotent on a second run.

// reconcileCLI runs `budget reconcile` with args, judging uploads however
// recently they were recorded (--min-age 0s).
func reconcileCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewBudgetCmd(), append([]string{"reconcile", "--min-age", "0s", "--region", testRegion}, args...)...)
}

// uploadedID uploads src under prefix for project p and returns its upload ID.
func (e *uploadEmulator) uploadedID(t *testing.T, src, prefix string) string {
	t.Helper()
	return e.uploadedIDWith(t, src, prefix, "--project", "p")
}

// uploadedIDWith uploads src under prefix with args and returns its upload ID.
func (e *uploadEmulator) uploadedIDWith(t *testing.T, src, prefix string, args ...string) string {
	t.Helper()
	before := map[string]bool{}
	for _, k := range e.keys(t, prefix) {
		before[k] = true
	}
	out, err := e.upload(t, src, prefix, args...)
	require.NoError(t, err, out)
	for _, k := range e.keys(t, prefix) {
		if id, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(prefix), k); ok && !before[k] {
			return id
		}
	}
	require.FailNow(t, "the upload stored nothing", "under %s", prefix)
	return ""
}

// restoreClass rewrites every data object of upload id under prefix in
// class, as a lifecycle transition leaves it.
func (e *uploadEmulator) restoreClass(t *testing.T, prefix, id string, class types.StorageClass) {
	t.Helper()
	ctx := context.Background()
	for _, k := range e.keys(t, manifest.UploadsPrefix(prefix)+id) {
		if isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
			continue
		}
		got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, got.Body.Close())
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: bytes.NewReader(body), StorageClass: class})
		require.NoError(t, err)
		require.Equal(t, class, e.classOf(t, k))
	}
}

// openEntriesOf is upload id's open accrual entries, by class.
func openEntriesOf(t *testing.T, id string) map[cargoconfig.StorageClass]cost.AccrualEntry {
	t.Helper()
	out := map[cargoconfig.StorageClass]cost.AccrualEntry{}
	for _, e := range accrualEntryOf(t, id) {
		if _, closed := e.ClosedAt(); !closed {
			out[e.Class] = e
		}
	}
	return out
}

func TestBudgetReconcile_Emulator(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	// No project and no budget store: this upload records nothing, and is
	// then recorded as cargoship recorded uploads before #1472, unlocated
	// and at a size the listing corrects.
	old := e.uploadedIDWith(t, src, "rec")
	require.Empty(t, accrualEntryOf(t, old))
	recordUpload(t, "p", old, cargoconfig.StorageClassStandard, 1, 1)
	kept := e.uploadedID(t, src, "rec")
	moved := e.uploadedID(t, src, "rec")
	loc := "s3://" + e.bucket + "/rec"
	std := func(id string) cost.AccrualEntry { return openEntriesOf(t, id)[cargoconfig.StorageClassStandard] }

	// An upload records where it is stored (#1472), so reconcile checks it
	// without a --location.
	for _, id := range []string{kept, moved} {
		assert.Equal(t, loc, std(id).Location, id)
	}
	assert.Empty(t, std(old).Location)

	// An entry recorded without its location is found by upload ID, given
	// it, and measured.
	out, err := reconcileCLI(t, "p", "--location", loc+"/")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Dry run: nothing is written")
	assert.Empty(t, std(old).Location, "a dry run writes nothing")
	out, err = reconcileCLI(t, "p", "--location", loc, "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "corrections 1, entries opened 0, locations given 1, re-pricings 0.", "only the unlocated entry changes")
	measured, recorded := std(old), std(kept)
	assert.Equal(t, loc, measured.Location)
	require.NotEmpty(t, measured.Closes)
	assert.Equal(t, recorded.PricedBytes(), measured.Closes[len(measured.Closes)-1].RemainingBytes,
		"measured: the size an upload of the same files recorded")
	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")

	t.Run("class transition", func(t *testing.T) {
		e.restoreClass(t, "rec", moved, types.StorageClassGlacier)
		out, err := reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "class_closed")
		assert.Contains(t, out, "class_opened")
		open := openEntriesOf(t, moved)
		require.Len(t, open, 1)
		g := open[cargoconfig.StorageClassGlacier]
		assert.Equal(t, cost.AccrualReconciled, g.Origin)
		assert.Equal(t, loc, g.Location)
		assert.Positive(t, g.StoredBytes)

		out, err = reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")
	})

	t.Run("out-of-band delete", func(t *testing.T) {
		e.deleteKeys(t, e.keys(t, manifest.UploadsPrefix("rec")+moved)...)
		out, err := reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "gone")
		assert.Contains(t, out, "which errs high")
		assert.Empty(t, openEntriesOf(t, moved))
		assert.Len(t, openEntriesOf(t, kept), 1, "the other upload is left")

		out, err = reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")
	})

	t.Run("missing prefix", func(t *testing.T) {
		e.deleteKeys(t, e.keys(t, "rec")...)
		out, err := reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, strconv.Quote(loc)+": 0 uploads")
		assert.Empty(t, openEntriesOf(t, kept))

		out, err = reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Nothing to change, so nothing was written.", "idempotent: nothing is listed, so no listing is recorded")
	})

	t.Run("missing bucket", func(t *testing.T) {
		other := newUploadEmulator(t)
		id := other.uploadedID(t, src, "gone")
		gone := "s3://" + other.bucket + "/gone"
		require.Equal(t, gone, std(id).Location)
		dropBucket(t, other.s3, other.bucket)

		out, err := reconcileCLI(t, "p", "--apply")
		require.Error(t, err, out)
		assert.Contains(t, out, "Bucket not found")
		assert.Contains(t, err.Error(), "were left open, unreconciled")
		assert.Len(t, openEntriesOf(t, id), 1, "NoSuchBucket alone closes nothing")

		out, err = reconcileCLI(t, "p", "--apply", "--bucket-gone", other.bucket)
		require.NoError(t, err, out)
		assert.Contains(t, out, "bucket_gone")
		assert.Empty(t, openEntriesOf(t, id))

		out, err = reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Nothing to change, so nothing was written.", "idempotent: nothing is listed, so no listing is recorded")
	})
}

// TestBudgetReconcile_EmulatorReprices (#1883): an upload's entry, priced
// from the fallback table, isn't re-priced while the Price List doesn't
// answer, and the output says why. Once a price override applies,
// reconcile re-prices it from its snapshot, keeping its start and its rate
// before, and the next run changes nothing.
func TestBudgetReconcile_EmulatorReprices(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	id := e.uploadedID(t, writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)}), "rep")
	before := openEntriesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Equal(t, cost.RateTable, before.Rate.Source)

	out, err := reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "fallback_price")
	assert.Contains(t, out, "the AWS Price List didn't answer for STANDARD in "+testRegion)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.")
	assert.Empty(t, openEntriesOf(t, id)[cargoconfig.StorageClassStandard].Repricings)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"),
		[]byte(floored("cost_control:\n  pricing:\n    price_overrides:\n      STANDARD:\n        storage_per_gb_month: 0.02\n")), 0o600))
	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "repriced")
	assert.Contains(t, out, "re-pricings 1.")
	after := openEntriesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Len(t, after.Repricings, 1)
	r := after.Repricings[0]
	assert.Equal(t, cost.RateCustom, r.Rate.Source)
	assert.InDelta(t, 0.02, r.Rate.Net, 1e-12)
	assert.Equal(t, before.Rate.List, r.Rate.List, "the list price in force, beside the override")
	assert.True(t, r.At.After(after.Start), "from the snapshot")
	assert.Equal(t, before.Start, after.Start)
	assert.Equal(t, before.Rate, after.Rate, "what it accrued before keeps its rate")

	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")
	assert.Len(t, openEntriesOf(t, id)[cargoconfig.StorageClassStandard].Repricings, 1)
}
