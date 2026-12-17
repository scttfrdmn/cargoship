//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestAnalyze_BillsEachObjectsMinimumAndFee pins #2469's first item.
// analyze, and the dashboard, which prices through the same analyzer, billed
// STANDARD_IA's 128 KB minimum and charged INTELLIGENT_TIERING's monitoring
// fee by each class's average object size. 20 objects of 4 KiB beside 2 of
// 1 MiB average about 97 KiB, so all 22 were billed at 128 KiB, and none paid
// the fee. S3 bills each object at the larger of its size and 128 KiB, and
// charges the fee on each of 128 KiB or more. The scan sees each object's
// size.
func TestAnalyze_BillsEachObjectsMinimumAndFee(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(home, "budgets.json"))
	withEstimatePricing(t, recordedEstimatePricing(t), nil) // reads testdata: before the Chdir
	t.Chdir(t.TempDir())

	put := func(key string, size int, class s3types.StorageClass) {
		t.Helper()
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(bytes.Repeat([]byte("c"), size)), StorageClass: class,
		})
		require.NoError(t, err)
	}
	for _, class := range []s3types.StorageClass{s3types.StorageClassStandardIa, s3types.StorageClassIntelligentTiering} {
		for i := range 20 {
			put(fmt.Sprintf("mix/%s/small-%02d", class, i), 4<<10, class)
		}
		for i := range 2 {
			put(fmt.Sprintf("mix/%s/large-%d", class, i), 1<<20, class)
		}
	}
	// One object of the bytes S3 bills the mix's STANDARD_IA objects at: 20
	// at 128 KiB and 2 at 1 MiB. It is above the minimum, so it is billed at
	// its size, at the same price.
	put("ref/billed", 20*128<<10+2<<20, s3types.StorageClassStandardIa)

	type current struct {
		Current struct {
			Monitoring float64            `json:"monitoring_fees"`
			ByClass    map[string]float64 `json:"by_storage_class"`
		} `json:"current_costs"`
	}
	analyze := func(prefix string) current {
		t.Helper()
		out, stderr, err := runAnalyzeCmd(t, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--format", "json",
			"--progress=false")
		require.NoError(t, err, stderr)
		var got current
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		return got
	}
	mix, ref := analyze("mix"), analyze("ref")
	ia := string(s3types.StorageClassStandardIa)
	require.Positive(t, ref.Current.ByClass[ia])
	assert.InDelta(t, ref.Current.ByClass[ia], mix.Current.ByClass[ia], 1e-9*ref.Current.ByClass[ia],
		"each small STANDARD_IA object at 128 KiB, each large one at its size")
	assert.InDelta(t, 2*pricingfallback.IntelligentTieringMonitoringFee/1000, mix.Current.Monitoring, 1e-15,
		"the fee on the 2 INTELLIGENT_TIERING objects of 128 KiB or more")
}

// TestAnalyze_ProjectedStorageSaysSameOnlyWhenItIs pins #2469's review on a
// real scan. The bucket's 64 KB STANDARD_IA objects are billed at 128 KB
// each, and the chunks they pack into aren't, so the projected storage
// differs, where it said "(same)". In STANDARD, with no minimum, it is the
// same.
func TestAnalyze_ProjectedStorageSaysSameOnlyWhenItIs(t *testing.T) {
	bucket, _ := analyzeHome(t) // 64 KB objects in STANDARD and STANDARD_IA
	storageLine := func(prefix string) string {
		t.Helper()
		out, stderr, err := runAnalyzeCmd(t, "s3://"+bucket+"/"+prefix, "--region", testRegion, "--progress=false")
		require.NoError(t, err, stderr)
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "├─ Storage:") {
				return line
			}
		}
		t.Fatalf("no projected storage line:\n%s", out)
		return ""
	}
	assert.NotContains(t, storageLine("data/STANDARD_IA/"), "(same)", "the chunks escape the 128 KB minimum")
	assert.Contains(t, storageLine("data/STANDARD/"), "(same)")
}
