//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRetireCycleStates_KeepsAStateItCantRead pins #3170's review, round 3,
// for a ghostship agent's retire of a failed cycle's state: it read the
// state's last save again just before the removal (#1924 review round 4,
// L1), and removed the state whenever that read failed, for any reason. A
// state that became one no read can use in that gap, as one that lacks what
// every state records, isn't JSON, or can't be read, is kept as it is now,
// and the retire's error names it, with its file and the way on; its
// upload isn't recorded as unfinished, as the state stays.
func TestRetireCycleStates_KeepsAStateItCantRead(t *testing.T) {
	for _, d := range []struct {
		name string
		do   func(t *testing.T, path string)
	}{
		{"incomplete", func(t *testing.T, path string) {
			data, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err)
			var m map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &m))
			delete(m, "settings")
			data, err = json.Marshal(m)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))
		}},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}},
	} {
		t.Run(d.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p := retireParams1924(t, e, "gs-kept-3170")
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			state := &resume.UploadState{UploadID: id, StartTime: time.Now(), SourceDir: p.sourcePath, Bucket: p.bucket,
				Prefix: p.prefix, Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship, WriterID: p.writerID,
					TrackDeletes: new(false)}}
			require.NoError(t, resume.SaveState(state))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			t.Cleanup(func() { _ = os.Chmod(path, 0o600); _ = os.Remove(path) }) // a damaged state no removal takes
			ageStates1924(t, id)                                                 // saved more than retireQuietPeriod ago
			storeChunk1924(t, e, p, id)

			states, _, err := listFailedCycleStates()
			require.NoError(t, err)
			require.Len(t, states.of(p), 1)
			var before []byte
			// The damage comes between the listing of the states and the read
			// again before the removal, at the listing of the upload.
			hook := &saveDuringList{next: http.DefaultTransport, save: func() {
				d.do(t, path)
				fi, err := os.Stat(path)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(path, 0o600))
				before, err = os.ReadFile(path) // #nosec G304 -- the test's own state
				require.NoError(t, err)
				require.NoError(t, os.Chmod(path, fi.Mode().Perm()))
			}}
			p.s3Client = s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
				func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: hook} })
			list := filepath.Join(t.TempDir(), "unfinished-uploads.json")
			u, _, err := loadUnfinishedUploadsAt(list)
			require.NoError(t, err)

			retired, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u,
				time.Now(), resume.DeleteState)
			assert.Empty(t, retired, "the state isn't retired")
			require.Len(t, errs, 1, "the retire says it kept it: %v", errs)
			assert.ErrorContains(t, errs[0], "retire the resume state of failed cycle "+id+": kept the resume state of "+
				"upload "+id+", "+path+", as it is, not removed")
			assert.ErrorContains(t, errs[0], "`cargoship resume clean "+id+"` removes it", "the way on")
			require.NoError(t, os.Chmod(path, 0o600))
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err, "nothing removes it")
			assert.Equal(t, before, after, "nothing writes over it")
			assert.Empty(t, u.Uploads, "its upload isn't recorded as unfinished")
			saved, _, err := loadUnfinishedUploadsAt(list)
			require.NoError(t, err)
			assert.Empty(t, saved.Uploads, "in the list on disk either")
		})
	}
}
