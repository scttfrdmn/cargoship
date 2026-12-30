//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// s3AdviceStore is an s3:// budget store in e's bucket, which the test's
// commands use (budgetStoreHome), priced from the fallback table, with a
// global cost budget of 1 USD in a window, as sharedCeiling's local one;
// and its prefix.
func s3AdviceStore(t *testing.T, e *uploadEmulator, name string) (store, prefix string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the Pricing API refuses
	prefix = fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	store = "s3://" + e.bucket + "/" + prefix
	budgetStoreHome(t, store)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	usd := 1.0
	mgr, err := loadCostManagerAt(context.Background(), store)
	require.NoError(t, err)
	_, err = mgr.UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)})
	require.NoError(t, err)
	return store, prefix
}

// TestACompletedUploadsReservation_GivesTheDryRunFirst_S3Store is #3013 on
// an s3:// store.
func TestACompletedUploadsReservation_GivesTheDryRunFirst_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, _ := s3AdviceStore(t, e, "budgets-3013")
	load := budgetLoad{sizeGB: gibFor(0.90), objects: 1}
	mgr, err := loadCostManagerAt(context.Background(), store)
	require.NoError(t, err)
	warn := leaveCompleted(t, mgr, load)
	assert.Contains(t, warn, "upload upload-8 is complete, but no record counts it")
	requireCompletedSteps(t, warn)
	gate, err := loadCostManagerAt(context.Background(), store)
	require.NoError(t, err)
	requireCompletedAdvice(t, store, gate, load)
}

// TestBudgetRelease_EmptyAndNoneUnreadable_S3Store is #3027 item 4 on an
// s3:// store.
func TestBudgetRelease_EmptyAndNoneUnreadable_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, _ := s3AdviceStore(t, e, "budgets-3027")
	_, _, err := runSplit(t, "budget", "release", "", "--store", store)
	require.ErrorIs(t, err, ErrUsage)
	assert.Equal(t, 2, ExitCode(err))

	_, _, err = runSplit(t, "budget", "release", "--unreadable", "--store", store)
	assert.EqualError(t, err, "no budget reservation is unreadable: the store holds none")
	mgr, err := loadCostManagerAt(context.Background(), store)
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "a", "STANDARD", testRegion,
		budgetLoad{sizeGB: gibFor(0.5), objects: 1})
	require.NoError(t, err)
	require.NotNil(t, hold)
	t.Cleanup(func() { _ = hold.Release() })
	_, _, err = runSplit(t, "budget", "release", "--unreadable", "--store", store)
	assert.EqualError(t, err, "no budget reservation is unreadable: each of the 1 the store holds can be counted")
}

// TestAReleasedReservationsWaysOn_S3Store is #2993 on an s3:// store: a
// reservation that can't be counted, left by a run of upload-9 that
// stored data, gives, for once it is released, the way on
// for how its upload ended, in `budget status` and in a refusal.
func TestAReleasedReservationsWaysOn_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, prefix := s3AdviceStore(t, e, "budgets-2993")
	ctx := context.Background()
	mgr, err := loadCostManagerAt(ctx, store)
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "p", "STANDARD", testRegion, budgetLoad{sizeGB: gibFor(0.5), objects: 1})
	require.NoError(t, err)
	require.NotNil(t, hold)
	nameBudgetHold(io.Discard, hold, "upload-9")
	ranBudgetHold(io.Discard, hold, storedRun, "")
	endBudgetHold(io.Discard, hold) // left: its run stored data no record counts

	// Damage its load, so it can't be counted.
	key := aws.String(prefix + "/accrual/v1/reservations.json")
	out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: key})
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.NewDecoder(out.Body).Decode(&doc))
	_ = out.Body.Close()
	res := doc["reservations"].([]any)
	require.Len(t, res, 1)
	res[0].(map[string]any)["loads"].([]any)[0].([]any)[0].(map[string]any)["bytes"] = -1
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: key, Body: bytes.NewReader(data)})
	require.NoError(t, err)

	ways := releasedWaysOf("upload-9", "s3://BUCKET/PREFIX") // the reservation records no location
	stdout, stderr, err := runSplit(t, "budget", "status", "--global", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "⚠️  upload upload-9 can't be counted, so every gate refuses until ")
	assert.Contains(t, stdout, "a record then counts none of that once it is released: "+ways+"\n")

	gate, err := loadCostManagerAt(ctx, store)
	require.NoError(t, err)
	_, err = enforceBudgetCaps(ctx, io.Discard, gate, "q", "STANDARD", testRegion, budgetLoad{sizeGB: 1, objects: 1})
	var unenforceable *cost.BudgetUnenforceableError
	require.ErrorAs(t, err, &unenforceable, "the gate refuses")
	assert.Contains(t, err.Error(), "once it is released: "+ways)
}

// TestBudgetReleaseUnreadable_NamesTheIDTwoReservationsShare_S3Store is the
// #3059 review on an s3:// store.
func TestBudgetReleaseUnreadable_NamesTheIDTwoReservationsShare_S3Store(t *testing.T) {
	e := newUploadEmulator(t)
	store, prefix := s3AdviceStore(t, e, "budgets-3059")
	ctx := context.Background()
	key := aws.String(prefix + "/accrual/v1/reservations.json")
	mgr := func() *cost.Manager {
		m, err := loadCostManagerAt(ctx, store)
		require.NoError(t, err)
		return m
	}
	edit := func(f func(map[string]any)) {
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: key})
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.NewDecoder(out.Body).Decode(&doc))
		_ = out.Body.Close()
		f(doc)
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: key, Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
	id := shareOneID(t, mgr, edit)

	requireReleasedTheDamagedOne(t, store, id)
	held, err := mgr().GateReservations("", true)
	require.NoError(t, err)
	assert.Len(t, held, 2, "it released upload-c's only")
	_, _, err = runSplit(t, "budget", "release", "--unreadable", "--store", store)
	requireNamesTheSharedID(t, err, id)
	held, err = mgr().GateReservations("", true)
	require.NoError(t, err)
	assert.Len(t, held, 2, "it released neither")
}
