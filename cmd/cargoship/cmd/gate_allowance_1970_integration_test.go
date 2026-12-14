//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// randomBodies is n bodies of size random bytes, which zstd can't compress,
// so what S3 stores of them in chunks is their bytes and the archive's own
// overhead.
func randomBodies(t *testing.T, n, size int) [][]byte {
	t.Helper()
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size)
		_, err := rand.Read(out[i])
		require.NoError(t, err)
	}
	return out
}

// randomTree writes randomBodies(n, size) as files of a new tree.
func randomTree(t *testing.T, n, size int) string {
	t.Helper()
	src := t.TempDir()
	for i, body := range randomBodies(t, n, size) {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("r%05d.bin", i)), body, 0o600))
	}
	return src
}

// gatedUploadOf runs `cargoship upload` of src to prefix with the budget gate
// on, as e.upload runs it with the gate off.
func (e *uploadEmulator) gatedUploadOf(t *testing.T, src, prefix string, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	if err := c.Execute(); err != nil {
		return fmt.Errorf("%w\n%s", err, out.String())
	}
	return nil
}

// storedUnder is what S3 stores of the data under prefix: its data objects'
// bytes, and how many there are.
func (e *uploadEmulator) storedUnder(t *testing.T, prefix string) (bytes, objects int64) {
	t.Helper()
	for _, c := range e.storedByClass(t, prefix) {
		bytes += c.bytes
		objects += c.objects
	}
	return bytes, objects
}

// gateCase is an operation the budget gate prices: gb and files are the
// bytes, in GiB, and the files it has left to store, which the gate prices,
// and members, when set, the pipeline.ArchiveMembers it prices them with;
// gated runs it with the gate on, and open, when set, with the gate off.
type gateCase struct {
	gb          float64
	files       int64
	members     pipeline.ArchiveMembers
	stored      *budgetLoad // a resume's: what its interrupted run stored (#2199)
	gated, open func() error
}

// TestGates_PriceTheArchivesOverhead pins #1970: the budget gate priced a
// chunked upload's storage on its files' bytes, though S3 stores each file
// in a tar archive, with a header and padding, and each archive's end blocks
// and zstd's headers. For files that don't compress that is more than their
// bytes, and for many tiny files much more, so the gate let through an upload
// that the budget couldn't hold. Each gate adds an allowance for the
// archive's overhead (budgetLoad.members), so what it projects is at least
// what the upload stores: for many tiny files, and for one large one.
//
// The budget is set between the cost of the files' bytes and that of their
// bytes with a tar header each, the least the archive adds, so each gate
// refuses only with an allowance for it. Where the members it prices are
// known, its projection is checked against them. And for upload, what it
// projected is compared with what S3 stores of the upload once it runs with
// the gate off, for many tiny files and for one large one (the pipeline's own
// pin, TestArchiveAllowance_BoundsWhatAChunkedUploadStores, compares the
// allowance with what each kind of chunk stores).
func TestGates_PriceTheArchivesOverhead(t *testing.T) {
	const project = "gate-allowance-1970"
	// tree is a gateCase of src, a tree the operation stores whole.
	tree := func(t *testing.T, src string, gated, open func() error) gateCase {
		files, err := os.ReadDir(src)
		require.NoError(t, err)
		return gateCase{gb: treeGB(t, src), files: int64(len(files)), members: treeMembers(t, src), gated: gated, open: open}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, e *uploadEmulator, prefix string) gateCase
	}{
		{name: "upload, many tiny files", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			src := randomTree(t, 1200, 64)
			return tree(t, src, func() error { return e.gatedUploadOf(t, src, prefix, "--project", project) },
				func() error { _, err := e.upload(t, src, prefix, "--project", project); return err })
		}},
		{name: "upload, one large file", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			src := randomTree(t, 1, 24<<20)
			return tree(t, src, func() error { return e.gatedUploadOf(t, src, prefix, "--project", project) },
				func() error { _, err := e.upload(t, src, prefix, "--project", project); return err })
		}},
		{name: "create upload", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			src := randomTree(t, 1200, 64)
			return tree(t, src,
				func() error { _, err := e.createUpload(t, src, "--prefix", prefix, "--project", project); return err }, nil)
		}},
		{name: "sync", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			src := randomTree(t, 1200, 64)
			return tree(t, src, func() error { return runSyncCmd(t, e, src, prefix, "--project", project) }, nil)
		}},
		{name: "a ghostship cycle", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			src := randomTree(t, 1200, 64)
			return tree(t, src, func() error {
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				abs, err := filepath.Abs(src)
				require.NoError(t, err)
				_, err = runOneSync(context.Background(), syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix,
					sourcePath: abs, region: testRegion, writerID: "w-1970", projectID: project, storageClass: "STANDARD",
					shardCount: 2, shardStrategy: "round-robin", costMgr: mgr})
				return err
			}, nil)
		}},
		{name: "resume", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			// What the interrupted run left: the gate prices the rest.
			id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, interruptedSource(t), prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = project })
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			left := state.TotalFiles - state.CompletedFiles
			return gateCase{gb: float64(state.TotalBytes-state.CompletedBytes) / (1 << 30), files: left,
				members: resumeGateMembers(t, state), stored: resumeGateStored(t, state),
				gated: func() error { out, err := runResumeCmd(t, id); return wrapOut(err, out) }}
		}},
		{name: "migrate", setup: func(t *testing.T, e *uploadEmulator, prefix string) gateCase {
			files := map[string]string{}
			var n int64
			for i, body := range randomBodies(t, 1200, 64) {
				files[fmt.Sprintf("legacy/r%05d.bin", i)] = string(body)
				n += int64(len(body))
			}
			key := fmt.Sprintf("legacy/gate-1970-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, files)
			// The members are the extracted tree's, under a directory the
			// migration makes (pkg/migration's TestMigrate_BeforeUploadGatesTheUpload).
			return gateCase{gb: float64(n) / (1 << 30), files: int64(len(files)),
				gated: func() error { out, err := e.runMigrate(t, key, prefix, "--project", project); return wrapOut(err, out) }}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
			prefix := fmt.Sprintf("gate-allowance-1970-%d", time.Now().UnixNano())
			c := tc.setup(t, e, prefix)

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			now := cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: time.Now()}
			raw := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, budgetLoad{sizeGB: c.gb})
			// The least the archive adds: a tar header a file.
			least := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project,
				budgetLoad{sizeGB: c.gb + float64(c.files*512)/(1<<30)})
			require.Less(t, raw, least)
			runBudgetCmd(t, "set", project, "--period", "lifetime", "--cost", strconv.FormatFloat((raw+least)/2, 'g', -1, 64))

			before, beforeObjects := e.storedUnder(t, prefix)
			err = c.gated()
			var over *cost.BudgetExceededError
			require.True(t, errors.As(err, &over), "the gate must price the archive's overhead, and refuse, got %v", err)
			refused, _ := e.storedUnder(t, prefix)
			require.Equal(t, before, refused, "a refused upload stores nothing")
			if c.members.Files > 0 {
				want := gatedCost(t, mgr, cargoconfig.StorageClassStandard, *over.Projection, project,
					budgetLoad{sizeGB: c.gb, members: c.members, stored: c.stored})
				assert.InDelta(t, want, over.AdditionalCost, 1e-12, "the gate prices the files with their archive's allowance")
			}
			if c.open == nil {
				return
			}

			require.NoError(t, c.open())
			stored, objects := e.storedUnder(t, prefix)
			stored, objects = stored-before, objects-beforeObjects
			require.Positive(t, stored)
			mgr, err = loadCostManager(context.Background())
			require.NoError(t, err)
			storedCost := gatedCost(t, mgr, cargoconfig.StorageClassStandard, *over.Projection, project,
				budgetLoad{sizeGB: float64(stored) / (1 << 30), objects: objects})
			assert.GreaterOrEqual(t, over.AdditionalCost, storedCost,
				"what the gate projects is at least what S3 stores of the upload: %d bytes in %d objects, of %.0f bytes of files",
				stored, objects, c.gb*(1<<30))
		})
	}
}

// resumeGateMembers is the ArchiveMembers the gate prices a resume of
// state with (resumeGateLoad): the files left, by its counts or a scan of its
// source, whichever is more (#2097 review, Q4), at the frame size it
// recorded (L2).
func resumeGateMembers(t *testing.T, state *resume.UploadState) pipeline.ArchiveMembers {
	t.Helper()
	files, err := manifest.ScanLocalFiles(state.SourceDir)
	require.NoError(t, err)
	left := max(state.TotalFiles-state.CompletedFiles, int64(len(files))-state.CompletedFiles, 0)
	m := resumeMembers(state.SourceDir, files, nil, left)
	require.NotNil(t, state.Settings, "a state records its settings")
	m.FrameSize = state.Settings.FrameSize
	return m
}

// resumeGateStored is the load the gate prices what the interrupted runs of
// state's upload stored with (resumeGateLoad, #2199): CompletedBytes, its
// files with the archive's allowance, from the first run's start.
func resumeGateStored(t *testing.T, state *resume.UploadState) *budgetLoad {
	t.Helper()
	files, err := manifest.ScanLocalFiles(state.SourceDir)
	require.NoError(t, err)
	m := resumeMembers(state.SourceDir, files, nil, state.CompletedFiles)
	require.NotNil(t, state.Settings, "a state records its settings")
	m.FrameSize = state.Settings.FrameSize
	return &budgetLoad{sizeGB: float64(state.CompletedBytes) / (1 << 30), members: m, since: state.StartTime}
}

// wrapOut is err with the command's output out, for the message.
func wrapOut(err error, out string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w\n%s", err, out)
}
