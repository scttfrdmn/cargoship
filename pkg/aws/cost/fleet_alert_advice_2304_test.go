package cost

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFleetAlertAdvice_OnlyARefusalBlamesThePolicy pins the #2304 review.
// fleet monitor alerts on every heartbeat it can't read and every listing that
// fails, but both alerts told the operator to grant s3:GetObject and
// kms:Decrypt, or s3:ListBucket, whatever the error: a 503 SlowDown, a 500, a
// timeout or a reset connection sent them after a policy that was fine. The
// advice names a permission only for an AWS refusal, read from the API
// error's code; any other error is named instead.
func TestFleetAlertAdvice_OnlyARefusalBlamesThePolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		denied bool
	}{
		"S3 AccessDenied": {fmt.Errorf("get status.json: %w",
			&smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform: kms:Decrypt"}), true},
		"KMS AccessDeniedException": {fmt.Errorf("decrypt: %w",
			&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}), true},
		"503 SlowDown": {fmt.Errorf("get status.json: %w",
			&smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}), false},
		"500 InternalError": {fmt.Errorf("get status.json: %w",
			&smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error."}), false},
		"a timeout":          {fmt.Errorf("get status.json: %w", context.DeadlineExceeded), false},
		"a reset connection": {errors.New("read tcp 10.0.0.1:443: connection reset by peer"), false},
		// A message that names the policy isn't a refusal without the code.
		"AccessDenied in the text only": {errors.New("proxy said: AccessDenied"), false},
	} {
		t.Run(name, func(t *testing.T) {
			srv, log := newAlertLog(t)
			mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
			ctx := context.Background()
			require.NoError(t, mgr.NotifyUnreadableWriter(ctx, "w1", tc.err, time.Hour))
			require.NoError(t, mgr.NotifyFleetListFailed(ctx, "s3://b/nas", tc.err, time.Hour))

			log.mu.Lock()
			got := append([]BudgetAlert(nil), log.alerts...)
			log.mu.Unlock()
			require.Len(t, got, 2)
			for _, a := range []struct {
				rec    string
				policy []string
			}{
				{got[0].Recommendation, []string{"s3:GetObject", "kms:Decrypt"}},
				{got[1].Recommendation, []string{"s3:ListBucket"}},
			} {
				for _, p := range a.policy {
					if tc.denied {
						assert.Contains(t, a.rec, p, "a refusal's advice names the permission")
					} else {
						assert.NotContains(t, a.rec, p, "the advice blames the policy for an error that isn't a refusal")
					}
				}
				if !tc.denied {
					assert.Contains(t, a.rec, tc.err.Error(), "the advice doesn't name the error")
				}
				assert.Contains(t, a.rec, "writer that stops", "the advice drops what is at stake")
			}
		})
	}
}
