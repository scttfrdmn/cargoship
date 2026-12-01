package cost

import (
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// setNonZero sets field f of the struct v points at to a non-zero value.
func setNonZero(t *testing.T, v reflect.Value, f int) {
	t.Helper()
	fv := v.Elem().Field(f)
	switch fv.Kind() {
	case reflect.String:
		fv.SetString("changed")
	case reflect.Float64:
		fv.SetFloat(0.5)
	case reflect.Pointer:
		fv.Set(reflect.New(fv.Type().Elem()))
	default:
		t.Fatalf("field %s has kind %s: teach setNonZero (and the merge) about it", v.Elem().Type().Field(f).Name, fv.Kind())
	}
}

// TestMergeBudgets_EveryField guards #1339's per-field merge against a field
// added later: each field this process changed must reach the merged budget,
// and with nothing changed the merged budget is the store's.
func TestMergeBudgets_EveryField(t *testing.T) {
	fresh := config.ProjectBudget{ProjectID: "p", MaxBudget: 7, Description: "theirs"}
	assert.Equal(t, fresh, mergeProjectBudget(config.ProjectBudget{}, config.ProjectBudget{}, fresh))
	for f := 0; f < reflect.TypeFor[config.ProjectBudget]().NumField(); f++ {
		var mine config.ProjectBudget
		setNonZero(t, reflect.ValueOf(&mine), f)
		got := mergeProjectBudget(config.ProjectBudget{}, mine, config.ProjectBudget{})
		assert.Equal(t, reflect.ValueOf(mine).Field(f).Interface(), reflect.ValueOf(got).Field(f).Interface(),
			"ProjectBudget.%s changed by this process must be merged", reflect.TypeFor[config.ProjectBudget]().Field(f).Name)
	}

	g := &config.GlobalBudget{MaxBudget: 7, Description: "theirs"}
	assert.Equal(t, g, mergeGlobalBudget(&config.GlobalBudget{}, &config.GlobalBudget{}, g))
	for f := 0; f < reflect.TypeFor[config.GlobalBudget]().NumField(); f++ {
		var mine config.GlobalBudget
		setNonZero(t, reflect.ValueOf(&mine), f)
		got := mergeGlobalBudget(nil, &mine, &config.GlobalBudget{})
		assert.Equal(t, reflect.ValueOf(mine).Field(f).Interface(), reflect.ValueOf(*got).Field(f).Interface(),
			"GlobalBudget.%s changed by this process must be merged", reflect.TypeFor[config.GlobalBudget]().Field(f).Name)
	}
	assert.Nil(t, mergeGlobalBudget(g, nil, g), "a global budget this process cleared stays cleared")
	assert.Equal(t, g, mergeGlobalBudget(nil, g, nil), "a global budget the store lacks is written whole")
}

// float is a BudgetLimitsUpdate field.
func float(v float64) *float64 { return &v }

// TestManager_OverlappingPartialUpdatesKeepBoth pins #1339: two `budget set`
// runs that overlap on one budget, each changing one limit, lost one change.
// The delta carried the whole budget as each process read it, so the later
// save put back the other's field: --cost 200 alongside --volume 50 left
// cost=100, volume=50, and both runs printed success. Each process's changed
// fields are now applied to the fresh budget, so both survive. Covered for a
// project budget that exists, one both processes create, and the global
// budget, on the local and the S3 store.
func TestManager_OverlappingPartialUpdatesKeepBoth(t *testing.T) {
	stores := map[string]func(t *testing.T) func() BudgetStore{
		"local store": func(t *testing.T) func() BudgetStore {
			isolateBudgetStore(t)
			return func() BudgetStore { return localStore{} }
		},
		"s3 store": func(t *testing.T) func() BudgetStore {
			isolateBudgetStore(t)
			f := newFakeS3()
			return func() BudgetStore { return newTestS3Store(f) }
		},
	}
	for kind, newStore := range stores {
		t.Run(kind, func(t *testing.T) {
			store := newStore(t)
			manager := func() *Manager {
				t.Helper()
				m, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, store())
				require.NoError(t, err)
				m.saveWait = noWait
				return m
			}
			seed := manager()
			require.NoError(t, seed.SetProjectBudget("existing", 100, 10, 0.8, 0.75))
			_, err := seed.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: float(1000), MaxVolumeGB: float(100)})
			require.NoError(t, err)

			// Both load before either saves: their partial updates overlap.
			a, b := manager(), manager()
			_, err = a.UpdateProjectBudget("existing", BudgetLimitsUpdate{MaxBudget: float(200)})
			require.NoError(t, err)
			_, err = b.UpdateProjectBudget("existing", BudgetLimitsUpdate{MaxVolumeGB: float(50)})
			require.NoError(t, err)
			_, err = a.UpdateProjectBudget("new", BudgetLimitsUpdate{MaxBudget: float(30)})
			require.NoError(t, err)
			_, err = b.UpdateProjectBudget("new", BudgetLimitsUpdate{MaxVolumeGB: float(3)})
			require.NoError(t, err)
			_, err = a.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: float(2000)})
			require.NoError(t, err)
			_, err = b.UpdateGlobalBudget(BudgetLimitsUpdate{MaxVolumeGB: float(500)})
			require.NoError(t, err)

			got, _, err := store().Load()
			require.NoError(t, err)
			e := got.ProjectBudgets["existing"]
			assert.Equal(t, 200.0, e.MaxBudget, "A's --cost must survive B's --volume")
			assert.Equal(t, 50.0, e.MaxVolumeGB, "B's --volume applies")
			assert.Equal(t, 0.8, e.AlertThreshold, "a limit neither changed keeps its value")
			n := got.ProjectBudgets["new"]
			assert.Equal(t, 30.0, n.MaxBudget, "both processes created this budget; A's --cost must survive")
			assert.Equal(t, 3.0, n.MaxVolumeGB)
			require.NotNil(t, got.GlobalBudget)
			assert.Equal(t, 2000.0, got.GlobalBudget.MaxBudget, "A's global --cost must survive B's global --volume")
			assert.Equal(t, 500.0, got.GlobalBudget.MaxVolumeGB)
		})
	}
}
