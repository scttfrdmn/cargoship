package cost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// The budget gate's fail-closed contract (#1475, #1768's): a cost budget is
// enforced on the accrual ledger, so while the ledger can't be used an
// upload a cost budget applies to is refused, naming why. With no cost limit
// nothing is enforced on the ledger, so nothing is refused for it.

// unusableLedger is a way the accrual ledger can't be used: open makes a
// store, sets its budgets with set through a manager that can use it
// (usable), and returns a manager on the store that can't (down).
type unusableLedger struct {
	name  string
	open  func(t *testing.T, set func(*Manager)) (usable, down *Manager)
	cause error
	says  []string
}

// unusableLedgers is each way: the store denied the ledger, only the local
// mirror could be read, a newer cargoship wrote it, and it can't be parsed.
func unusableLedgers() []unusableLedger {
	ctx := context.Background()
	quiet := func() *bytes.Buffer { return &bytes.Buffer{} }
	s3Pair := func(t *testing.T, down func(*fakeS3) s3API, set func(*Manager)) (*Manager, *Manager) {
		t.Helper()
		isolateBudgetStore(t)
		f := newFakeS3()
		mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
		up := testManager(t, newS3Store(ctx, f, "test-bucket", ".cargoship/", &mirror), quiet())
		set(up)
		// Another project's upload saves the ledger, and so writes its
		// mirror.
		require.NoError(t, up.RecordCompletedUploadByClass(ctx, "o", twoClassUsage[:1], "us-east-1", "o", "other", nil))
		return up, testManager(t, newS3Store(ctx, down(f), "test-bucket", ".cargoship/", &mirror), quiet())
	}
	localPair := func(t *testing.T, doc string, set func(*Manager)) (*Manager, *Manager) {
		t.Helper()
		store, sibling := localTestStore(t)
		up := testManager(t, store, quiet())
		set(up)
		require.NoError(t, os.WriteFile(sibling, []byte(doc), 0o600))
		return up, testManager(t, store, quiet())
	}
	return []unusableLedger{
		{
			name: "denied",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return s3Pair(t, func(f *fakeS3) s3API { return deniedS3{s3API: f, get: true} }, set)
			},
			cause: errAccrualAccessDenied,
			says:  []string{"s3:GetObject", "arn:aws:s3:::test-bucket/.cargoship/accrual/*"},
		},
		{
			name: "the local mirror",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				up, down := s3Pair(t, func(f *fakeS3) s3API { return unreachableAccrualS3{f} }, set)
				require.True(t, down.accrualBook().mirror, "the mirror was read")
				return up, down
			},
			cause: errAccrualFromMirror,
			says:  []string{"local mirror, which may be stale", "a budget isn't enforced on a copy that may be stale, so retry once the store can be reached"},
		},
		{
			name: "a newer format",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return localPair(t, `{"format": 3}`, set)
			},
			cause: errAccrualNewerFormat,
			says:  []string{"upgrade cargoship"},
		},
		{
			name: "corrupt",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return localPair(t, `{"format": 1, "entries": [`, set)
			},
			cause: ErrBudgetStoreCorrupt,
			says:  []string{"the accrual ledger is corrupt: "},
		},
	}
}

// TestCheckWindowBudgets_FailsClosed: while the accrual ledger can't be used,
// each cost budget that applies to an upload, the project's or the global
// one, refuses it, naming why; the same budgets on a ledger it can use let
// it through. A volume quota alone, another project's cost budget, or no
// budget refuses nothing: the volume quota is the records' (CheckBudgets).
func TestCheckWindowBudgets_FailsClosed(t *testing.T) {
	budgets := []struct {
		name    string
		set     func(t *testing.T, m *Manager)
		refused bool
	}{
		{"a project cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8)) }, true},
		{"a project cost budget and volume quota", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 500, 0.8, 0.8)) }, true},
		{"a global cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.8)) }, true},
		{"a project volume quota alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8)) }, false},
		{"a global volume quota alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(0, 500, 0.8, 0.8)) }, false},
		{"another project's cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("other", 1000, 0, 0.8, 0.8)) }, false},
		{"no budget", func(*testing.T, *Manager) {}, false},
	}
	load := []NewUpload{gatedUpload(config.StorageClassStandard, gib, 10)}
	for _, ledger := range unusableLedgers() {
		t.Run(ledger.name, func(t *testing.T) {
			for _, b := range budgets {
				t.Run(b.name, func(t *testing.T) {
					up, down := ledger.open(t, func(m *Manager) { b.set(t, m) })
					require.NoError(t, up.CheckWindowBudgets("p", load), "a ledger it can use lets the upload through")
					for name, err := range map[string]error{"an upload": down.CheckWindowBudgets("p", load), "no load": down.CheckWindowBudgets("p")} {
						if !b.refused {
							assert.NoError(t, err, name)
							continue
						}
						var unenforceable *BudgetUnenforceableError
						require.True(t, errors.As(err, &unenforceable), "%s: got %v", name, err)
						assert.ErrorIs(t, err, ledger.cause, name)
						assert.Contains(t, err.Error(), "the cost budget can't be enforced: ", name)
						for _, want := range ledger.says {
							assert.Contains(t, err.Error(), want, name)
						}
					}
				})
			}
		})
	}
}

// TestCheckWindowBudgets_TheDearestClass: a load that can land in more than
// one class (--auto-tier, #1443) is priced at the class whose cost in the
// window is the most, whichever order the classes come in. In a lifetime
// window 100 GiB of STANDARD is a month of it, $1.84 net, and of
// DEEP_ARCHIVE 180 days, about $0.47: a $1 budget is between them.
func TestCheckWindowBudgets_TheDearestClass(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, m.SetProjectBudget("p", 1, 0, 0.8, 0.8))
	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	std := gatedUpload(config.StorageClassStandard, 100*gib, 1)
	deep := gatedUpload(config.StorageClassDeepArchive, 100*gib, 1)

	require.NoError(t, m.CheckWindowBudgets("p", []NewUpload{deep}), "DEEP_ARCHIVE alone is under the budget")
	for name, alts := range map[string][]NewUpload{"the dearest last": {deep, std}, "the dearest first": {std, deep}} {
		var over *BudgetExceededError
		require.True(t, errors.As(m.CheckWindowBudgets("p", alts), &over), name)
		p, err := m.AccrualLedger().ProjectWindow(over.Projection.Window, "p", false, over.Projection.At, std)
		require.NoError(t, err)
		assert.InDelta(t, p.Total().NetCost, over.ProjectedSpend, 1e-12, "%s: priced as STANDARD", name)
	}
}

// TestCheckWindowBudgets_ALifetimeWindowCountsExistingMinimums: in a
// lifetime window, data already stored is projected to its minimum storage
// duration's end where that is past the month ahead, as the upload being
// gated is (#1987 review I1). Projected only a month ahead, a $1 lifetime
// budget let one 100 GiB DEEP_ARCHIVE upload a day through for days 0 to 3,
// committing $2.02 no delete could avoid, twice the budget: each upload's
// 180 days were counted on the day it was gated, and a month of them from
// the next day on. GLACIER and GLACIER_IR's 90 days leaked the same way.
// Now what the uploads that pass commit stays within the budget.
func TestCheckWindowBudgets_ALifetimeWindowCountsExistingMinimums(t *testing.T) {
	tests := []struct {
		class config.StorageClass
		bytes int64
		// passed is the days whose upload passes, of the first ten.
		passed []int
		// says is in the first refusal: the latest end existing data is
		// kept to, the minimum's end of the last upload that passed.
		says string
	}{
		{config.StorageClassDeepArchive, 100 * gib, []int{0}, "as late as 2027-07-14 12:00 UTC"},
		{config.StorageClassGlacier, 10 * gib, []int{0, 1, 2, 3, 4, 5, 6}, "as late as 2027-04-21 12:00 UTC"},
		{config.StorageClassGlacierIR, 10 * gib, []int{0, 1, 2, 3, 4, 5, 6}, "as late as 2027-04-21 12:00 UTC"},
	}
	for _, tt := range tests {
		t.Run(string(tt.class), func(t *testing.T) {
			g := windowGate{project: "p", window: Window{Type: WindowLifetime}, budget: 1, currency: "USD"}
			var l AccrualLedger
			var passed []int
			var committed float64
			var refusal string
			for d := range 10 {
				at := projectedAt.AddDate(0, 0, d)
				u := gatedUpload(tt.class, tt.bytes, 1)
				err := g.check(l, at, [][]NewUpload{{u}}, nil)
				if err != nil {
					var over *BudgetExceededError
					require.True(t, errors.As(err, &over), "day %d: %v", d, err)
					if refusal == "" {
						refusal = over.Error()
					}
					continue
				}
				passed = append(passed, d)
				e, err := u.entry(at)
				require.NoError(t, err)
				e.ID, e.Project = fmt.Sprintf("up-%d", d), "p"
				l.Entries = append(l.Entries, e)
				committed += e.Cost(e.Start, e.minimumEnd()).Total().NetCost
			}
			assert.Equal(t, tt.passed, passed, "the days whose upload passed")
			assert.LessOrEqual(t, committed, g.budget, "what the uploads that passed commit")
			assert.Contains(t, refusal, "existing data, kept a month, to ")
			assert.Contains(t, refusal, ", or to its minimum storage duration's end where that is later, "+tt.says)
		})
	}

	// Data stored alone over the budget reaches it by the latest end it is
	// kept to: 5 January + 180 days.
	t.Run("existing data alone", func(t *testing.T) {
		g := windowGate{project: "p", window: Window{Type: WindowLifetime}, budget: 1, currency: "USD"}
		l := AccrualLedger{Entries: []AccrualEntry{minEntry("deep", "p", config.StorageClassDeepArchive, 1024*gib, 1, day(2027, 1, 5))}}
		err := g.check(l, projectedAt, nil, nil)
		var over *BudgetExceededError
		require.True(t, errors.As(err, &over), "got %v", err)
		assert.Contains(t, err.Error(), "existing data alone reaches ")
		assert.Contains(t, err.Error(), " by 2027-07-04 00:00 UTC, so every upload is refused")
	})
}

// budgetsDownS3 fails the budget store's listing with *err while it is set:
// credentials without s3:ListBucket, or a listing that can't reach S3. The
// accrual ledger, read by key, is still served, so only the budgets come
// from the local mirror.
type budgetsDownS3 struct {
	s3API
	err *error
}

func (b budgetsDownS3) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if *b.err != nil {
		return nil, *b.err
	}
	return b.s3API.ListObjectsV2(ctx, in, opts...)
}

// TestCheckWindowBudgets_BudgetsFromTheMirror: when the budgets themselves
// were read from the local mirror, the S3 store having refused or failed
// the read, a cost budget that applies refuses the upload, naming the
// cause, as an accrual ledger read from the mirror does (#1987 review I2).
// The mirror may be stale: a budget lowered since was enforced at its old
// limit. It holds for a manager loaded then and one that reloads then, and
// a reload once S3 can be read lets the upload through again. A volume
// quota alone, or no budget, refuses nothing for it.
func TestCheckWindowBudgets_BudgetsFromTheMirror(t *testing.T) {
	ctx := context.Background()
	causes := []struct {
		name   string
		err    error
		says   []string
		advice string
	}{
		{"denied", accessDenied(), []string{"AccessDenied"}, "s3:ListBucket"},
		{"unreachable", errors.New("dial tcp: no route to host"), []string{"no route to host"}, "retry once S3 can be read"},
	}
	budgets := []struct {
		name    string
		set     func(t *testing.T, m *Manager)
		refused bool
	}{
		{"a project cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8)) }, true},
		{"a global cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.8)) }, true},
		{"a project volume quota alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8)) }, false},
		{"no budget", func(*testing.T, *Manager) {}, false},
	}
	load := []NewUpload{gatedUpload(config.StorageClassStandard, gib, 10)}
	for _, cause := range causes {
		for _, b := range budgets {
			t.Run(cause.name+"/"+b.name, func(t *testing.T) {
				isolateBudgetStore(t)
				var down error
				client := budgetsDownS3{s3API: newFakeS3(), err: &down}
				mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
				open := func() *Manager {
					return testManager(t, newS3Store(ctx, client, "test-bucket", ".cargoship/", &mirror), &bytes.Buffer{})
				}
				up := open()
				b.set(t, up)
				// Another project's upload saves the store, and so writes its
				// mirror.
				require.NoError(t, up.RecordCompletedUploadByClass(ctx, "o", twoClassUsage[:1], "us-east-1", "o", "other", nil))
				require.NoError(t, up.CheckWindowBudgets("p", load), "budgets read from S3")

				down = cause.err
				loaded := open()
				require.NoError(t, up.Reload(), "the mirror is served")
				for name, m := range map[string]*Manager{"loaded": loaded, "reloaded": up} {
					err := m.CheckWindowBudgets("p", load)
					assert.ErrorIs(t, m.BudgetsFromMirror(), errBudgetsFromMirror, "%s: for budget status and list", name)
					if !b.refused {
						assert.NoError(t, err, name)
						continue
					}
					var unenforceable *BudgetUnenforceableError
					require.True(t, errors.As(err, &unenforceable), "%s: got %v", name, err)
					assert.ErrorIs(t, err, errBudgetsFromMirror, name)
					assert.Contains(t, err.Error(), "the cost budget can't be enforced: ", name)
					assert.Contains(t, err.Error(), "local mirror, which may be stale", name)
					assert.Contains(t, err.Error(), cause.advice, name)
					for _, want := range cause.says {
						assert.Contains(t, err.Error(), want, name)
					}
				}

				down = nil
				require.NoError(t, up.Reload())
				assert.NoError(t, up.CheckWindowBudgets("p", load), "budgets read from S3 again")
				assert.NoError(t, up.BudgetsFromMirror())
			})
		}
	}
}

// flakyAccrualS3 fails the accrual ledger's reads (get) or writes (put) with
// a network error, which is none of the problems the gate names.
type flakyAccrualS3 struct {
	s3API
	get, put bool
}

func (f flakyAccrualS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if f.get && strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return f.s3API.GetObject(ctx, in, opts...)
}

func (f flakyAccrualS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if f.put && strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return f.s3API.PutObject(ctx, in, opts...)
}

// TestAccrualBook_TheWarningSaysWhatTheGateDoes: the warning for an accrual
// ledger that couldn't be read or saved, for a reason that is none of the
// named problems, says what the gate then does (#1987 review). One that
// couldn't be read refuses an upload a cost budget applies to, and the
// warning said budgets were enforced on the ledger as last read; one that
// couldn't be saved is enforced on as last read, with this process's
// entries. One read from the local mirror isn't saved, and refuses.
func TestAccrualBook_TheWarningSaysWhatTheGateDoes(t *testing.T) {
	ctx := context.Background()
	load := []NewUpload{gatedUpload(config.StorageClassStandard, gib, 10)}
	tests := []struct {
		name   string
		client func(f *fakeS3) s3API
		// mirrored is whether the store has a local mirror, which a read
		// that fails is served from.
		mirrored, refused bool
		says              []string
		not               string
	}{
		{"a read that fails", func(f *fakeS3) s3API { return flakyAccrualS3{s3API: f, get: true} }, false, true,
			[]string{"the accrual ledger couldn't be read, so a cost budget can't be enforced", "is refused", "--ignore-budget"}, "as last read"},
		{"a save that fails", func(f *fakeS3) s3API { return flakyAccrualS3{s3API: f, put: true} }, false, false,
			[]string{"the accrual ledger couldn't be saved", "a cost budget is enforced on it as last read, with this process's entries"}, "is refused"},
		{"a read from the mirror", func(f *fakeS3) s3API { return unreachableAccrualS3{f} }, true, true,
			[]string{"the store was read from its local mirror, which may be stale, so the accrual ledger isn't saved", "is refused until the store can be reached"},
			"as last read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateBudgetStore(t)
			f := newFakeS3()
			var mirror *localStore
			if tt.mirrored {
				mirror = &localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
			}
			set := testManager(t, newS3Store(ctx, f, "test-bucket", ".cargoship/", mirror), &bytes.Buffer{})
			require.NoError(t, set.SetProjectBudget("p", 1000, 0, 0.8, 0.8))
			// Another project's upload saves the ledger, and so writes its
			// mirror.
			require.NoError(t, set.RecordCompletedUploadByClass(ctx, "x", twoClassUsage[:1], "us-east-1", "x", "other", nil))

			var log bytes.Buffer
			m := testManager(t, newS3Store(ctx, tt.client(f), "test-bucket", ".cargoship/", mirror), &log)
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "o", twoClassUsage[:1], "us-east-1", "o", "p", nil), "the upload records")
			err := m.CheckWindowBudgets("p", load)
			if tt.refused {
				var unenforceable *BudgetUnenforceableError
				assert.True(t, errors.As(err, &unenforceable), "got %v", err)
			} else {
				assert.NoError(t, err)
			}
			for _, want := range tt.says {
				assert.Contains(t, log.String(), want)
			}
			assert.NotContains(t, log.String(), tt.not)
		})
	}
}

// TestCheckWindowBudgets_TheGlobalBudgetWhenTheProjectsPasses: an upload
// under its project's cost budget is still checked against the global one,
// and refused as over it (#1987 review I3). 100 GiB of STANDARD is a month
// of it in a lifetime window, $1.84 net: under the project's $1000, over the
// global $1.
func TestCheckWindowBudgets_TheGlobalBudgetWhenTheProjectsPasses(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	// #2445: the store's clock is pinned at the start of a month. The global
	// window is monthly, and the gate projects the upload to its end: on the
	// wall clock, the rest of the month that held the run, which from about
	// the 15th of a 31-day month projected under the $1 budget.
	at := day(2027, 1, 1)
	pinAccrualClock(t, m, at)
	require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8))
	require.NoError(t, m.SetGlobalBudget(1, 0, 0.8, 0.8))
	load := []NewUpload{gatedUpload(config.StorageClassStandard, 100*gib, 1)}

	var over *BudgetExceededError
	require.True(t, errors.As(m.CheckWindowBudgets("p", load), &over), "refused")
	assert.Equal(t, "global", over.BudgetType)
	assert.Equal(t, "", over.ProjectID)
	assert.InDelta(t, 1.0, over.MaxBudget, 1e-12)
	assert.Contains(t, over.Error(), "global budget exceeded")
	require.NotNil(t, over.Projection)
	assert.Equal(t, Window{Type: WindowMonthly, Start: at, End: day(2027, 2, 1)}, over.Projection.Window)
	want := monthOf(config.StorageClassStandard, 100*gib, 1).NetCost + load[0].OneTime.NetCost
	assert.InDelta(t, want, over.ProjectedSpend, 1e-9, "January's whole month of it, and its one-time cost")

	require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.8))
	assert.NoError(t, m.CheckWindowBudgets("p", load), "under both")
}

// TestCheckWindowBudgets_TheCommandsItNamesAreQuoted: a refusal names the
// commands that let an upload through, with the project ID quoted for a
// shell where it needs it, so each can be pasted as it is (#1987 review).
// They named "cargoship budget set my project", which sets project "my".
// Round 3: each is on its own line, not in prose quotes, and the project ID
// follows "--", since one may start with "-", which would read as a flag.
func TestCheckWindowBudgets_TheCommandsItNamesAreQuoted(t *testing.T) {
	ended := &BudgetWindowEndedError{ProjectID: "my project", Window: Window{Type: WindowFixed, Start: day(2027, 1, 1), End: day(2027, 2, 1)}}
	assert.Contains(t, ended.Error(), "\n  cargoship budget set --period monthly -- 'my project'\n")
	assert.Contains(t, ended.Error(), "\n  cargoship budget set --period lifetime -- 'my project'")
	assert.NotContains(t, ended.Error(), "'cargoship", "not in prose quotes")

	dash := &BudgetWindowEndedError{ProjectID: "-x", Window: ended.Window}
	assert.Contains(t, dash.Error(), "\n  cargoship budget set --period monthly -- -x\n", "a leading - isn't read as a flag")
	global := &BudgetWindowEndedError{Window: ended.Window}
	assert.Contains(t, global.Error(), "\n  cargoship budget set --global --period monthly\n")

	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, m.SetProjectBudget("it's mine", 1, 0, 0.8, 0.8))
	_, err := m.UpdateProjectBudget("it's mine", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	err = m.CheckWindowBudgets("it's mine", []NewUpload{gatedUpload(config.StorageClassStandard, 100*gib, 1)})
	var over *BudgetExceededError
	require.True(t, errors.As(err, &over), "got %v", err)
	// #2046: quoted for the platform's shell, POSIX or PowerShell.
	itsMine, eqP := `'it'\''s mine'`, "'=p'"
	if runtime.GOOS == "windows" {
		itsMine, eqP = "'it''s mine'", "=p"
	}
	assert.Contains(t, err.Error(), "\n  cargoship budget set --period monthly -- "+itsMine)
	assert.NotContains(t, err.Error(), "'cargoship", "not in prose quotes")

	plain := &BudgetWindowEndedError{ProjectID: "genomics-2026", Window: ended.Window}
	assert.Contains(t, plain.Error(), "\n  cargoship budget set --period monthly -- genomics-2026\n", "an ID the shell takes as it is")

	// Existing data alone over the budget names the command that raises it.
	g := windowGate{project: "=p", window: Window{Type: WindowLifetime}, budget: 1, currency: "USD"}
	l := AccrualLedger{Entries: []AccrualEntry{minEntry("deep", "=p", config.StorageClassDeepArchive, 1024*gib, 1, day(2027, 1, 5))}}
	err = g.check(l, projectedAt, nil, nil)
	require.True(t, errors.As(err, &over), "got %v", err)
	assert.Contains(t, err.Error(), "or raise the budget:\n  cargoship budget set --cost USD -- "+eqP+"\n",
		"a leading = is quoted for zsh, and taken as it is by PowerShell")
}
