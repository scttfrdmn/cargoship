//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testenv"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

const gib = int64(1 << 30)

// budgetStore is one budget store, shared by every binary a test runs: a
// local file, or a prefix in an emulator bucket. Each test gets its own, and
// its binaries get a home and a working directory of their own in its
// directory.
type budgetStore struct {
	kind string // "local" or "s3"
	// spec is the store as CARGOSHIP_BUDGET_STORE names it, which every
	// release since v0.14.0 reads.
	spec string
	// file is a local store's file; its directory holds nothing else.
	file string
	// bucket and prefix are an S3 store's.
	bucket, prefix string
	// data is the bucket uploads go to.
	data string
	// home and work are the binaries' home and working directories. v0.14.0
	// makes a relative path of an s3:// store spec for its mirror (#1317), so
	// the working directory is the test's.
	home, work string
	// uploads counts the uploads, for a distinct destination each.
	uploads int
	// extraEnv is set in the binaries' environment beside env's own.
	extraEnv map[string]string
}

// bucketSeq names each test's buckets apart.
var bucketSeq atomic.Int64

// newBudgetStore returns an empty store of kind for t.
func newBudgetStore(t *testing.T, kind string) *budgetStore {
	t.Helper()
	dir := t.TempDir()
	n := bucketSeq.Add(1)
	s := &budgetStore{
		kind: kind,
		home: filepath.Join(dir, "home"),
		work: filepath.Join(dir, "work"),
		data: fmt.Sprintf("compat-data-%d", n),
	}
	for _, d := range []string{s.home, s.work} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	createBucket(t, s.data)
	switch kind {
	case "local":
		s.file = filepath.Join(dir, "store", "budgets.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(s.file), 0o755))
		s.spec = s.file
	case "s3":
		s.bucket, s.prefix = fmt.Sprintf("compat-store-%d", n), "budgets/"
		createBucket(t, s.bucket)
		s.spec = "s3://" + s.bucket + "/budgets"
	default:
		t.Fatalf("unknown store kind %q", kind)
	}
	return s
}

// env is the environment s's binaries run in: this process's, which points
// the SDK at the emulator and isolates the AWS config, with the store and a
// home of the test's own.
func (s *budgetStore) env() []string {
	set := map[string]string{
		"CARGOSHIP_BUDGET_STORE": s.spec,
		"HOME":                   s.home,
		"USERPROFILE":            s.home,
		"XDG_CONFIG_HOME":        filepath.Join(s.home, ".config"),
		"XDG_DATA_HOME":          filepath.Join(s.home, ".local", "share"),
		"XDG_CACHE_HOME":         filepath.Join(s.home, ".cache"),
		"XDG_STATE_HOME":         filepath.Join(s.home, ".local", "state"),
	}
	maps.Copy(set, s.extraEnv)
	var add []string
	for _, k := range slices.Sorted(maps.Keys(set)) {
		add = append(add, k+"="+set[k])
	}
	return testenv.Environ(func(name string) bool {
		_, ok := set[name]
		return ok
	}, add...)
}

// run runs bin with args against s and returns its stdout, failing t unless
// it exits 0.
func (s *budgetStore) run(t *testing.T, bin string, args ...string) string {
	t.Helper()
	out, stdout, stderr, err := s.try(bin, args...)
	require.NoError(t, err, "%s %s\nstdout:\n%s\nstderr:\n%s", binName(bin), strings.Join(args, " "), stdout, stderr)
	return out
}

// try runs bin with args against s, and returns its stdout and stderr
// together and apart, and its error.
func (s *budgetStore) try(bin string, args ...string) (out, stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir = s.env(), s.work
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String() + e.String(), o.String(), e.String(), err
}

// binName names bin for messages: its version directory, or "current".
func binName(bin string) string { return filepath.Base(filepath.Dir(bin)) }

// upload uploads a small directory with bin, recorded against project, and
// fails t if the binary says it couldn't record the cost: every release only
// warns about that and exits 0. It returns the binary's output. args are
// added to the upload's.
func (s *budgetStore) upload(t *testing.T, bin, project string, args ...string) string {
	t.Helper()
	out, stdout, stderr, err := s.tryUpload(t, bin, project, args...)
	require.NoError(t, err, "%s upload --project %s %s\nstdout:\n%s\nstderr:\n%s", binName(bin), project, strings.Join(args, " "), stdout, stderr)
	require.NotContains(t, out, "cost tracking", "%s recorded its upload's cost:\n%s", binName(bin), out)
	return out
}

// tryUpload runs upload's upload, with args added, and returns what try
// does.
func (s *budgetStore) tryUpload(t *testing.T, bin, project string, args ...string) (out, stdout, stderr string, err error) {
	t.Helper()
	s.uploads++
	src := filepath.Join(s.work, fmt.Sprintf("src-%d", s.uploads))
	require.NoError(t, os.MkdirAll(src, 0o755))
	for name, content := range map[string]string{"a.txt": "compat lane\n", "b.txt": strings.Repeat("budget store ", 300)} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(content), 0o644))
	}
	dest := fmt.Sprintf("s3://%s/up-%d", s.data, s.uploads)
	return s.try(bin, append([]string{"upload", src, dest, "--region", "us-east-1", "--project", project}, args...)...)
}

// awsConfig is an SDK config for the emulator.
func awsConfig() aws.Config {
	return aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(substrateURL),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}
}

// s3Client is a path-style client for the emulator.
func s3Client() *s3.Client {
	return s3.NewFromConfig(awsConfig(), func(o *s3.Options) { o.UsePathStyle = true })
}

func createBucket(t *testing.T, bucket string) {
	t.Helper()
	_, err := s3Client().CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err, "create bucket %s", bucket)
}

// manager is this build's cost Manager on s, in this process.
func (s *budgetStore) manager(t *testing.T) *cost.Manager {
	t.Helper()
	// An S3 store mirrors itself to a local file under the data home (one of
	// its own since #1776; the default local file before): keep it in the
	// test's home.
	t.Setenv("XDG_DATA_HOME", filepath.Join(s.home, ".local", "share"))
	cfg := &config.CostControlConfig{Pricing: config.PricingConfig{Currency: "USD", PricingCacheDuration: "24h"}}
	m, err := cost.NewManagerWithStoreSpec(context.Background(), cfg, awsConfig(), nil, s.spec)
	require.NoError(t, err)
	return m
}

// records is every record in s, as this build reads it, by its identity
// across writers (job, file name and time).
func (s *budgetStore) records(t *testing.T) map[string]cost.CostRecord {
	t.Helper()
	out := map[string]cost.CostRecord{}
	for _, r := range s.manager(t).GetReporter().SnapshotRecords() {
		out[r.JobID+"|"+r.FileName+"|"+r.Timestamp.UTC().Format(time.RFC3339Nano)] = r
	}
	return out
}

// snapshot is every object in s: the S3 objects under its prefix, or the
// files beside a local store's file, by key relative to the store. Nothing
// but the store lives there, so a binary that writes anything it shouldn't
// shows up in it.
func (s *budgetStore) snapshot(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if s.kind == "local" {
		dir := filepath.Dir(s.file)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			require.NoError(t, err)
			out[e.Name()] = data
		}
		return out
	}
	ctx := context.Background()
	c := s3Client()
	p := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(s.prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			obj, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: o.Key})
			require.NoError(t, err)
			var buf bytes.Buffer
			_, err = buf.ReadFrom(obj.Body)
			_ = obj.Body.Close()
			require.NoError(t, err)
			out[strings.TrimPrefix(*o.Key, s.prefix)] = buf.Bytes()
		}
	}
	return out
}

// seed writes s with this build: a project budget and a global one, an
// upload recorded by the CLI, with the stored size it measures (#1702), and
// an upload recorded with a stored size in two classes (#1444 PR 4).
func (s *budgetStore) seed(t *testing.T) {
	t.Helper()
	s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
	s.run(t, currentBin, "budget", "set", "--global", "--cost", "5000", "--volume", "5000")
	s.upload(t, currentBin, "p")
	m := s.manager(t)
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "stored-1", []cost.ClassUsage{
		{StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, StoredBytes: 2 * gib, Objects: 20},
		{StorageClass: config.StorageClassDeepArchive, SizeBytes: 4 * gib, StoredBytes: 3 * gib, Objects: 30},
	}, "us-east-1", "stored-1", "p", nil))

	var stored int
	byOperation := map[string]int{}
	for _, r := range s.records(t) {
		if r.StoredBytes > 0 {
			stored++
		}
		if r.JobID == "stored-1" {
			byOperation[r.OperationID]++
		}
	}
	require.Equal(t, 3, stored,
		"the store holds the records with a stored size: the CLI's upload's (#1702) and the two-class upload's, or the lane tests nothing")
	require.Len(t, byOperation, 1, "one operation")
	for id, n := range byOperation {
		require.NotEmpty(t, id, "the multi-class upload's records share an operation id, or the lane tests nothing")
		require.Equal(t, 2, n)
	}
}

// budgetStatus is what every release's `budget status --json` reports in
// common. The volume fields are omitted when zero, and a release before the
// global volume ceiling's status (v0.44.0, v0.14.0) leaves them out of
// `--global`, so nil is not reported.
type budgetStatus struct {
	MaxBudget       float64  `json:"max_budget"`
	CurrentSpend    float64  `json:"current_spend"`
	MaxVolumeGB     *float64 `json:"max_volume_gb"`
	CurrentVolumeGB *float64 `json:"current_volume_gb"`
}

// status runs bin's `budget status --json` with args against s.
func (s *budgetStore) status(t *testing.T, bin string, args ...string) budgetStatus {
	t.Helper()
	out := s.run(t, bin, append([]string{"budget", "status", "--json"}, args...)...)
	var st budgetStatus
	require.NoError(t, decodeJSON(out, &st), "%s budget status %v:\n%s", binName(bin), args, out)
	return st
}

// decodeJSON decodes the first JSON object in out into v: a release may
// print a line or two before it.
func decodeJSON(out string, v any) error {
	for i := strings.IndexByte(out, '{'); i >= 0; {
		if err := json.NewDecoder(strings.NewReader(out[i:])).Decode(v); err == nil {
			return nil
		}
		next := strings.IndexByte(out[i+1:], '{')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return fmt.Errorf("no JSON object in the output")
}

// assertStatusAgrees checks that old and this build report the same budgets,
// spend and volume from s, for project p and globally. Every release reports
// a project's volume; a global volume the old binary doesn't report is noted,
// not compared.
func (s *budgetStore) assertStatusAgrees(t *testing.T, old string) {
	t.Helper()
	for _, args := range [][]string{{"p"}, {"--global"}} {
		was, now := s.status(t, old, args...), s.status(t, currentBin, args...)
		require.Positive(t, now.CurrentSpend, "%v: the store records spend", args)
		require.NotNil(t, now.MaxVolumeGB, "%v: this build reports the volume quota", args)
		require.NotNil(t, now.CurrentVolumeGB, "%v: this build reports the volume", args)
		assert.Equal(t, now.MaxBudget, was.MaxBudget, "%v: max budget", args)
		assert.InDelta(t, now.CurrentSpend, was.CurrentSpend, 1e-9, "%v: %s and this build report the same spend", args, binName(old))
		if was.MaxVolumeGB == nil && was.CurrentVolumeGB == nil && args[0] == "--global" {
			t.Logf("%s's `budget status --global` doesn't report volume; not compared", binName(old))
			continue
		}
		if assert.NotNil(t, was.MaxVolumeGB, "%v: %s reports the volume quota", args, binName(old)) {
			assert.Equal(t, *now.MaxVolumeGB, *was.MaxVolumeGB, "%v: max volume", args)
		}
		if assert.NotNil(t, was.CurrentVolumeGB, "%v: %s reports the volume", args, binName(old)) {
			assert.InDelta(t, *now.CurrentVolumeGB, *was.CurrentVolumeGB, 1e-9, "%v: %s and this build report the same volume", args, binName(old))
		}
	}
}

// forEachReleaseAndStore runs fn for every release against a fresh store of
// each kind.
func forEachReleaseAndStore(t *testing.T, fn func(t *testing.T, old string, s *budgetStore)) {
	for _, version := range releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) { fn(t, old, newBudgetStore(t, kind)) })
			}
		})
	}
}

// costView is what a record contributes to spend and volume: everything but
// the fields a released binary doesn't know, and so drops when it rewrites the
// record. Both drops are allowed:
//   - stored_bytes (#1702): the cost was priced when the record was written.
//   - operation_id (#1609): the records of one multi-class upload then group
//     as one operation by job, name and time, as records from before #1609
//     do; operations() checks the count doesn't change.
func costView(r cost.CostRecord) cost.CostRecord {
	r.StoredBytes = 0
	r.OperationID = ""
	return r
}

// assertKeptOrDropped checks a rewrite kept each field a release may drop, or
// dropped it, and never changed it.
func assertKeptOrDropped(t *testing.T, old, key string, was, got cost.CostRecord) {
	t.Helper()
	for _, f := range []struct {
		name     string
		was, got string
	}{
		{"stored_bytes", fmt.Sprint(was.StoredBytes), fmt.Sprint(got.StoredBytes)},
		{"operation_id", was.OperationID, got.OperationID},
	} {
		if f.got == f.was {
			continue
		}
		if assert.Contains(t, []string{"", "0"}, f.got, "record %s: %s is kept or dropped, never changed", key, f.name) {
			t.Logf("%s dropped %s from record %s (allowed; its cost is kept)", binName(old), f.name, key)
		}
	}
}

// operations is how many operations (uploads, not records per class) this
// build counts for project in s.
func (s *budgetStore) operations(t *testing.T, project string) int {
	t.Helper()
	summary, err := s.manager(t).GetReporter().GetProjectSummary(project)
	require.NoError(t, err)
	return summary.TotalFiles
}

// TestOldBinaryRecordingKeepsEveryCost: a released binary that records its
// own upload rewrites the store's project object (or the local file). Every
// record this build wrote keeps its cost, size, class and time; it may drop
// stored_bytes. Its own record is added, once, and both binaries then report
// the same spend.
func TestOldBinaryRecordingKeepsEveryCost(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.seed(t)
		before, ops := s.records(t), s.operations(t, "p")

		s.upload(t, old, "p")

		after := s.records(t)
		for k, r := range before {
			got, ok := after[k]
			if !assert.True(t, ok, "%s's rewrite kept record %s", binName(old), k) {
				continue
			}
			assert.Equal(t, costView(r), costView(got), "record %s", k)
			assertKeptOrDropped(t, old, k, r, got)
		}
		assert.Equal(t, ops+1, s.operations(t, "p"), "%s's upload is one more operation, and a multi-class one is still one", binName(old))
		var added []cost.CostRecord
		for k, r := range after {
			if _, ok := before[k]; !ok {
				added = append(added, r)
			}
		}
		require.Len(t, added, 1, "%s recorded its upload once", binName(old))
		assert.Equal(t, "p", added[0].ProjectID)
		assert.Positive(t, added[0].Cost)

		s.assertStatusAgrees(t, old)
	})
}

// TestOldBinaryReadsThisBuildsStore: a released binary reading a store this
// build wrote doesn't fail, and changes no record or budget; it and this build
// report the same spend.
func TestOldBinaryReadsThisBuildsStore(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.seed(t)
		snap, before, ops := s.snapshot(t), s.records(t), s.operations(t, "p")

		s.status(t, old, "p")
		s.status(t, old, "--global")
		s.run(t, old, "budget", "list", "--json")

		after := s.records(t)
		require.Len(t, after, len(before))
		for k, r := range before {
			assert.Equal(t, costView(r), costView(after[k]), "record %s", k)
			assertKeptOrDropped(t, old, k, r, after[k])
		}
		assert.Equal(t, ops, s.operations(t, "p"), "operations")
		if now := s.snapshot(t); !maps.EqualFunc(snap, now, bytes.Equal) {
			t.Logf("%s rewrote the store while only reading it: %v", binName(old), changedKeys(snap, now))
		}
		s.assertStatusAgrees(t, old)
	})
}

// changedKeys lists the keys whose content differs between two snapshots.
func changedKeys(a, b map[string][]byte) []string {
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(a)) {
		if !bytes.Equal(a[k], b[k]) {
			keys = append(keys, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(b)) {
		if _, ok := a[k]; !ok {
			keys = append(keys, k+" (new)")
		}
	}
	return keys
}
