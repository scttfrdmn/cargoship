package cost

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCloudWatch records PutMetricData calls in place of CloudWatch, which
// Substrate doesn't emulate (scttfrdmn/substrate#785).
type fakeCloudWatch struct {
	mu    sync.Mutex
	calls []*cloudwatch.PutMetricDataInput
	err   error
}

func (f *fakeCloudWatch) PutMetricData(_ context.Context, in *cloudwatch.PutMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricDataOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	if f.err != nil {
		return nil, f.err
	}
	return &cloudwatch.PutMetricDataOutput{}, nil
}

func newFakeCloudWatchNotifier(fake *fakeCloudWatch) *BudgetAlertNotifier {
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled:             true,
		CloudWatchNamespace: "CargoShip/Test",
		SendProjectAlerts:   true,
		SendGlobalAlerts:    true,
	}, aws.Config{})
	n.config.CloudWatchEnabled = true
	n.cloudwatchSvc = fake
	return n
}

// declaredAlertTypes returns every BudgetAlertType constant declared in this
// package's source, so a new alert type can't be added without saying what
// CloudWatch does with it.
func declaredAlertTypes(t *testing.T) []BudgetAlertType {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var out []BudgetAlertType
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, path, src, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "BudgetAlertType" {
					continue
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					require.True(t, ok, "BudgetAlertType constant with a non-literal value")
					out = append(out, BudgetAlertType(strings.Trim(lit.Value, `"`)))
				}
			}
		}
	}
	require.NotEmpty(t, out)
	return out
}

// TestSendCloudWatchAlert_EveryAlertType is #1248: sendCloudWatchAlert had no
// case for budget_projection or volume_projection, so with CloudWatch enabled
// every projection alert failed on that channel ("unsupported alert type")
// while webhook, email and Slack delivered it, and, since the cooldown only
// starts on success, failed again on every check. Every declared alert type
// must publish one metric.
func TestSendCloudWatchAlert_EveryAlertType(t *testing.T) {
	type metric struct {
		name      string
		value     float64
		unit      cwtypes.StandardUnit
		dimension string // the dimension naming the project or writer
	}
	alerts := map[BudgetAlertType]*BudgetAlert{
		AlertTypeCostThreshold:   {Type: AlertTypeCostThreshold, ProjectID: "p1", BudgetUsedPercent: 85},
		AlertTypeCostOverBudget:  {Type: AlertTypeCostOverBudget, ProjectID: "p1", BudgetUsedPercent: 110},
		AlertTypeVolumeThreshold: {Type: AlertTypeVolumeThreshold, ProjectID: "p1", VolumeUsedPercent: 80},
		AlertTypeVolumeOverQuota: {Type: AlertTypeVolumeOverQuota, ProjectID: "p1", VolumeUsedPercent: 105},
		// The projection alerts as CheckBudgetStatus builds them.
		AlertTypeBudgetProjection: budgetAlertFor("p1", &BudgetStatus{
			MaxBudget: 1000, CurrentSpend: 500, BudgetUsed: 0.5, AlertThreshold: 0.8,
			WillExceedBudget: true, ProjectedEOPSpend: 1300,
		}),
		AlertTypeVolumeProjection: budgetAlertFor("p1", &BudgetStatus{
			MaxVolumeGB: 500, CurrentVolumeGB: 200, VolumeUsed: 0.4, VolumeAlertThreshold: 0.75,
			WillExceedVolume: true, ProjectedEOPVolume: 600,
		}),
		AlertTypeStaleWriter: {Type: AlertTypeStaleWriter, ProjectID: "w1", StaleSeconds: 7200},
	}
	want := map[BudgetAlertType]metric{
		AlertTypeCostThreshold:    {"BudgetUsagePercent", 85, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeCostOverBudget:   {"BudgetUsagePercent", 110, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeVolumeThreshold:  {"VolumeUsagePercent", 80, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeVolumeOverQuota:  {"VolumeUsagePercent", 105, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeBudgetProjection: {"BudgetProjectedPercent", 130, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeVolumeProjection: {"VolumeProjectedPercent", 120, cwtypes.StandardUnitPercent, "ProjectID"},
		AlertTypeStaleWriter:      {"WriterStaleSeconds", 7200, cwtypes.StandardUnitSeconds, "WriterID"},
	}
	for _, typ := range declaredAlertTypes(t) {
		_, ok := want[typ]
		assert.True(t, ok, "alert type %q has no CloudWatch expectation here; add one", typ)
	}

	for typ, w := range want {
		t.Run(string(typ), func(t *testing.T) {
			alert := alerts[typ]
			require.NotNil(t, alert)
			require.Equal(t, typ, alert.Type)
			alert.Timestamp = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

			fake := &fakeCloudWatch{}
			n := newFakeCloudWatchNotifier(fake)
			require.NoError(t, n.sendCloudWatchAlert(context.Background(), alert))

			require.Len(t, fake.calls, 1)
			in := fake.calls[0]
			assert.Equal(t, "CargoShip/Test", aws.ToString(in.Namespace))
			require.Len(t, in.MetricData, 1)
			d := in.MetricData[0]
			assert.Equal(t, w.name, aws.ToString(d.MetricName))
			assert.InDelta(t, w.value, aws.ToFloat64(d.Value), 1e-9)
			assert.Equal(t, w.unit, d.Unit)
			assert.Equal(t, alert.Timestamp, aws.ToTime(d.Timestamp))
			dims := map[string]string{}
			for _, dim := range d.Dimensions {
				dims[aws.ToString(dim.Name)] = aws.ToString(dim.Value)
			}
			assert.Equal(t, map[string]string{"AlertType": string(typ), w.dimension: alert.ProjectID}, dims)
		})
	}
}

// TestSendCloudWatchAlert_GlobalHasNoProjectDimension: a global alert carries
// no project, so it has no ProjectID dimension.
func TestSendCloudWatchAlert_GlobalHasNoProjectDimension(t *testing.T) {
	fake := &fakeCloudWatch{}
	n := newFakeCloudWatchNotifier(fake)
	alert := budgetAlertFor("", &BudgetStatus{
		MaxBudget: 1000, CurrentSpend: 100, BudgetUsed: 0.1, AlertThreshold: 0.8,
		WillExceedBudget: true, ProjectedEOPSpend: 1500,
	})
	require.NotNil(t, alert)
	require.NoError(t, n.sendCloudWatchAlert(context.Background(), alert))
	require.Len(t, fake.calls, 1)
	d := fake.calls[0].MetricData[0]
	assert.InDelta(t, 150, aws.ToFloat64(d.Value), 1e-9)
	require.Len(t, d.Dimensions, 1)
	assert.Equal(t, "AlertType", aws.ToString(d.Dimensions[0].Name))
}

// TestSendCloudWatchAlert_Errors: an unknown type is refused without a call,
// and a PutMetricData failure is returned.
func TestSendCloudWatchAlert_Errors(t *testing.T) {
	fake := &fakeCloudWatch{}
	n := newFakeCloudWatchNotifier(fake)
	err := n.sendCloudWatchAlert(context.Background(), &BudgetAlert{Type: BudgetAlertType("bogus"), ProjectID: "p1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported alert type")
	assert.Empty(t, fake.calls)

	fake = &fakeCloudWatch{err: errors.New("throttled")}
	n = newFakeCloudWatchNotifier(fake)
	err = n.sendCloudWatchAlert(context.Background(), &BudgetAlert{Type: AlertTypeCostThreshold, ProjectID: "p1", BudgetUsedPercent: 90})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "throttled")
}

// TestSendAlert_ProjectionReachesCloudWatch goes through SendAlert, as a budget
// check does: the projection alert is delivered to CloudWatch.
func TestSendAlert_ProjectionReachesCloudWatch(t *testing.T) {
	fake := &fakeCloudWatch{}
	n := newFakeCloudWatchNotifier(fake)
	alert := budgetAlertFor("p1", &BudgetStatus{
		MaxVolumeGB: 100, CurrentVolumeGB: 10, VolumeUsed: 0.1, VolumeAlertThreshold: 0.75,
		WillExceedVolume: true, ProjectedEOPVolume: 150,
	})
	require.NotNil(t, alert)
	require.NoError(t, n.SendAlert(context.Background(), alert))
	require.Len(t, fake.calls, 1)
	assert.Equal(t, "VolumeProjectedPercent", aws.ToString(fake.calls[0].MetricData[0].MetricName))
}
