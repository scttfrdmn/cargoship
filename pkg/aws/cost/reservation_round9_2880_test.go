package cost

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 9: S3 answers a conditional PUT that races another
// conditional write to the key with 409 ConditionalRequestConflict, not 412.
// Only 412 was a conflict to read again and retry: a 409 refused an upload
// the budget allows as "budgets can't be enforced", and failed a renewal, a
// release or a leave, so a reservation lapsed early or stayed.

// requestConflict is S3's 409 to a conditional write that races another.
func requestConflict() error {
	return &smithy.GenericAPIError{Code: "ConditionalRequestConflict",
		Message: "A conflicting conditional operation is currently in progress against this resource. Please try again."}
}

// conflictingS3 answers the next PutObject of a key that matches with 409
// ConditionalRequestConflict, as often as arm says, and otherwise is s3API.
type conflictingS3 struct {
	s3API
	mu    sync.Mutex
	match func(key string) bool
	left  int
}

// arm has the next n PUTs of a key match matches answer 409.
func (c *conflictingS3) arm(n int, match func(key string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left, c.match = n, match
}

// armed is how many of the 409s arm set are left to answer.
func (c *conflictingS3) armed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.left
}

func (c *conflictingS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.mu.Lock()
	conflict := c.left > 0 && c.match(aws.ToString(in.Key))
	if conflict {
		c.left--
	}
	c.mu.Unlock()
	if conflict {
		return nil, requestConflict()
	}
	return c.s3API.PutObject(ctx, in, opts...)
}

func isReservations(key string) bool { return strings.HasSuffix(key, reservationsName) }

func TestReservations_AConditionalRequestConflictIsReadAgainAndRetried(t *testing.T) {
	isolateBudgetStore(t)
	budget := func(t *testing.T) *fakeS3 {
		t.Helper()
		f := newFakeS3()
		set := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, set.SetProjectBudget("p", 10, 0, 0.8, 0.8))
		_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
		require.NoError(t, err)
		return f
	}
	stored := func(t *testing.T, f *fakeS3) []budgetReservation {
		t.Helper()
		r, err := newTestS3Store(f).reservationStore().loadReservations(context.Background())
		require.NoError(t, err)
		return r.doc.Reservations
	}
	// gated is a gate's hold of a manager of c, whose PUTs of the
	// reservations get a 409 first as conflicts says.
	gated := func(t *testing.T, conflicts int) (*fakeS3, *conflictingS3, *Manager, *BudgetHold) {
		t.Helper()
		f := budget(t)
		c := &conflictingS3{s3API: f}
		m := testManager(t, newS3Store(context.Background(), c, "test-bucket", ".cargoship/", nil), nil)
		c.arm(conflicts, isReservations)
		h, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err, "the gate reads them again and retries")
		require.Zero(t, c.armed(), "the gate's write got the 409")
		require.Len(t, stored(t, f), 1)
		return f, c, m, h
	}
	t.Run("the gate", func(t *testing.T) {
		_, _, _, h := gated(t, 1)
		require.NoError(t, h.Release())
	})
	t.Run("a renewal", func(t *testing.T) {
		f, c, m, h := gated(t, 0)
		before := stored(t, f)[0].Expires
		// A renewal in the reservation's clock tick, as Windows' clock
		// can make it, has nothing to write.
		m.SetAccrualClock(func() time.Time { return time.Now().Add(reservationRenewEvery) })
		c.arm(1, isReservations)
		require.NoError(t, h.renew(), "a renewal reads them again and retries")
		require.Zero(t, c.armed(), "the renewal's write got the 409")
		rs := stored(t, f)
		require.Len(t, rs, 1)
		assert.True(t, rs[0].Expires.After(before), "renewed")
		assert.Equal(t, rs[0].Expires, h.Expires())
		require.NoError(t, h.Release())
	})
	t.Run("a leave, and a release by its upload", func(t *testing.T) {
		f, c, m, h := gated(t, 0)
		storing(t, h, "up-1")
		c.arm(1, isReservations)
		left, err := h.End()
		require.NoError(t, err, "a leave reads them again and retries")
		require.True(t, left)
		require.Zero(t, c.armed())
		rs := stored(t, f)
		require.Len(t, rs, 1)
		assert.False(t, rs[0].Left.IsZero(), "left")

		c.arm(1, isReservations)
		released, _, err := m.ReleaseReservations("up-1")
		require.NoError(t, err, "a release reads them again and retries")
		require.Len(t, released, 1)
		require.Zero(t, c.armed())
		assert.Empty(t, stored(t, f))
	})
	t.Run("a hold's release", func(t *testing.T) {
		f, c, _, h := gated(t, 0)
		c.arm(1, isReservations)
		require.NoError(t, h.Release())
		require.Zero(t, c.armed())
		assert.Empty(t, stored(t, f))
	})
	t.Run("the gate's create of them, their read denied", func(t *testing.T) {
		f := budget(t)
		c := &conflictingS3{s3API: listlessS3{fakeS3: f}}
		m := testManager(t, newS3Store(context.Background(), c, "test-bucket", ".cargoship/", nil), nil)
		c.arm(1, isReservations)
		h, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err, "another gate's create in progress: the create is tried again")
		require.Zero(t, c.armed())
		require.Len(t, stored(t, f), 1)
		require.NoError(t, h.Release())
	})
	t.Run("a budget's write", func(t *testing.T) {
		f := newFakeS3()
		c := &conflictingS3{s3API: f}
		m := testManager(t, newS3Store(context.Background(), c, "test-bucket", ".cargoship/", nil), nil)
		c.arm(1, func(key string) bool { return !strings.Contains(key, "/accrual/") })
		require.NoError(t, m.SetProjectBudget("p", 10, 0, 0.8, 0.8), "the store reads it again and retries")
		require.Zero(t, c.armed(), "the budget's write got the 409")
	})
	t.Run("the accrual ledger's write", func(t *testing.T) {
		f := budget(t)
		c := &conflictingS3{s3API: f}
		m := testManager(t, newS3Store(context.Background(), c, "test-bucket", ".cargoship/", nil), nil)
		c.arm(1, func(key string) bool { return strings.Contains(key, "/accrual/") && !isReservations(key) })
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
		require.Zero(t, c.armed(), "the ledger's write got the 409")
		// A save that fails is warned of, and a later load adopts the
		// record; one read again and retried saves its entry at once.
		r, err := newTestS3Store(f).accrualStore().loadAccrual()
		require.NoError(t, err)
		ids := map[string]bool{}
		for _, e := range r.ledger.Entries {
			ids[e.UploadID] = true
		}
		assert.True(t, ids["up"], "the ledger reads it again, retries, and saves the upload's entry: %v", ids)
	})
}
