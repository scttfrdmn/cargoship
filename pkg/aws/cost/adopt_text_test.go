package cost

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The texts of #3013 and #2993 (AdoptText, ReleasedWaysText), and #3021's
// precision (amountsAt).

func TestAdoptText(t *testing.T) {
	assert.Equal(t, "`cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --adopt` is a dry run of its record, "+
		"which writes nothing: check that it reports the upload `adopted`, and nothing you don't expect, as --adopt opens an "+
		"entry for every upload under the location that no open entry stands for; then `cargoship budget reconcile PROJECT "+
		"--location s3://BUCKET/PREFIX --adopt --apply` records it", AdoptText("", "", "", ""))
	assert.Equal(t, "`cargoship budget reconcile --location 's3://b/my p' --adopt -- -p` is a dry run of its record, "+
		"which writes nothing: check that it reports upload up-1 `adopted`, and nothing you don't expect, as --adopt opens an "+
		"entry for every upload under the location that no open entry stands for; then `cargoship budget reconcile "+
		"--location 's3://b/my p' --adopt --apply -- -p` records it, and then `cargoship budget release up-1` removes the "+
		"reservation", AdoptText("-p", "s3://b/my p", "up-1", ReleaseCommand("up-1")))
}

func TestReleasedWaysText(t *testing.T) {
	assert.Equal(t, releasedWays, ReleasedWaysText("p", "s3://b/p", "up-9"))
	got := ReleasedWaysText("", "", "")
	assert.True(t, strings.HasPrefix(got, "`cargoship delete s3://BUCKET/PREFIX/uploads/ID --dry-run`, of the upload its "+
		"run's own warning or its log names, tells whether its upload completed"), got)
	assert.Contains(t, got, "`Will delete upload: ID` means it did")
	assert.Contains(t, got, "resuming it where its run ran (`cargoship resume ID`) counts what it stored")
}

func TestRefusalAmounts_OnePrecision(t *testing.T) {
	for _, tc := range []struct {
		vs   []float64
		want []string
	}{
		{[]float64{0.013, 0.004, 0.009}, []string{"0.0130", "0.0040", "0.0090"}},
		{[]float64{1250.5, 250.5, 1000}, []string{"1250.50", "250.50", "1000.00"}},
		{[]float64{10.004, 0.004, 10}, []string{"10.0040", "0.0040", "10.0000"}},
		{[]float64{0, 0.00004, 0}, []string{"0.000000", "0.000040", "0.000000"}},
	} {
		at := amountsAt(tc.vs...)
		var got []string
		for _, v := range tc.vs {
			got = append(got, at(v))
		}
		assert.Equal(t, tc.want, got)
	}
	assert.Equal(t, "0.0012", amountsAt(0.5)(0.00123), "a term needing more keeps its own")
}
