//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// s3BudgetStore is an s3:// budget store in e's bucket, which the test's
// commands use (budgetStoreHome), priced from the fallback table, and its
// prefix.
func s3BudgetStore(t *testing.T, e *uploadEmulator, name string) (store, prefix string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the Pricing API refuses
	prefix = fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	store = "s3://" + e.bucket + "/" + prefix
	budgetStoreHome(t, store)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return store, prefix
}

// TestBudgetStatus_UnreadableReservationsAreNotOK_S3Store is #3025 on an
// s3:// store: accrual/v1/reservations.json can't be read.
func TestBudgetStatus_UnreadableReservationsAreNotOK_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, prefix := s3BudgetStore(t, e, "budgets-3025")
	runBudgetStore(t, "set", "a", "--cost", "5", "--store", store)
	runBudgetStore(t, "set", "--global", "--volume", "100", "--store", store)
	key := prefix + "/accrual/v1/reservations.json"
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: strings.NewReader("{not json")})
	require.NoError(t, err)

	requireStatusUnjudged(t, store, "s3://"+e.bucket+"/"+key, "a")
	requireStatusUnjudged(t, store, "s3://"+e.bucket+"/"+key, "--global")
}

// TestBudgetStatus_UnreadableReservationsWithNoLimitWarnAndExit0_S3Store
// is the #3051 review on an s3:// store: a status no limit applies to
// warns, and exits 0.
func TestBudgetStatus_UnreadableReservationsWithNoLimitWarnAndExit0_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, prefix := s3BudgetStore(t, e, "budgets-3051")
	runBudgetStore(t, "set", "a", "--cost", "5", "--store", store)
	runBudgetStore(t, "set", "b", "--cost", "0", "--volume", "0", "--store", store) // unlimited
	key := prefix + "/accrual/v1/reservations.json"
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: strings.NewReader("{not json")})
	require.NoError(t, err)
	where := "s3://" + e.bucket + "/" + key

	requireStatusWarnsOnly(t, store, where, "b")
	requireStatusWarnsOnly(t, store, where, "--global")
	requireStatusUnjudged(t, store, where, "a")
	runBudgetStore(t, "set", "--global", "--volume", "100", "--store", store)
	requireStatusUnjudgedHeader(t, store, where, "b") // the global ceiling applies to b
	requireStatusUnjudged(t, store, where, "--global")
}

// TestBudgetStatus_ListsTheReservationsUnderTheVolumeQuota_S3Store is
// #3014 on an s3:// store: a project with a volume quota and no cost
// budget lists its reservations under the quota, not the cost budget.
func TestBudgetStatus_ListsTheReservationsUnderTheVolumeQuota_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, _ := s3BudgetStore(t, e, "budgets-3014")
	runBudgetStore(t, "set", "p", "--volume", "100", "--store", store)
	ctx := context.Background()
	mgr, err := loadCostManagerAt(ctx, store)
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "p", "STANDARD", testRegion, budgetLoad{sizeGB: 1, objects: 1})
	require.NoError(t, err)
	require.NotNil(t, hold, "a volume quota reserves")
	t.Cleanup(func() { _ = hold.Release() })
	nameBudgetHold(io.Discard, hold, "upload-1")

	costPart, volumePart, rest := reservedStatus(t, store, "p")
	assert.Equal(t, "=== Cost Budget ===\n  No cost budget set (unlimited)\n\n", costPart, "no cost budget counts them")
	assert.Contains(t, volumePart, "  Reserved:          1.00 GB, by 1 of the budget gate's reservations")
	assert.Contains(t, volumePart, "    upload upload-1: in flight on ")
	assert.Empty(t, rest)
}
