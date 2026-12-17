//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// TestDashboardAnalyze_SaysTheProjectionIsABound pins #2469 in the
// dashboard's Analyze view, which prices through analyze's analyzer. Its
// projection bills the modelled chunks the most S3 can bill them in
// STANDARD_IA, so the projected cost is at most that and the saving at least
// that, as analyze's text says. The view gave both as plain figures.
func TestDashboardAnalyze_SaysTheProjectionIsABound(t *testing.T) {
	bucket, _ := analyzeHome(t) // STANDARD and STANDARD_IA objects
	ctx := context.Background()
	c := NewDashboardCmd()
	require.NoError(t, c.Flags().Set("region", testRegion))
	var view string
	stderr := captureStderr(t, func() {
		_, an, _, _, err := s3Providers(ctx, c, "s3://"+bucket+"/data")
		require.NoError(t, err)
		d := tui.NewDashboard(ctx, nil, nil, an, nil, "s3://"+bucket+"/data", tui.DashboardAnalyze, time.Hour, nil)
		_, run := d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
		require.NotNil(t, run, "a runs the analysis")
		d.Update(run())
		view = d.View()
	})
	assert.Empty(t, strings.TrimSpace(stderr), "the dashboard is a TUI: nothing may go to stderr")
	assert.Contains(t, view, "Current cost:          $", "the bucket's objects were scanned, so their cost is exact")
	assert.Contains(t, view, "Projected (CargoShip): at most $")
	assert.Contains(t, view, "Potential savings:     at least $")
}
