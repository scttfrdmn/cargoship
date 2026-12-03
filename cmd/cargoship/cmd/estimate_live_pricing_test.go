package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// estimate prices live by default (#1391), so no test in this package may
// reach the real AWS Price List API: every test gets a client that refuses, and
// a test that wants live prices installs its own with withEstimatePricing.
func init() {
	newLivePricingClient = func(context.Context, string) (pricingpkg.PricingClient, error) {
		return &fakeEstimatePricing{err: errors.New("the AWS Price List API is not reachable from tests")}, nil
	}
	// The budget gate's fallback warnings (pkg/aws/cost) of the tests that
	// don't look at them go nowhere.
	pricingfallback.SetWarningOutput(io.Discard)
}

// withEstimatePricing makes estimate price with client for the rest of t.
func withEstimatePricing(t *testing.T, client pricingpkg.PricingClient, err error) {
	t.Helper()
	orig := newLivePricingClient
	newLivePricingClient = func(context.Context, string) (pricingpkg.PricingClient, error) { return client, err }
	t.Cleanup(func() { newLivePricingClient = orig })
}

// fakeEstimatePricing serves products (each a Price List product document)
// filtered as GetProducts filters them: only the products of the service code
// asked for, and each TERM_MATCH filter: productFamily matches the product's
// family, any other the attribute of that name. It counts calls.
type fakeEstimatePricing struct {
	docs []map[string]any
	err  error

	mu    sync.Mutex
	calls int
}

func (f *fakeEstimatePricing) GetProducts(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := &pricing.GetProductsOutput{}
	for _, d := range f.docs {
		// A product without a serviceCode (a hand-made one) is AmazonS3's.
		if code, _ := d["serviceCode"].(string); code != aws.ToString(in.ServiceCode) && (code != "" || aws.ToString(in.ServiceCode) != "AmazonS3") {
			continue
		}
		product, _ := d["product"].(map[string]any)
		attrs, _ := product["attributes"].(map[string]any)
		match := true
		for _, flt := range in.Filters {
			field, want := aws.ToString(flt.Field), aws.ToString(flt.Value)
			got, ok := attrs[field]
			if field == "productFamily" {
				got, ok = product["productFamily"], true
			}
			if !ok || got != want {
				match = false
				break
			}
		}
		if match {
			b, err := json.Marshal(d)
			if err != nil {
				return nil, err
			}
			out.PriceList = append(out.PriceList, string(b))
		}
	}
	return out, nil
}

func (f *fakeEstimatePricing) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// recordedEstimatePricing serves the real us-east-1 price lists recorded on
// 2026-12-03 (pkg/aws/pricing/testdata).
func recordedEstimatePricing(t *testing.T) *fakeEstimatePricing {
	t.Helper()
	f := &fakeEstimatePricing{}
	for _, name := range []string{
		"pricelist-s3-storage-us-east-1.recorded.json",
		"pricelist-s3-transfer-us-east-1.recorded.json",
		"pricelist-s3-api-request-us-east-1.recorded.json",
		"pricelist-s3-deeparchive-us-east-1.recorded.json",
		"pricelist-datatransfer-out-us-east-1.recorded.json",
		"pricelist-glacier-us-east-1.recorded.json",
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "aws", "pricing", "testdata", name))
		require.NoError(t, err)
		var docs []map[string]any
		require.NoError(t, json.Unmarshal(raw, &docs))
		f.docs = append(f.docs, docs...)
	}
	return f
}

// standardAt is a fake whose only product is a STANDARD storage price of usd,
// far from the built-in table's, so a live price is told from the table's.
func standardAt(usd string) *fakeEstimatePricing {
	return &fakeEstimatePricing{docs: []map[string]any{{
		"product": map[string]any{
			"productFamily": "Storage",
			"attributes": map[string]any{
				"volumeType": "Standard", "usagetype": "TimedStorage-ByteHrs",
				"location": "US East (N. Virginia)", "regionCode": "us-east-1",
			},
		},
		"terms": map[string]any{"OnDemand": map[string]any{"T": map[string]any{"priceDimensions": map[string]any{
			"D": map[string]any{"beginRange": "0", "unit": "GB-Mo", "pricePerUnit": map[string]any{"USD": usd}},
		}}}},
	}}}
}

// estimateJSON is the part of estimate --format json these tests read.
type estimateJSON struct {
	Estimate struct {
		TotalMonthlyCost   float64                 `json:"total_monthly_cost"`
		TotalSizeGB        float64                 `json:"total_size_gb"`
		PriceSources       pricingfallback.Sources `json:"price_sources"`
		FallbackVerifiedOn string                  `json:"fallback_table_verified_on"`
	} `json:"cost_estimate"`
}

// runEstimateJSON runs estimate --format json with args, returning the parsed
// result and what it wrote to stderr.
func runEstimateJSON(t *testing.T, args ...string) (estimateJSON, string, error) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.dat"), []byte(strings.Repeat("cargoship-test live pricing ", 40_000)), 0o600))
	var stderr bytes.Buffer
	var err error
	out := captureStdout(t, func() {
		c := NewEstimateCmd()
		flagNoticesToStderr(c)
		c.SetArgs(append([]string{dir, "--format", "json", "--region", "us-east-1",
			"--show-parallel=false", "--show-upload-optimization=false"}, args...))
		c.SetOut(&stderr)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		c.SilenceErrors = true
		err = c.Execute()
	})
	var got estimateJSON
	if err == nil {
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		require.Positive(t, got.Estimate.TotalSizeGB)
	}
	return got, stderr.String(), err
}

// TestEstimate_LivePricingByDefault: estimate prices from the AWS Price List
// API without any flag (#1391). It used the built-in table unless given
// --real-time-pricing, while the budget gate priced live.
func TestEstimate_LivePricingByDefault(t *testing.T) {
	client := standardAt("0.1000000000")
	withEstimatePricing(t, client, nil)
	got, _, err := runEstimateJSON(t)
	require.NoError(t, err)
	assert.Positive(t, client.callCount(), "estimate must call the Price List API by default")
	assert.InEpsilon(t, got.Estimate.TotalSizeGB*0.1, got.Estimate.TotalMonthlyCost, 1e-9,
		"the STANDARD headline must be the live $0.10, not the table's $0.023")
}

// TestEstimate_OfflinePricing: --offline-pricing prices from the built-in
// table and makes no Price List call.
func TestEstimate_OfflinePricing(t *testing.T) {
	client := standardAt("0.1000000000")
	withEstimatePricing(t, client, nil)
	got, _, err := runEstimateJSON(t, "--offline-pricing")
	require.NoError(t, err)
	assert.Zero(t, client.callCount(), "--offline-pricing must not call the Price List API")
	assert.InEpsilon(t, got.Estimate.TotalSizeGB*pricingfallback.StoragePrice(config.StorageClassStandard),
		got.Estimate.TotalMonthlyCost, 1e-9)
}

// TestEstimate_RealTimePricingIsDeprecated: --real-time-pricing is still
// accepted, says it is deprecated (on stderr), and prices live, as it did.
// --real-time-pricing=false, which priced from the table, still does.
func TestEstimate_RealTimePricingIsDeprecated(t *testing.T) {
	flag := NewEstimateCmd().Flags().Lookup("real-time-pricing")
	require.NotNil(t, flag)
	assert.NotEmpty(t, flag.Deprecated, "--real-time-pricing must be marked deprecated")

	client := standardAt("0.1000000000")
	withEstimatePricing(t, client, nil)
	got, stderr, err := runEstimateJSON(t, "--real-time-pricing")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Flag --real-time-pricing has been deprecated")
	assert.Contains(t, stderr, "--offline-pricing")
	assert.InEpsilon(t, got.Estimate.TotalSizeGB*0.1, got.Estimate.TotalMonthlyCost, 1e-9)

	calls := client.callCount()
	got, _, err = runEstimateJSON(t, "--real-time-pricing=false")
	require.NoError(t, err)
	assert.Equal(t, calls, client.callCount(), "--real-time-pricing=false must not call the Price List API")
	assert.InEpsilon(t, got.Estimate.TotalSizeGB*pricingfallback.StoragePrice(config.StorageClassStandard),
		got.Estimate.TotalMonthlyCost, 1e-9)
}

// TestEstimate_OfflineAndRealTimeIsUsage: the two flags contradict each other.
func TestEstimate_OfflineAndRealTimeIsUsage(t *testing.T) {
	withEstimatePricing(t, standardAt("0.1000000000"), nil)
	_, _, err := runEstimateJSON(t, "--offline-pricing", "--real-time-pricing")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
}

// TestEstimate_NoPricingClient: when no Price List client can be made (the
// AWS config doesn't load), estimate says so on stderr and prices from the
// table; stdout stays one JSON object.
func TestEstimate_NoPricingClient(t *testing.T) {
	withEstimatePricing(t, nil, errors.New("failed to load shared config profile, nope"))
	got, stderr, err := runEstimateJSON(t)
	require.NoError(t, err)
	assert.Contains(t, stderr, "STANDARD storage priced from CargoShip's built-in table")
	assert.Contains(t, stderr, "couldn't be reached (")
	assert.Contains(t, stderr, "failed to load shared config profile, nope")
	assert.InEpsilon(t, got.Estimate.TotalSizeGB*pricingfallback.StoragePrice(config.StorageClassStandard),
		got.Estimate.TotalMonthlyCost, 1e-9)
}

// TestEstimate_FallbackWarnings is #1391: each price estimate takes from the
// built-in table says so on stderr, with the class, the reason and the
// table's age, once per class and reason however many lookups priced it; and
// the JSON says where each price came from, with the table's verified_on date.
// The table was used without a word.
func TestEstimate_FallbackWarnings(t *testing.T) {
	got, stderr, err := runEstimateJSON(t) // the package's refusing Price List
	require.NoError(t, err)
	for _, class := range pricingfallback.Classes() {
		line := string(class) + " storage priced from CargoShip's built-in table (verified " + pricingfallback.VerifiedOn
		assert.Equal(t, 1, strings.Count(stderr, line), "one warning for %s:\n%s", class, stderr)
		assert.Equal(t, pricingfallback.SourceTable, got.Estimate.PriceSources[pricingfallback.ComponentStorage][string(class)])
	}
	assert.Contains(t, stderr, "days old): the AWS Price List API couldn't be reached")
	assert.Equal(t, 1, strings.Count(stderr, "is not reachable from tests"), "the error is given once:\n%s", stderr)
	assert.Equal(t, pricingfallback.VerifiedOn, got.Estimate.FallbackVerifiedOn)

	_, stderr, err = runEstimateJSON(t, "--offline-pricing")
	require.NoError(t, err)
	assert.Contains(t, stderr, "STANDARD storage priced from CargoShip's built-in table")
	assert.Contains(t, stderr, "--offline-pricing is set")
}

// TestEstimate_LivePricesNeedNoWarning: with every price live there is no
// warning, the JSON says aws_pricing_api, and carries no verified_on date.
// The recorded Price Lists price every class's storage and PUTs.
func TestEstimate_LivePricesNeedNoWarning(t *testing.T) {
	withEstimatePricing(t, recordedEstimatePricing(t), nil)
	got, stderr, err := runEstimateJSON(t)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "built-in table", "no price came from the table:\n%s", stderr)
	for _, class := range pricingfallback.Classes() {
		assert.Equal(t, pricingfallback.SourceLive, got.Estimate.PriceSources[pricingfallback.ComponentStorage][string(class)], "%s storage", class)
		assert.Equal(t, pricingfallback.SourceLive, got.Estimate.PriceSources[pricingfallback.ComponentRequests][string(class)+" PUT"], "%s PUT", class)
	}
	assert.Empty(t, got.Estimate.FallbackVerifiedOn)
}

// TestEstimate_RecordedPriceList prices each class from the real Price List
// (#1391). GLACIER is live, at $0.0036. DEEP_ARCHIVE is
// AmazonS3GlacierDeepArchive's $0.00099, never the $0.021 staging charge that
// is the only Deep Archive product in AmazonS3's Storage family.
func TestEstimate_RecordedPriceList(t *testing.T) {
	for class, want := range map[string]float64{
		"STANDARD":     0.023,
		"GLACIER":      0.0036,
		"GLACIER_IR":   0.004,
		"DEEP_ARCHIVE": 0.00099,
	} {
		t.Run(class, func(t *testing.T) {
			client := recordedEstimatePricing(t)
			withEstimatePricing(t, client, nil)
			got, _, err := runEstimateJSON(t, "--storage-class", class)
			require.NoError(t, err)
			assert.Positive(t, client.callCount())
			assert.InEpsilon(t, got.Estimate.TotalSizeGB*want, got.Estimate.TotalMonthlyCost, 1e-9,
				"%s headline per GB-month", class)
		})
	}
}
