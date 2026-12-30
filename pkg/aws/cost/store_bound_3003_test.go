package cost

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3003: the budget store's documents, the budgets, the accrual ledger, its
// listing record and the budget gate's reservations, were read with no
// size limit, local or in S3, so anyone who can write to the store could
// plant a multi-GB one, and every gate and fleet agent that read it ran out
// of memory. Each read is bounded now: one over the bound is a loud error,
// which matches ErrBudgetStoreCorrupt, so the gate refuses as for a store
// that can't be read. It is never taken for empty, never served from a
// local mirror, and never written over.

// storeDocBound is the bound, 256 MiB (maxStoreDocBytes).
const storeDocBound = 256 << 20

// overBound is how a document one byte over the bound is said: its size,
// and the bound.
var overBound = "it holds " + strconv.Itoa(storeDocBound+1) + " bytes, over the " + strconv.Itoa(storeDocBound) +
	" bytes (256 MiB) cargoship reads of a budget store document"

// overSize makes the file at path hold storeDocBound+1 bytes: a sparse
// file, so the test writes none of them.
func overSize(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // a test's own temp file
	require.NoError(t, err)
	require.NoError(t, f.Truncate(storeDocBound+1))
	require.NoError(t, f.Close())
}

// requireUntouched checks that the file at path is still over the bound:
// nothing wrote over it.
func requireUntouched(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(storeDocBound+1), info.Size(), "nothing writes over it")
}

// boundUsage is a record of 1 GiB of STANDARD at s3://b/p.
var boundUsage = []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gib, StoredBytes: gib, Objects: 1, Location: "s3://b/p"}}

// seedBounded gives m's store project p's record of an upload, and the
// reservations of a gate that released its own, so each of its documents
// is written.
func seedBounded(t *testing.T, m *Manager) {
	t.Helper()
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up-1", boundUsage, "us-east-1", "up-1", "p", nil))
	holds, err := m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	require.Len(t, holds, 1)
	require.NoError(t, holds[0].Release())
}

// boundedStore is a local store with project p's cost budget, and each of
// its documents written (seedBounded).
func boundedStore(t *testing.T) localStore {
	t.Helper()
	store := reservedLifetimeBudget(t, 1000)
	seedBounded(t, testManager(t, store, &bytes.Buffer{}))
	return store
}

func TestLocalStore_ADocumentOverTheBoundIsRefused(t *testing.T) {
	t.Run("the budgets", func(t *testing.T) {
		store := boundedStore(t)
		overSize(t, store.path)
		_, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store)
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), store.path)
		assert.Contains(t, err.Error(), overBound)
		requireUntouched(t, store.path)
	})
	t.Run("the accrual ledger", func(t *testing.T) {
		store := boundedStore(t)
		path := accrualSibling(store.path)
		overSize(t, path)
		m := testManager(t, store, &bytes.Buffer{})
		err := m.CheckWindowBudgets("p", smallLoad)
		var unenforceable *BudgetUnenforceableError
		require.ErrorAs(t, err, &unenforceable, "the gate refuses")
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), strconv.Quote(path), "named as it is quoted: on Windows, its backslashes escaped")
		assert.Contains(t, err.Error(), overBound)
		_, err = m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}})
		require.ErrorAs(t, err, &unenforceable)
		assert.Contains(t, err.Error(), overBound)
		requireUntouched(t, path)
	})
	t.Run("the reservations", func(t *testing.T) {
		store := boundedStore(t)
		path := reservationSibling(store.path)
		overSize(t, path)
		m := testManager(t, store, &bytes.Buffer{})
		_, err := m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}})
		var unenforceable *BudgetUnenforceableError
		require.ErrorAs(t, err, &unenforceable, "the gate refuses")
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), strconv.Quote(path), "named as it is quoted: on Windows, its backslashes escaped")
		assert.Contains(t, err.Error(), overBound)
		_, err = m.GateReservations("p", false)
		assert.ErrorContains(t, err, overBound, "budget status can't list them")
		_, err = m.ReleaseUnreadableReservations()
		assert.ErrorContains(t, err, overBound, "nor take them for none")
		requireUntouched(t, path)
	})
	t.Run("the listing record", func(t *testing.T) {
		store := boundedStore(t)
		path := listingsSibling(store.path)
		overSize(t, path)
		acc, ok := store.accrualStore().(*localAccrualStore)
		require.True(t, ok)
		_, err := acc.loadListings()
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), strconv.Quote(path), "named as it is quoted: on Windows, its backslashes escaped")
		assert.Contains(t, err.Error(), overBound)
		_, err = acc.recordListings([]listingSeen{{}})
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		requireUntouched(t, path)
	})
}

// overSizeS3 is an S3 client whose GetObject of each key ending in suffix
// answers as an object one byte over the bound would: its ContentLength
// says so, and its body is the object's, then zeros to that length, which
// past counts the reads of.
type overSizeS3 struct {
	s3API
	suffix string
	past   *atomic.Int64
}

func (c overSizeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := c.s3API.GetObject(ctx, in, opts...)
	if err != nil || !strings.HasSuffix(aws.ToString(in.Key), c.suffix) {
		return out, err
	}
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, err
	}
	_ = out.Body.Close()
	out.ContentLength = aws.Int64(storeDocBound + 1)
	out.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), io.LimitReader(zeros{c.past}, storeDocBound+1-int64(len(body)))))
	return out, nil
}

// zeros reads as zero bytes without end, counting them in n.
type zeros struct{ n *atomic.Int64 }

func (z zeros) Read(p []byte) (int, error) {
	clear(p)
	z.n.Add(int64(len(p)))
	return len(p), nil
}

func TestS3Store_ADocumentOverTheBoundIsRefused(t *testing.T) {
	isolateBudgetStore(t)
	client := substrateS3At(t, storeTime)
	ctx := context.Background()
	const bucket, prefix = "accrual-test", "team/"
	at := func(key string) string { return "s3://" + bucket + "/" + prefix + key }
	// The mirror is a machine's that wrote the store, so it holds the
	// budgets and the ledger: a read the mirror served would find them.
	mirror := filepath.Join(t.TempDir(), "mirror.json")
	seed := testManager(t, newS3Store(ctx, client, bucket, prefix, &localStore{path: mirror}), &bytes.Buffer{})
	require.NoError(t, seed.SetProjectBudget("p", 1000, 0, 0.8, 0.8))
	seedBounded(t, seed)
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(prefix + accrualDir + "listings.json"),
		Body: strings.NewReader("{}")})
	require.NoError(t, err)
	_, mTok, err := (&localStore{path: mirror}).Load()
	require.NoError(t, err)
	require.NotEqual(t, localTokenAbsent, mTok, "the mirror holds the budgets")
	_, err = os.Stat(accrualSibling(mirror))
	require.NoError(t, err, "the mirror holds the ledger")

	// on is a store whose objects ending in suffix are over the bound,
	// none of which past the object's own bytes is read (unread).
	var past atomic.Int64
	on := func(t *testing.T, suffix string) *s3Store {
		t.Helper()
		past.Store(0)
		t.Cleanup(func() { assert.Zero(t, past.Load(), "refused unread: its ContentLength says it is over the bound") })
		return newS3Store(ctx, overSizeS3{s3API: client, suffix: suffix, past: &past}, bucket, prefix, &localStore{path: mirror})
	}

	t.Run("the budgets", func(t *testing.T) {
		_, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, on(t, "global.json"))
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt, "not served from the mirror")
		assert.Contains(t, err.Error(), at("global.json"))
		assert.Contains(t, err.Error(), overBound)
	})
	t.Run("the accrual ledger", func(t *testing.T) {
		m := testManager(t, on(t, accrualDir+"meta.json"), &bytes.Buffer{})
		err := m.CheckWindowBudgets("p", smallLoad)
		var unenforceable *BudgetUnenforceableError
		require.ErrorAs(t, err, &unenforceable, "the gate refuses, not served from the mirror")
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), at(accrualDir+"meta.json"))
		assert.Contains(t, err.Error(), overBound)
	})
	t.Run("the reservations", func(t *testing.T) {
		m := testManager(t, on(t, accrualDir+reservationsName), &bytes.Buffer{})
		_, err := m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}})
		var unenforceable *BudgetUnenforceableError
		require.ErrorAs(t, err, &unenforceable, "the gate refuses")
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), at(accrualDir+reservationsName))
		assert.Contains(t, err.Error(), overBound)
		_, err = m.GateReservations("p", false)
		assert.ErrorContains(t, err, overBound, "budget status can't list them")
		_, err = m.ReleaseUnreadableReservations()
		assert.ErrorContains(t, err, overBound, "nor take them for none")
	})
	t.Run("the listing record", func(t *testing.T) {
		acc, ok := on(t, accrualDir+"listings.json").accrualStore().(*s3AccrualStore)
		require.True(t, ok)
		_, err := acc.loadListings()
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), at(accrualDir+"listings.json"))
		assert.Contains(t, err.Error(), overBound)
	})
}
