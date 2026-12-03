package pricingfallback

import (
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestStoragePrice pins the canonical storage fallback table so a change to any
// number is deliberate and reviewed (the fallback tables previously diverged
// across three stacks — #237).
func TestStoragePrice(t *testing.T) {
	cases := map[config.StorageClass]float64{
		config.StorageClassStandard:           0.023,
		config.StorageClassStandardIA:         0.0125,
		config.StorageClassOneZoneIA:          0.01,
		config.StorageClassIntelligentTiering: 0.023,  // the recorded Price List (#1277); #237 had 0.0225
		config.StorageClassGlacier:            0.0036, // the recorded Price List (#1277); was 0.004
		config.StorageClassGlacierIR:          0.004,  // #995: was the STANDARD default
		config.StorageClassDeepArchive:        0.00099,
	}
	for sc, want := range cases {
		if got := StoragePrice(sc); got != want {
			t.Errorf("StoragePrice(%s) = %v, want %v", sc, got, want)
		}
	}
	if got := StoragePrice(config.StorageClass("BOGUS")); got != 0.023 {
		t.Errorf("StoragePrice(unknown) = %v, want 0.023 (Standard default)", got)
	}
}

// TestRequestPrice pins the request fallback table, including the key #237 fix:
// PUT prices vary by storage class (archival classes cost more), where the cost
// stack priced every PUT at the Standard rate and the pricing stack carried a
// 10x-too-low table.
func TestRequestPrice(t *testing.T) {
	type key struct {
		verb string
		sc   config.StorageClass
	}
	cases := map[key]float64{
		{"PUT", config.StorageClassStandard}:           0.005,
		{"PUT", config.StorageClassStandardIA}:         0.01,
		{"PUT", config.StorageClassOneZoneIA}:          0.01,
		{"PUT", config.StorageClassIntelligentTiering}: 0.005,
		{"PUT", config.StorageClassGlacier}:            0.03,
		{"PUT", config.StorageClassGlacierIR}:          0.02, // #995
		{"PUT", config.StorageClassDeepArchive}:        0.05,
		{"COPY", config.StorageClassGlacier}:           0.03, // COPY/POST/LIST share the PUT tier
		{"LIST", config.StorageClassDeepArchive}:       0.05,
		{"GET", config.StorageClassStandard}:           0.0004,
		{"GET", config.StorageClassIntelligentTiering}: 0.0004,
		{"GET", config.StorageClassStandardIA}:         0.001, // #1276: was the Standard rate
		{"GET", config.StorageClassOneZoneIA}:          0.001, // #1276
		{"GET", config.StorageClassGlacierIR}:          0.01,  // #1276: reads are what GIR bills for
		{"GET", config.StorageClassGlacier}:            0.0004,
		{"SELECT", config.StorageClassGlacierIR}:       0.01, // SELECT shares the GET tier
		{"SELECT", config.StorageClassDeepArchive}:     0.0004,
		{"DELETE", config.StorageClassStandard}:        0.0,
		{"DELETE", config.StorageClassGlacier}:         0.0,
	}
	for k, want := range cases {
		if got := RequestPrice(k.verb, k.sc); got != want {
			t.Errorf("RequestPrice(%s, %s) = %v, want %v", k.verb, k.sc, got, want)
		}
	}
	if got := RequestPrice("put", config.StorageClassGlacier); got != 0.03 {
		t.Errorf("lowercase verb not normalized: got %v", got)
	}
	if got := RequestPrice("WEIRD", config.StorageClassStandard); got != 0.005 {
		t.Errorf("unknown verb should default to PUT tier: got %v", got)
	}
}

// TestTables verifies the map helpers cover every storage class and agree with
// the scalar accessors — so a caller populating a PriceData map can't silently
// miss a class.
func TestTables(t *testing.T) {
	st := StoragePriceTable()
	rt := PutRequestPriceTable()
	for _, c := range allClasses() {
		if st[c] != StoragePrice(c) {
			t.Errorf("StoragePriceTable[%s]=%v != StoragePrice=%v", c, st[c], StoragePrice(c))
		}
		if rt[c] != PutRequestPrice(c) {
			t.Errorf("PutRequestPriceTable[%s]=%v != PutRequestPrice=%v", c, rt[c], PutRequestPrice(c))
		}
	}
	if len(st) != len(allClasses()) || len(rt) != len(allClasses()) {
		t.Errorf("tables incomplete: storage=%d request=%d want=%d", len(st), len(rt), len(allClasses()))
	}
}

// TestParseStorageClass pins #995: estimate upper-cased --storage-class, so
// "deep-archive" became DEEP-ARCHIVE and matched nothing, and any unknown class
// was priced at the STANDARD default.
func TestParseStorageClass(t *testing.T) {
	ok := map[string]config.StorageClass{
		"STANDARD":            config.StorageClassStandard,
		"standard-ia":         config.StorageClassStandardIA,
		" onezone_ia ":        config.StorageClassOneZoneIA,
		"Intelligent-Tiering": config.StorageClassIntelligentTiering,
		"glacier_ir":          config.StorageClassGlacierIR,
		"glacier-ir":          config.StorageClassGlacierIR,
		"GLACIER":             config.StorageClassGlacier,
		"deep-archive":        config.StorageClassDeepArchive,
	}
	for in, want := range ok {
		got, err := ParseStorageClass(in)
		if err != nil || got != want {
			t.Errorf("ParseStorageClass(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "BOGUS", "REDUCED_REDUNDANCY", "EXPRESS_ONEZONE", "glacier flexible"} {
		if got, err := ParseStorageClass(in); err == nil {
			t.Errorf("ParseStorageClass(%q) = %q, want an error", in, got)
		}
	}
	if len(Classes()) != 7 {
		t.Errorf("Classes() = %v, want the 7 modelled classes", Classes())
	}
}

// TestPerClassBillingRules pins #1276: GET prices, minimum billable object
// sizes, and the INTELLIGENT_TIERING monitoring fee, for every class.
func TestPerClassBillingRules(t *testing.T) {
	cases := []struct {
		class   config.StorageClass
		get     float64 // USD per 1,000
		minSize int64   // bytes
	}{
		{config.StorageClassStandard, 0.0004, 0},
		{config.StorageClassIntelligentTiering, 0.0004, 0},
		{config.StorageClassStandardIA, 0.001, 128 * 1024},
		{config.StorageClassOneZoneIA, 0.001, 128 * 1024},
		{config.StorageClassGlacierIR, 0.01, 128 * 1024},
		{config.StorageClassGlacier, 0.0004, 40 * 1024},
		{config.StorageClassDeepArchive, 0.0004, 40 * 1024},
	}
	if len(cases) != len(allClasses()) {
		t.Fatalf("cases cover %d classes, the table models %d", len(cases), len(allClasses()))
	}
	const files = 1000
	gb := func(kb float64) float64 { return files * kb / (1024 * 1024) }
	for _, tc := range cases {
		t.Run(string(tc.class), func(t *testing.T) {
			if got := GetRequestPrice(tc.class); got != tc.get {
				t.Errorf("GetRequestPrice = %v, want %v", got, tc.get)
			}
			if got := MinBillableObjectBytes(tc.class); got != tc.minSize {
				t.Errorf("MinBillableObjectBytes = %d, want %d", got, tc.minSize)
			}
			wantSmall := gb(10)
			if tc.minSize > 0 {
				wantSmall = gb(float64(tc.minSize) / 1024)
			}
			if got := ChargedSizeGB(tc.class, files, gb(10), 10); got != wantSmall {
				t.Errorf("ChargedSizeGB(10 KB objects) = %v, want %v", got, wantSmall)
			}
			if got := ChargedSizeGB(tc.class, files, gb(256), 256); got != gb(256) {
				t.Errorf("ChargedSizeGB(256 KB objects) = %v, want %v", got, gb(256))
			}
			wantFee := 0.0
			if tc.class == config.StorageClassIntelligentTiering {
				wantFee = 0.0025
			}
			if got := MonitoringCost(tc.class, files, 128); got != wantFee {
				t.Errorf("MonitoringCost(1,000 objects of 128 KB) = %v, want %v", got, wantFee)
			}
			if got := MonitoringCost(tc.class, files, 127.9); got != 0 {
				t.Errorf("MonitoringCost(objects under 128 KB) = %v, want 0", got)
			}
		})
	}
}
