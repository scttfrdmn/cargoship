//go:build unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// stallLocalStore makes the local budget store document at path a FIFO, so
// each read of the store blocks in its open, and then in its read, as a hung
// NFS mount's does, whatever a context says: a local store's reads take
// none. It returns reached, closed as the first read opens the FIFO, which
// then holds it, reading nothing, until the test ends, or release: then
// each read held gets nothing, and the store is a file of body again, or
// none for a nil body.
func stallLocalStore(t *testing.T, path string, body []byte) (reached <-chan struct{}, release func()) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	at := make(chan struct{})
	held := make(chan *os.File, 1)
	go func() {
		w, err := os.OpenFile(path, os.O_WRONLY, 0) // blocks until a reader opens it
		if err == nil {
			close(at)
		}
		held <- w
	}()
	var released bool
	release = func() {
		if released {
			return
		}
		released = true
		// A reader of its own, so the writer's open returns whether or not
		// the store's read reached it.
		r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)
		if w := <-held; w != nil {
			_ = w.Close() // the reads held get nothing: EOF
		}
		_ = r.Close()
		require.NoError(t, os.Remove(path))
		if body != nil {
			require.NoError(t, os.WriteFile(path, body, 0o600))
		}
	}
	t.Cleanup(release)
	return at, release
}

// TestAgentBudget_AGatesBoundEndsAReadThatIgnoresItsContext pins the #3090
// review, 1: the bound of a cycle's gate ended the context of the agent's
// budget store, which a local store's read doesn't take, so a hung NFS mount
// held the gate whatever the bound said. The read runs on its own now, and
// the gate gives up on it at its bound, ending the store's context, so the
// agent loads its manager again.
func TestAgentBudget_AGatesBoundEndsAReadThatIgnoresItsContext(t *testing.T) {
	shortGateBound(t, 200*time.Millisecond)
	path := filepath.Join(t.TempDir(), "budgets.json")
	b, mgr := localGatedBudget(t, path)
	reached, _ := stallLocalStore(t, path, nil)
	start := time.Now()
	err := b.readStore(context.Background(), mgr)
	took := time.Since(start)
	select {
	case <-reached:
	default:
		t.Fatal("the read never reached the store")
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the budget store didn't answer within 200ms, the bound of a cycle's budget gate")
	assert.Less(t, took, 5*time.Second, "the read held the gate past its bound")
	assert.GreaterOrEqual(t, took, cycleGateBound, "given up on only at its bound")
	assert.Error(t, b.ctx.Err(), "the store's context ends with it, so the manager is loaded again")
}

// TestAgentBudget_TheSignalEndsAGatesReadAtOnce: nothing is stored yet at
// the gate, so the agent's stop signal ends its read at once, well within
// its bound, a read that ignores its context too; the error wraps
// context.Canceled, so a --once run exits as the signal stopped it.
func TestAgentBudget_TheSignalEndsAGatesReadAtOnce(t *testing.T) {
	shortGateBound(t, time.Hour)
	path := filepath.Join(t.TempDir(), "budgets.json")
	b, mgr := localGatedBudget(t, path)
	reached, _ := stallLocalStore(t, path, nil)
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	go func() {
		<-reached
		sigterm()
	}()
	read := make(chan error, 1)
	go func() { read <- b.readStore(signal, mgr) }()
	select {
	case err := <-read:
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.Canceled), "a stopped agent's: %v", err)
		assert.Contains(t, err.Error(), "its read was cut short, as the agent is stopping")
	case <-time.After(5 * time.Second):
		t.Fatal("the signal didn't end the gate's read")
	}
	assert.Error(t, b.ctx.Err(), "the store's context ends with it")
}

// TestAgentBudget_AGatesBoundIsItsOwn: a test that shortens a record's
// bound, costRecordBound, doesn't bound its cycles' gates by it (#3050).
func TestAgentBudget_AGatesBoundIsItsOwn(t *testing.T) {
	shortBound(t, 10*time.Millisecond)
	shortGateBound(t, 300*time.Millisecond)
	path := filepath.Join(t.TempDir(), "budgets.json")
	b, mgr := localGatedBudget(t, path)
	stallLocalStore(t, path, nil)
	start := time.Now()
	require.Error(t, b.readStore(context.Background(), mgr))
	assert.GreaterOrEqual(t, time.Since(start), cycleGateBound, "costRecordBound ended a gate's read")
}

// TestAgentBudget_TheLoadAgainOfAHungLocalStoreIsGivenUpOn pins the #3090
// review, 1, for the load again that follows a gate's read given up on, or
// a record's bound (agentBudget.manager): it ended a context a local
// store's load doesn't take, so the next cycle's load held the agent on a
// hung NFS mount, past its signal too. The load is given up on now, at the
// signal at once, and at costRecordBound.
func TestAgentBudget_TheLoadAgainOfAHungLocalStoreIsGivenUpOn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal bool
		said   string
	}{
		{"the signal", true, "wasn't loaded again, as the agent is stopping"},
		{"the bound", false, "the budget store didn't answer within 200ms as it was loaded again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.signal {
				shortBound(t, time.Hour)
			} else {
				shortBound(t, 200*time.Millisecond)
			}
			path := filepath.Join(t.TempDir(), "budgets.json")
			t.Setenv("CARGOSHIP_BUDGET_STORE", path)
			b, _ := localGatedBudget(t, path)
			b.cancel() // as a record's bound ends it
			reached, _ := stallLocalStore(t, path, nil)
			ctx, sigterm := context.WithCancel(context.Background())
			defer sigterm()
			if tc.signal {
				go func() {
					<-reached
					sigterm()
				}()
			}
			loaded := make(chan error, 1)
			go func() {
				_, err := b.manager(ctx, io.Discard, false)
				loaded <- err
			}()
			select {
			case err := <-loaded:
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.said)
				assert.Contains(t, err.Error(), "after a cost record that didn't finish", "it names what ended the store")
				if tc.signal {
					assert.True(t, errors.Is(err, context.Canceled), "a stopped agent's: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the load again wasn't given up on")
			}
			select {
			case <-reached:
			default:
				t.Fatal("the load never reached the store")
			}
		})
	}
}

// TestAgentBudget_TheLoadAgainNamesTheGateThatGaveUp: after a gate gave up
// on its read of the store, the load again's errors name that, not a cost
// record, which didn't run; once a load again returns a manager, they name
// a record's bound again.
func TestAgentBudget_TheLoadAgainNamesTheGateThatGaveUp(t *testing.T) {
	shortGateBound(t, 100*time.Millisecond)
	path := filepath.Join(t.TempDir(), "budgets.json")
	b, mgr := localGatedBudget(t, path)
	_, release := stallLocalStore(t, path, nil)
	require.Error(t, b.readStore(context.Background(), mgr))
	release()

	errLoad := errors.New("cargoship-test: the load again")
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) { return nil, errLoad }
	var err error
	require.Eventually(t, func() bool { // once the read given up on returns (strandedErr)
		_, err = b.manager(context.Background(), io.Discard, false)
		return errors.Is(err, errLoad)
	}, 5*time.Second, 5*time.Millisecond, "the load again: %v", err)
	assert.Contains(t, err.Error(), "loading the budget store again, after a budget gate's read of it that didn't "+
		"finish within 100ms: ")

	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) { return gateManager(t, path), nil }
	_, err = b.manager(context.Background(), io.Discard, false)
	require.NoError(t, err)
	b.cancel() // as a record's bound ends it
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) { return nil, errLoad }
	_, err = b.manager(context.Background(), io.Discard, false)
	require.ErrorIs(t, err, errLoad)
	assert.Contains(t, err.Error(), "after a cost record that didn't finish within", "a record's bound again")
}

// TestAgentBudget_AStrandedReadIsTheStoresOnlyCall pins the #3090 review,
// round 3. A gate's read of a local store given up on, which a hung NFS
// mount doesn't return, left its goroutine, and the OS thread it blocks, and
// each later cycle's load of the store again was given up on and left one
// more, until the agent reached Go's limit of 10,000 threads and crashed.
// While the read is out, no other call of the store is started: cycles 2
// and 3 are refused at once, saying why, and naming the store, made safe to
// show. Once the read returns, given nothing, the next cycle loads the
// store, and its gate reads it.
func TestAgentBudget_AStrandedReadIsTheStoresOnlyCall(t *testing.T) {
	for _, name := range []string{"budgets.json", "budgets\x1b[2J.json"} {
		t.Run(termsafe.Line(name), func(t *testing.T) {
			record, gate := costRecordBound, cycleGateBound // an agent's own, for once the stall is over
			shortGateBound(t, 100*time.Millisecond)
			shortBound(t, 100*time.Millisecond) // a load again's, were one started
			path := filepath.Join(t.TempDir(), name)
			t.Setenv("CARGOSHIP_BUDGET_STORE", path)
			body := []byte(fmt.Sprintf(`{"version": %d, "project_budgets": {}}`, cost.StoreVersion))
			require.NoError(t, os.WriteFile(path, body, 0o600))
			b, mgr := localGatedBudget(t, path)
			var loads, loading atomic.Int64
			load := b.load
			b.load = func(ctx context.Context, warn io.Writer, ignore bool) (*cost.Manager, error) {
				if loads.Add(1) == 1 {
					time.Sleep(slowLoad) // as a loaded runner's first load after the stall (#3196)
				}
				loading.Add(1)
				defer loading.Add(-1)
				return load(ctx, warn, ignore)
			}
			_, release := stallLocalStore(t, path, body)

			err := b.readStore(context.Background(), mgr) // cycle 1's gate
			require.Error(t, err)
			assert.Contains(t, err.Error(), "didn't answer within 100ms")
			for cycle := 2; cycle <= 3; cycle++ {
				start := time.Now()
				_, err := b.manager(context.Background(), io.Discard, false)
				took := time.Since(start)
				require.Error(t, err, "cycle %d", cycle)
				assert.Contains(t, err.Error(), "the budget store's previous read, given up on after 100ms at ",
					"cycle %d", cycle)
				assert.Contains(t, err.Error(), "hasn't returned, so the store \""+termsafe.Line(path)+"\" may be hung",
					"cycle %d", cycle)
				assert.NotContains(t, err.Error(), "\x1b", "no escape reaches the terminal")
				assert.Less(t, took, 500*time.Millisecond, "cycle %d is refused at once", cycle)
			}
			assert.Zero(t, loads.Load(), "no load of the store started while the read was out")
			assert.Zero(t, loading.Load(), "none is out")

			// The stall is over, and the store answers as a healthy one does,
			// so its load and its gate's read get an agent's bounds back. Under
			// the 100 ms one, a loaded race runner's load took longer and was
			// given up on, and the next poll loaded again (#3196).
			shortBound(t, record)
			shortGateBound(t, gate)
			release()
			var got *cost.Manager
			require.Eventually(t, func() bool { // once the read given up on returns
				got, err = b.manager(context.Background(), io.Discard, false)
				return err == nil
			}, 5*time.Second, 5*time.Millisecond, "the next cycle loads the store: %v", err)
			require.NotNil(t, got)
			assert.NotSame(t, mgr, got, "a manager of its own: the read's late result isn't used")
			require.NoError(t, b.readStore(context.Background(), got), "and its gate reads it")
			assert.EqualValues(t, 1, loads.Load())
		})
	}
}

// TestAgentBudget_AStrandedCallHoldsTheAgentWhereverItsStoreResolves pins
// the #3090 review, round 4: round 3 kept a call stranded by its store's
// location, resolved again at each check, so a config that named another
// store, or one that didn't resolve, missed the call, and the next cycle
// started a call of its own. The agent waits on the call stranded, of any
// store: the next cycles are refused at once, naming the store the call
// was of, and start no load. Once it returns, the next cycle loads the
// store now configured, and its gate reads it.
func TestAgentBudget_AStrandedCallHoldsTheAgentWhereverItsStoreResolves(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resolve bool // the store now configured resolves
	}{
		{"the store configured moved", true},
		{"the store configured doesn't resolve", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, gate := costRecordBound, cycleGateBound // an agent's own, for once the stall is over
			shortGateBound(t, 100*time.Millisecond)
			shortBound(t, 100*time.Millisecond) // a load again's, were one started
			dir := t.TempDir()
			path := filepath.Join(dir, "budgets.json")
			t.Setenv("CARGOSHIP_BUDGET_STORE", path)
			body := []byte(fmt.Sprintf(`{"version": %d, "project_budgets": {}}`, cost.StoreVersion))
			require.NoError(t, os.WriteFile(path, body, 0o600))
			b, mgr := localGatedBudget(t, path)
			var loads atomic.Int64
			load := b.load
			b.load = func(ctx context.Context, warn io.Writer, ignore bool) (*cost.Manager, error) {
				if loads.Add(1) == 1 {
					time.Sleep(slowLoad) // as a loaded runner's first load after the stall (#3196)
				}
				return load(ctx, warn, ignore)
			}
			_, release := stallLocalStore(t, path, body)
			require.Error(t, b.readStore(context.Background(), mgr)) // cycle 1's gate: stranded

			moved := filepath.Join(dir, "moved", "budgets.json")
			if tc.resolve {
				require.NoError(t, gateManager(t, moved).SetProjectBudget("p-moved", 100, 0, 0.8, 0.8))
				t.Setenv("CARGOSHIP_BUDGET_STORE", moved)
			} else {
				t.Setenv("CARGOSHIP_BUDGET_STORE", "gs://cargoship-test-3090/budgets")
			}
			for cycle := 2; cycle <= 3; cycle++ {
				start := time.Now()
				_, err := b.manager(context.Background(), io.Discard, false)
				took := time.Since(start)
				require.Error(t, err, "cycle %d is refused", cycle)
				assert.Contains(t, err.Error(), "hasn't returned, so the store \""+termsafe.Line(path)+"\" may be hung",
					"cycle %d names the store the call was of", cycle)
				assert.Less(t, took, 500*time.Millisecond, "cycle %d is refused at once", cycle)
			}
			assert.Zero(t, loads.Load(), "no second call started")

			// The stall is over, and the store answers as a healthy one does,
			// so its load and its gate's read get an agent's bounds back. Under
			// the 100 ms one, a loaded race runner's load took longer and was
			// given up on, and the next poll loaded again (#3196).
			shortBound(t, record)
			shortGateBound(t, gate)
			release()
			var (
				got *cost.Manager
				err error
			)
			require.Eventually(t, func() bool { // once the read given up on returns
				got, err = b.manager(context.Background(), io.Discard, false)
				return err == nil || !strings.Contains(err.Error(), "hasn't returned")
			}, 5*time.Second, 5*time.Millisecond, "the next cycle loads: %v", err)
			assert.EqualValues(t, 1, loads.Load(), "one load, of the store now configured")
			if !tc.resolve {
				require.Error(t, err, "the store now configured doesn't resolve")
				assert.Contains(t, err.Error(), "gs://cargoship-test-3090/budgets")
				return
			}
			require.NoError(t, err)
			_, ok := got.ProjectBudget("p-moved")
			assert.True(t, ok, "the manager is the moved store's")
			require.NoError(t, b.readStore(context.Background(), got), "and its gate reads it")
		})
	}
}
