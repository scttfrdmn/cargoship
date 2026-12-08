package cost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1776: an S3 store's local mirror, the copy it serves while S3 can't be
// read, was the default local store's file, budgets.json in the data
// directory (or the CARGOSHIP_BUDGET_STORE file), for every S3 store. So a
// host that used a local store and an S3 store read each one's budgets as
// the other's, and one that used two S3 stores served one's budgets for the
// other while S3 was down. Each S3 location now has a mirror of its own, in
// the data directory, named for its bucket and prefix.

// specStore is the S3 store spec names, as the CLI makes it, with its
// client replaced by client.
func specStore(t *testing.T, spec string, client s3API) *s3Store {
	t.Helper()
	store, err := newStoreForSpec(context.Background(), spec, aws.Config{})
	require.NoError(t, err)
	s, ok := store.(*s3Store)
	require.True(t, ok, "%s is an S3 store", spec)
	s.client = client
	return s
}

// budgetOf is a store state with one project budget, id's, of max.
func budgetOf(id string, max float64) LedgerState {
	return LedgerState{Version: StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{id: {ProjectID: id, MaxBudget: max}}}
}

// TestNewStoreForSpec_EachS3LocationHasAMirrorOfItsOwn: the mirror is in the
// data directory, apart from the default local store's file, whether
// CARGOSHIP_BUDGET_STORE names a file or not, and from another bucket's or
// prefix's; a location written with or without its trailing slash is one.
func TestNewStoreForSpec_EachS3LocationHasAMirrorOfItsOwn(t *testing.T) {
	for name, override := range map[string]bool{"the default file": false, "a CARGOSHIP_BUDGET_STORE file": true} {
		t.Run(name, func(t *testing.T) {
			isolateBudgetStore(t)
			if !override {
				t.Setenv(budgetStoreEnvOverride, "")
			}
			local, err := localStore{}.file()
			require.NoError(t, err)
			mirror := func(spec string) string {
				t.Helper()
				s := specStore(t, spec, newFakeS3())
				require.NotNil(t, s.mirror, "%s has a mirror", spec)
				path, err := s.mirror.file()
				require.NoError(t, err)
				return path
			}
			a := mirror("s3://bkt-a/team")
			assert.NotEqual(t, local, a, "not the local store's file")
			dir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship") + string(filepath.Separator)
			assert.True(t, strings.HasPrefix(a, dir), "%s is in the data directory, %s", a, dir)
			assert.NotEqual(t, a, mirror("s3://bkt-b/team"), "another bucket's")
			assert.NotEqual(t, a, mirror("s3://bkt-a/other"), "another prefix's")
			assert.Equal(t, a, mirror("s3://bkt-a/team/"), "the same location")
			// #2018 review, N1: the bucket and prefix are told apart where
			// one ends and the other begins.
			assert.NotEqual(t, mirror("s3://ab/c"), mirror("s3://a/bc"), "s3://ab/c isn't s3://a/bc")
		})
	}
}

// TestNewStoreForSpec_NoDataDirectoryNoMirror (#2018 review, N2): with
// neither HOME nor XDG_DATA_HOME set there is no data directory, so an S3
// store has no mirror. It never falls back to the default local store's
// file, here a CARGOSHIP_BUDGET_STORE file, which each save to the S3 store
// would then replace, as before #1776.
func TestNewStoreForSpec_NoDataDirectoryNoMirror(t *testing.T) {
	isolateBudgetStore(t)
	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
	require.NoError(t, localStore{}.Save(budgetOf("local", 5), ""))
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("XDG_DATA_HOME", "")

	s := specStore(t, "s3://bkt-a/team", newFakeS3())
	assert.Nil(t, s.mirror, "no data directory, so no mirror")
	_, tok, err := s.Load()
	require.NoError(t, err)
	require.NoError(t, s.Save(budgetOf("a", 7), tok))

	own, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Equal(t, map[string]config.ProjectBudget{"local": {ProjectID: "local", MaxBudget: 5}}, own.ProjectBudgets,
		"the CARGOSHIP_BUDGET_STORE file isn't the S3 store's mirror")
}

// TestS3Store_ServesOnlyItsOwnMirror: store A, reachable, saves a budget,
// which it writes through to its mirror. With S3 down, A serves it; store
// B, another location, has no mirror, so its read fails, as #1078 has it,
// rather than serve A's budgets; and the default local store keeps its
// own budget, which neither S3 store serves or overwrites.
func TestS3Store_ServesOnlyItsOwnMirror(t *testing.T) {
	isolateBudgetStore(t)
	t.Setenv(budgetStoreEnvOverride, "")
	require.NoError(t, localStore{}.Save(budgetOf("local", 5), ""))

	f := newFakeS3()
	a := specStore(t, "s3://bkt-a/team", f)
	_, tok, err := a.Load()
	require.NoError(t, err)
	require.NoError(t, a.Save(budgetOf("a", 7), tok))

	got, tok, err := specStore(t, "s3://bkt-a/team", unreachableS3{f}).Load()
	require.NoError(t, err, "A's mirror is served")
	assert.Empty(t, tok)
	assert.Equal(t, 7.0, got.ProjectBudgets["a"].MaxBudget)
	assert.NotContains(t, got.ProjectBudgets, "local", "not the local store's budget")

	_, _, err = specStore(t, "s3://bkt-b/team", unreachableS3{newFakeS3()}).Load()
	require.Error(t, err, "B has no mirror, and isn't served A's")
	assert.Contains(t, err.Error(), "no route to host")

	own, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Equal(t, map[string]config.ProjectBudget{"local": {ProjectID: "local", MaxBudget: 5}}, own.ProjectBudgets,
		"the local store's file isn't A's mirror")
}

// TestS3AccrualStore_EachLocationKeepsItsMirror: A and B each save their
// accrual ledger, writing it through to their mirrors. With S3 down, A
// serves its own: B's save didn't overwrite it, as it did when they shared
// one file (whose mirror_of then named B, so A served none).
func TestS3AccrualStore_EachLocationKeepsItsMirror(t *testing.T) {
	isolateBudgetStore(t)
	t.Setenv(budgetStoreEnvOverride, "")
	l := testLedger(t)
	for _, spec := range []string{"s3://bkt-a/team", "s3://bkt-b/team"} {
		up := specStore(t, spec, newFakeS3()).accrualStore()
		r, err := up.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, up.saveAccrual(l, r.token), spec)
	}
	got, err := specStore(t, "s3://bkt-a/team", unreachableGetS3{newFakeS3()}).accrualStore().loadAccrual()
	require.NoError(t, err, "A's mirror is served")
	assert.True(t, got.mirror)
	sameLedger(t, l, got.ledger, "A's mirror")
}
