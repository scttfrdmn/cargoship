package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestHandleEstimate_Objects pins #1528: -command estimate priced every upload
// as objects of 100 MB, so 10 GB of INTELLIGENT_TIERING in 10,000 files paid
// 103 objects' monitoring fee. -objects gives the count.
func TestHandleEstimate_Objects(t *testing.T) {
	require.NotNil(t, flag.Lookup("objects"), "no -objects flag")
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	setFlag(t, "size", "10GB")
	setFlag(t, "storage-class", "INTELLIGENT_TIERING")
	setFlag(t, "region", "us-east-1")
	setFlag(t, "format", "json")
	m, err := cost.NewManager(&cargoconfig.CostControlConfig{Pricing: cargoconfig.PricingConfig{Currency: "USD", PricingCacheDuration: "24h"}},
		aws.Config{}, nil)
	require.NoError(t, err)

	estimate := func(objects string) cost.CostEstimate {
		t.Helper()
		setFlag(t, "objects", objects)
		var est cost.CostEstimate
		out := stdoutOf(t, func() { require.NoError(t, handleEstimate(context.Background(), m, nil)) })
		require.NoError(t, json.Unmarshal(out, &est), string(out))
		return est
	}
	est := estimate("10000")
	assert.Equal(t, int64(10000), est.Objects)
	assert.False(t, est.ObjectsAssumed)
	assert.InDelta(t, 10*pricingfallback.IntelligentTieringMonitoringFee, est.MonitoringCostListNet.ListCost, 1e-12)

	est = estimate("0")
	assert.Equal(t, cost.AssumedObjects(10), est.Objects)
	assert.True(t, est.ObjectsAssumed)

	setFlag(t, "objects", "-1")
	assert.ErrorContains(t, handleEstimate(context.Background(), m, nil), "-objects")
}

// setFlag sets the command-line flag name for the test, restoring it after.
func setFlag(t *testing.T, name, value string) {
	t.Helper()
	f := flag.Lookup(name)
	require.NotNil(t, f, name)
	old := f.Value.String()
	require.NoError(t, flag.Set(name, value))
	t.Cleanup(func() { _ = flag.Set(name, old) })
}

// stdoutOf is what fn prints on stdout.
func stdoutOf(t *testing.T, fn func()) []byte {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	done := make(chan []byte)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.Bytes()
	}()
	defer func() { os.Stdout = old }()
	fn()
	require.NoError(t, w.Close())
	return <-done
}
