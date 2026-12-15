package cost

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// failingAccrualPuts is an s3API whose puts under accrual/ fail while fail
// is set: an accrual save that fails after its records' save.
type failingAccrualPuts struct {
	s3API
	fail *atomic.Bool
}

func (f failingAccrualPuts) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if f.fail.Load() && strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return f.s3API.PutObject(ctx, in, opts...)
}

// correctedUsage is an upload of 40 objects of 4 KiB and 4 of 1 MiB in
// STANDARD_IA, which records its small objects (#2198), and one of 10 GiB
// whose interrupted runs stored 4 GiB from two days before (#2199).
func correctedUsage() (small, resumed []ClassUsage) {
	sizes := append(sizesOf(40, 4<<10), sizesOf(4, 1<<20)...)
	s := pricingfallback.SmallObjectsOf(sizes...)
	small = []ClassUsage{{StorageClass: config.StorageClassStandardIA, SizeBytes: sumOf(sizes), StoredBytes: sumOf(sizes),
		Objects: int64(len(sizes)), Small: &s, Location: "s3://b/small"}}
	resumed = []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, StoredBytes: 10 * gib, Objects: 100,
		Location: "s3://b/resumed", Resumed: &ResumedUsage{Since: time.Now().UTC().Add(-48 * time.Hour), Bytes: 4 * gib, Objects: 40}}}
	return small, resumed
}

// TestAccrualBook_AnUnsavedCorrectionIsWarnedOf pins #2308. An accrual
// save that fails after its records' save keeps this process's entries for
// its next save, which saves them with what their records don't carry: an
// upload's small objects (#2198) and a resume's interrupted runs (#2199). A
// process that ends first leaves the records to a later save's adoption,
// which has neither, and bills them low. The warning said only that "a
// later save adopts the store's records"; it now says, once per entry, what
// that loses, and that the next save retries them. A save of entries with
// neither says nothing of it.
func TestAccrualBook_AnUnsavedCorrectionIsWarnedOf(t *testing.T) {
	ctx := context.Background()
	small, resumed := correctedUsage()
	const loses = "average object size"

	t.Run("entries with neither", func(t *testing.T) {
		isolateBudgetStore(t)
		fail := &atomic.Bool{}
		fail.Store(true)
		var log bytes.Buffer
		m := testManager(t, newS3Store(ctx, failingAccrualPuts{s3API: newFakeS3(), fail: fail}, "test-bucket", ".cargoship/", nil), &log)
		require.NoError(t, m.RecordCompletedUploadByClass(ctx, "plain", twoClassUsage[:1], "us-east-1", "plain", "p", nil))
		assert.Contains(t, log.String(), "the accrual ledger couldn't be saved", "the save failed, or the case tests nothing")
		assert.NotContains(t, log.String(), loses)
	})

	isolateBudgetStore(t)
	f := newFakeS3()
	fail := &atomic.Bool{}
	fail.Store(true)
	var log bytes.Buffer
	m := testManager(t, newS3Store(ctx, failingAccrualPuts{s3API: f, fail: fail}, "test-bucket", ".cargoship/", nil), &log)
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "small", small, "us-east-1", "small", "p", nil))
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "resumed", resumed, "us-east-1", "resumed", "p", nil))
	out := log.String()
	assert.Contains(t, out, "the accrual ledger couldn't be saved")
	for _, want := range []string{
		"2 of this process's accrual entries that couldn't be saved",
		"objects under 128 KB", "what a resume's interrupted runs stored before it",
		"This process's next save retries them",
		"a later save adopts their records instead", loses, "a resumed one from its record", "both erring low",
	} {
		assert.Contains(t, out, want)
	}
	assert.Equal(t, 1, strings.Count(out, "1 of this process's accrual entries that couldn't be saved"), "the first entry, once")
	assert.Equal(t, 1, strings.Count(out, "2 of this process's accrual entries that couldn't be saved"), "then both, once")

	// The next save of the same process saves them, with both corrections.
	fail.Store(false)
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "plain", twoClassUsage[:1], "us-east-1", "plain", "p", nil))
	r, err := newTestS3Store(f).accrualStore().loadAccrual()
	require.NoError(t, err)
	var gotSmall, gotResumed bool
	for _, e := range r.ledger.Entries {
		assert.Equal(t, AccrualFromRecord, e.Origin, "entry %s is the upload's own, not an adoption", e.UploadID)
		switch e.UploadID {
		case "small":
			gotSmall = e.Small != nil
		case "resumed":
			gotResumed = e.Resumed != nil
		}
	}
	assert.True(t, gotSmall, "the small objects are saved")
	assert.True(t, gotResumed, "the interrupted runs are saved")
}
