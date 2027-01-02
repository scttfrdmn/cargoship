//go:build integration && unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3018: an upload stopped by SIGINT during its first chunk, whose chunk
// write S3 never answered, said it "stored data", and its reservation named
// no location, so its warning, a refusal and `budget status` said
// `s3://BUCKET/PREFIX`. The release rule then had no way out: a first dry
// run that finds nothing was taken for a wrong URL.

// budgetStore3018 points the budget store at a fresh local file, or, with
// s3Store, at a fresh s3:// store in e's bucket.
func budgetStore3018(t *testing.T, e *uploadEmulator, s3Store bool) {
	t.Helper()
	if s3Store {
		useS3BudgetStore(t, e)
		return
	}
	useBudgetStore(t)
}

// reservations3018 is the budget gate's reservations in the test's budget
// store, local or S3.
func reservations3018(t *testing.T) []cost.GateReservation {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	held, err := mgr.GateReservations("", true)
	require.NoError(t, err)
	return held
}

func TestUpload_StoppedInItsFirstChunk_SaysItMayHaveStoredData(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			budgetStore3018(t, e, s3Store)
			runBudgetCmd(t, "set", "lab", "--cost", "1000")
			prefix := fmt.Sprintf("first-chunk-3018-%v", s3Store)
			location := cost.UploadLocation(e.bucket, prefix)

			// The first chunk write is held, its body read, and never
			// answered: the run sent it, and S3 stores nothing of it. While
			// it is held, the store's reservation is what a run killed
			// then leaves.
			var once sync.Once
			var atStart []cost.GateReservation
			var atStartErr error
			held := make(chan struct{})
			useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPut {
					return false
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return true // the client went while it was sending
				}
				once.Do(func() {
					mgr, err := loadCostManager(context.Background())
					if err == nil {
						atStart, err = mgr.GateReservations("", true)
					}
					atStartErr = err
					close(held)
				})
				select {
				case <-r.Context().Done():
				case <-time.After(30 * time.Second):
					http.Error(w, "cargoship-test 3018: the held chunk write outlived the run", http.StatusServiceUnavailable)
				}
				return true
			}))

			keep := make(chan os.Signal, 1)
			signal.Notify(keep, syscall.SIGINT)
			defer signal.Stop(keep)
			type ran struct {
				out string
				err error
			}
			done := make(chan ran, 1)
			go func() {
				out, err := gatedUpload(t, e, randomSource(t, 12, 1<<20), prefix, "--project", "lab", "--direct-upload=false")
				done <- ran{out, err}
			}()
			select {
			case <-held:
			case r := <-done:
				t.Fatalf("the run ended before its chunk write was held: %v\n%s", r.err, r.out)
			case <-time.After(60 * time.Second):
				t.Fatal("no chunk write was held")
			}
			require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
			var r ran
			select {
			case r = <-done:
			case <-time.After(90 * time.Second):
				t.Fatal("the run did not return once it was stopped")
			}
			var interrupted *InterruptedError
			require.True(t, errors.As(r.err, &interrupted), "want an interrupted upload: %v\n%s", r.err, r.out)
			assert.Equal(t, ExitInterrupted, ExitCode(r.err))
			id := interrupted.UploadID
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			require.Empty(t, e.keys(t, prefix+"/uploads/"+id), "S3 stores nothing of the run")

			t.Run("its reservation names its location from the start", func(t *testing.T) {
				require.NoError(t, atStartErr)
				require.Len(t, atStart, 1)
				assert.Equal(t, location, atStart[0].Location, "a run killed then leaves its location")
			})
			url := shellarg.Quote(location + "/uploads/" + id)
			mayHave := "upload " + id + " may have stored data that no record counts"
			t.Run("the run's warning", func(t *testing.T) {
				assert.Contains(t, r.out, mayHave)
				assert.NotContains(t, r.out, "upload "+id+" stored data")
				assert.NotContains(t, r.out, "s3://BUCKET/PREFIX")
				assert.Contains(t, r.out, "`cargoship delete "+url+" --dry-run`")
				assert.Contains(t, r.out, "15 minutes after its run stopped")
			})
			held3018 := reservations3018(t)
			require.Len(t, held3018, 1)
			assert.Equal(t, id, held3018[0].UploadID)
			assert.Equal(t, location, held3018[0].Location)
			assert.True(t, held3018[0].Unconfirmed, "its run stored nothing that S3 answered as stored")
			t.Run("budget status", func(t *testing.T) {
				stdout, _, err := runSplit(t, "budget", "status", "lab")
				require.NoError(t, err)
				assert.Contains(t, stdout, "may have stored data no record counts")
				assert.NotContains(t, stdout, "s3://BUCKET/PREFIX")
				assert.Contains(t, stdout, "`cargoship delete "+url+" --dry-run`")
			})
			t.Run("another host's gate", func(t *testing.T) {
				refusal := otherHostsRefusal(t, "lab")
				assert.Contains(t, refusal, "may have stored data no record counts")
				assert.NotContains(t, refusal, "s3://BUCKET/PREFIX")
				assert.Contains(t, refusal, "`cargoship delete "+url+" --dry-run`")
				assert.True(t, strings.Contains(refusal, "15 minutes after its run stopped"), refusal)
			})
			// The release rule's premise: delete's dry run at the URL the
			// reservation records says nothing is stored, word for word.
			t.Run("delete's dry run at its location", func(t *testing.T) {
				out, err := runOut(t, NewDeleteCmd(), location+"/uploads/"+id, "--region", testRegion, "--dry-run")
				require.Error(t, err, out)
				assert.ErrorContains(t, err, "nothing else is stored under its uploads/"+id+"/; check the upload ID and the prefix")
			})
			t.Run("released, once the dry run says so", func(t *testing.T) {
				runBudgetCmd(t, "set", "lab", "--cost", "1000")
				out, err := runOut(t, NewBudgetCmd(), "release", id)
				require.NoError(t, err, out)
				assert.Empty(t, reservations3018(t))
			})
		})
	}
}
