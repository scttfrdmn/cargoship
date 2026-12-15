package cost

import (
	"context"
	"fmt"
	"testing"
	"time"

	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// TestNotifyUnreadableWriterAndFleetListFailed pins #2304's alerts: a
// heartbeat fleet monitor can't read and a listing of the writers that fails
// go out as stale-writer alerts, naming why, so the channels and the
// WriterStaleSeconds alarm that catch a stale writer catch them too.
func TestNotifyUnreadableWriterAndFleetListFailed(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
	ctx := context.Background()

	denied := fmt.Errorf("get status.json: %w",
		&smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform: kms:Decrypt"})
	require.NoError(t, mgr.NotifyUnreadableWriter(ctx, "lab-nas-1", denied, 2*time.Hour))
	require.NoError(t, mgr.NotifyFleetListFailed(ctx, "s3://b/nas", &smithy.GenericAPIError{Code: "AccessDenied"}, 2*time.Hour))

	log.mu.Lock()
	got := append([]BudgetAlert(nil), log.alerts...)
	log.mu.Unlock()
	require.Len(t, got, 2)
	unreadable, listFailed := got[0], got[1]
	assert.Equal(t, AlertTypeStaleWriter, unreadable.Type)
	assert.Equal(t, "lab-nas-1", unreadable.ProjectID)
	assert.Contains(t, unreadable.Description, `writer "lab-nas-1"'s heartbeat could not be read`)
	assert.Contains(t, unreadable.Description, "kms:Decrypt")
	assert.Contains(t, unreadable.Recommendation, "kms:Decrypt")
	assert.Equal(t, (2 * time.Hour).Seconds(), unreadable.StaleSeconds)

	assert.Equal(t, AlertTypeStaleWriter, listFailed.Type)
	assert.Equal(t, "s3://b/nas", listFailed.ProjectID)
	assert.Contains(t, listFailed.Description, "could not list the writers under s3://b/nas")
	assert.Contains(t, listFailed.Description, "AccessDenied")
	assert.Contains(t, listFailed.Recommendation, "s3:ListBucket")
	assert.Equal(t, (2 * time.Hour).Seconds(), listFailed.StaleSeconds)
}
