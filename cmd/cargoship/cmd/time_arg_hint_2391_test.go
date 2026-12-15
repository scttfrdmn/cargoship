package cmd

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// hintDate is a date in an error's format hint.
var hintDate = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

// TestTimeArgHint_IsNotInTheFuture pins #2391: the error for a malformed
// --at, --moved-at TIME or --attribute TIME gave 2027-01-31 as its format
// hint, a time those flags refuse as after now, so the hint, copied, failed
// too. #2328 fixed the help's examples; TestHelp_ExampleTimesAreNotInTheFuture
// doesn't see these hints, which are only in errors.
func TestTimeArgHint_IsNotInTheFuture(t *testing.T) {
	cases := []struct {
		name string
		run  func() error
	}{
		{"budget entry --at", func() error {
			return runBudgetEntry(context.Background(), &bytes.Buffer{}, "", entryOptions{op: cost.HandClose, at: "31 Jan"})
		}},
		{"budget reconcile --moved-at", func() error {
			_, err := parseMovedAt([]string{"20261130-000000-abc=yesterday"})
			return err
		}},
		{"budget reconcile --attribute", func() error {
			_, err := parseAttribute([]string{"20261130-000000-abc:GLACIER=yesterday"})
			return err
		}},
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "%v", err)
			dates := hintDate.FindAllString(err.Error(), -1)
			require.NotEmpty(t, dates, "the error gives no format hint: %v", err)
			for _, d := range dates {
				day, perr := time.Parse(time.DateOnly, d)
				require.NoError(t, perr, "%q in %v", d, err)
				assert.False(t, day.After(today), "the hint's %s is after today, a time the flag refuses: %v", d, err)
			}
		})
	}
}
