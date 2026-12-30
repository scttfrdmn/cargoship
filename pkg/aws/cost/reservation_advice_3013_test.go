package cost

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #3013: a completed upload's reservation, whose cost record failed, gave
// `budget reconcile --adopt --apply` as its way on, with no dry run first,
// against #2988's rule that every way that changes the ledger gives its
// check first. Each text gives the dry run, what to check in it, then the
// --apply, then the release.

// adoptRecordSteps is AdoptText's, spelled out, for upload up-1 of project p
// stored under location.
func adoptRecordSteps(location string) string {
	return "`cargoship budget reconcile p --location " + location + " --adopt` is a dry run of its record, which writes " +
		"nothing: check that it reports upload up-1 `adopted`, and nothing you don't expect, as --adopt opens an entry for " +
		"every upload under the location that no open entry stands for; then `cargoship budget reconcile p --location " +
		location + " --adopt --apply` records it, and then `cargoship budget release up-1` removes the reservation"
}

func TestCompletedReservationText_GivesTheDryRunFirst(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	r := GateReservation{ID: "r1", UploadID: "up-1", Project: "p", Location: "s3://b/p", Host: "host-a", Made: at,
		Left: at.Add(time.Hour), Completed: at.Add(time.Hour), Expires: at.Add(2 * time.Hour)}
	for name, text := range map[string]func(GateReservation) string{
		"left": leftReservationText,
		"stopped renewing it": func(r GateReservation) string {
			r.Stopped, r.Left = true, time.Time{}
			return StoppedReservationText(r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := text(r)
			assert.Contains(t, got, adoptRecordSteps("s3://b/p"))
			require.Equal(t, 1, strings.Count(got, "--adopt --apply"), got)
			assert.Less(t, strings.Index(got, "--adopt`"), strings.Index(got, "--adopt --apply"), "the dry run first")

			// With no location, both name one to give: one with none
			// lists the entries' own, where no entry stands for it.
			r := r
			r.Location = ""
			assert.Contains(t, text(r), adoptRecordSteps("s3://BUCKET/PREFIX"))
		})
	}
}

// #2993: a released reservation's ways on offered `budget reconcile
// --adopt` for what its run stored, which records only an upload that
// completed: it reports an interrupted one `no_final_manifest`. They say
// which delete's dry run tells, and for each its way: the record for a
// completed upload, the resume or the delete for one that isn't.

// releasedWays is ReleasedWaysText's for upload up-9 of project p under
// s3://b/p, spelled out.
const releasedWays = "`cargoship delete s3://b/p/uploads/up-9 --dry-run` tells whether its upload completed, reading it as a " +
	"delete would, and deletes nothing. `Will delete upload: up-9` means it did: record it; `cargoship budget reconcile p " +
	"--location s3://b/p --adopt` is a dry run of its record, which writes nothing: check that it reports upload up-9 " +
	"`adopted`, and nothing you don't expect, as --adopt opens an entry for every upload under the location that no open " +
	"entry stands for; then `cargoship budget reconcile p --location s3://b/p --adopt --apply` records it. `Will delete " +
	"interrupted upload: up-9` or `Will delete upload with no manifest: up-9` means it didn't, and `budget reconcile " +
	"--adopt` can't record it (it reports it `no_final_manifest`): resuming it where its run ran (`cargoship resume up-9`) " +
	"counts what it stored, or, if it won't be resumed, delete it, after the checks `cargoship budget release --help` " +
	"gives. A dry run that fails can't tell: find out why first, with the uploader's key or credentials"

func TestJudgeReservations_AReleasedOnesWaysOnAreForHowItsUploadEnded(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "up-9", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) {
		firstLoad(e)["bytes"] = -1
		e["location"] = "s3://b/p"
	})
	_, err = ms[1].ReserveWindowBudgets("p", "", smallLoad)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue)
	assert.Contains(t, err.Error(), "whether that run left it holding data it stored: once it is released: "+releasedWays)
	assert.NotContains(t, err.Error(), "resume its upload, if it names one, or record what it stored")
}

// #3021: a refusal rounded its total and its budget to cents, but its
// overage to its first two significant digits, so small amounts read as a
// contradiction: "projected at 0.01 USD with this upload, 0.0040 USD over
// its budget of 0.01 USD". The three are given at one precision, the one
// the smallest of them needs, and each term at least at it.

func TestVolumeQuotaExceededError_GivesItsVolumesAtOnePrecision(t *testing.T) {
	e := &VolumeQuotaExceededError{ProjectID: "p", MaxVolumeGB: 100, CurrentVolumeGB: 99.5, AdditionalGB: 0.504,
		ProjectedVolume: 100.004, Overage: 0.004}
	assert.Contains(t, e.Error(), "max_volume=100.0000 GB, current_volume=99.5000 GB, additional_volume=0.5040 GB, "+
		"projected_volume=100.0040 GB, overage=0.0040 GB")
	e.ProjectID = ""
	assert.Contains(t, e.Error(), "max_volume=100.0000 GB, current_volume=99.5000 GB, additional_volume=0.5040 GB, "+
		"projected_volume=100.0040 GB, overage=0.0040 GB")
}

func TestBudgetExceededError_LegacyFormGivesItsAmountsAtOnePrecision(t *testing.T) {
	e := &BudgetExceededError{ProjectID: "p", MaxBudget: 1, CurrentSpend: 0.5, AdditionalCost: 0.504, ProjectedSpend: 1.004,
		Overage: 0.004, Currency: "USD"}
	assert.Contains(t, e.Error(), "max_budget=1.0000 USD, current_spend=0.5000 USD, additional_cost=0.5040 USD, "+
		"projected_spend=1.0040 USD, overage=0.0040 USD")
}

// headline is the total, the overage and the budget a refusal's first
// line gives.
var headline = regexp.MustCompile(`is projected at ([0-9.]+) USD with this upload, ([0-9.]+) USD over its budget of ([0-9.]+) USD`)

// decimals is how many digits s, a formatted amount, has after its point.
func decimals(s string) int {
	_, frac, _ := strings.Cut(s, ".")
	return len(frac)
}

// TestBudgetExceededError_GivesItsTotalOverageAndBudgetAtOnePrecision is
// the issue's repro: two uploads of 286 MiB, each under a 0.009 USD
// lifetime budget alone and over it together, on a local store and an S3
// one.
func TestBudgetExceededError_GivesItsTotalOverageAndBudgetAtOnePrecision(t *testing.T) {
	stores := map[string]func(t *testing.T) BudgetStore{
		"a local store": func(t *testing.T) BudgetStore { return reservedLifetimeBudget(t, 0.009) },
		"an S3 store": func(t *testing.T) BudgetStore {
			isolateBudgetStore(t)
			store := newS3Store(context.Background(), substrateS3At(t, time.Time{}), "accrual-test", "team/", nil)
			set := testManager(t, store, &bytes.Buffer{})
			require.NoError(t, set.SetProjectBudget("p", 0.009, 0, 0.8, 0.8))
			_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
			require.NoError(t, err)
			return store
		},
	}
	for name, newStore := range stores {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			// One PUT, at list, so the projection is the storage's: about
			// 0.0064 USD a month each.
			load := []NewUpload{{Class: config.StorageClassStandard, Bytes: 286 << 20, Objects: 1,
				Rate: tableRate(config.StorageClassStandard, 1), OneTime: pricelist.NewAmount(0.000005, 0.000005)}}
			holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{load}})
			require.NoError(t, err, "one alone is under the budget")
			t.Cleanup(func() { _ = holds[0].Release() })
			_, err = testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{load}})
			var over *BudgetExceededError
			require.ErrorAs(t, err, &over)
			m := headline.FindStringSubmatch(err.Error())
			require.NotNil(t, m, err.Error())
			t.Log(m[0])
			assert.Equal(t, "0.0090", m[3], "the budget, to the overage's precision")
			assert.Equal(t, decimals(m[2]), decimals(m[1]), "the total and the overage: %s", m[0])
			assert.Equal(t, decimals(m[2]), decimals(m[3]), "the overage and the budget: %s", m[0])
			for _, line := range strings.Split(err.Error(), "\n")[1:5] {
				i := strings.LastIndex(line, ": ")
				require.GreaterOrEqual(t, i, 0, line)
				amount, _, _ := strings.Cut(line[i+2:], " ")
				assert.GreaterOrEqual(t, decimals(amount), decimals(m[2]), "each term at least as precise: %q", line)
			}
		})
	}
}
