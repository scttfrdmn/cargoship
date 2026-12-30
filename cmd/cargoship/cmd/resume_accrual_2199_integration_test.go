//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumes_BookWhatTheInterruptedRunStoredFromItsStart pins #2199 against
// the emulator for each command that resumes an upload. The interrupted run
// stored a chunk, which S3 billed from then, but the resume's record started
// the upload's accrual entry at the resume, so the storage between the
// interruption and the resume was never booked. The entry now starts when
// the first run did (the state's start time, set ten days back here), and
// books what that run stored, at what S3 stores of it, from then until the
// resume's own run began storing, and the whole upload from then (#3011),
// its minimum and requests from the record.
func TestResumes_BookWhatTheInterruptedRunStoredFromItsStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--project", "resproj")
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", "resproj")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-2199-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "resproj")
			runBudgetCmd(t, "set", "resproj", "--volume", "1")
			stored, objects := e.storedUnder(t, prefix)
			require.Positive(t, stored, "the interrupted run stored a chunk")

			state, err := resume.LoadState(id)
			require.NoError(t, err)
			started := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
			state.StartTime = started
			require.NoError(t, resume.SaveState(state))

			before := time.Now()
			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			e.assertRecordedWhole(t, prefix, id, "resproj")

			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1, "one class, one entry")
			en := entries[0]
			assert.True(t, en.Start.Equal(started), "the entry starts when the first run did, %s, not at %s", started, en.Start)
			require.NotNil(t, en.Resumed, "and books what that run stored from then")
			assert.False(t, en.Resumed.At.Before(before), "until the resume's record")
			// #3011: and the whole upload from when the resume's own run
			// began storing, before its record.
			assert.Equal(t, en.PricedBytes(), en.Resumed.StoredBytes, "the whole upload, from the resume's own run")
			assert.Equal(t, en.Objects, en.Resumed.Objects)
			x := en.Resumed.Earlier
			require.NotNil(t, x, "what the first run alone stored, until the resume began storing")
			assert.Equal(t, stored, x.StoredBytes, "what S3 stores of the chunk the first run stored")
			assert.Equal(t, objects, x.Objects)
			assert.Less(t, x.StoredBytes, en.PricedBytes(), "the resume stored the rest")
			assert.False(t, x.Until.Before(before), "the resume's own run began storing once it was run")
			assert.True(t, x.Until.Before(en.Resumed.At), "and before its record")

			// The window from the first run's start books that chunk's
			// storage until the resume began storing, and the whole upload
			// from then.
			part := en
			part.Resumed, part.Start, part.AccrueFrom = nil, started, started
			part.RawBytes, part.StoredBytes, part.Objects = stored, stored, objects
			want := part.Cost(started, x.Until).Storage
			require.Positive(t, want.ListCost)
			got := en.Cost(started, x.Until).Storage
			assert.InDelta(t, want.ListCost, got.ListCost, 1e-15, "the first run's chunk, from its start to the resume's own run")
			assert.InDelta(t, want.NetCost, got.NetCost, 1e-15)
			full := en
			full.Resumed, full.Start, full.AccrueFrom = nil, x.Until, x.Until
			own := en.Cost(x.Until, en.Resumed.At).Storage
			assert.InDelta(t, full.Cost(x.Until, en.Resumed.At).Storage.ListCost, own.ListCost, 1e-15,
				"the whole upload, from the resume's own run to its record")
			got = got.Plus(own)
			now := time.Now()
			whole := en.Cost(en.Resumed.At, now).Storage
			assert.InDelta(t, got.ListCost+whole.ListCost, en.Cost(started, now).Storage.ListCost, 1e-15)
			assertNoEarlierBooking(t, en, started)
		})
	}
}

// assertNoEarlierBooking checks that en books nothing before started, when
// the upload's first run began.
func assertNoEarlierBooking(t *testing.T, en cost.AccrualEntry, started time.Time) {
	t.Helper()
	assert.Zero(t, en.Cost(started.AddDate(0, 0, -30), started).Total().ListCost, "nothing before the first run")
}
