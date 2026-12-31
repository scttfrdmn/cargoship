//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// fleetWriterClient is base refusing, with AccessDenied, what a fleet
// writer's minted role refuses of the calls a cycle could make
// (fleet.WriterIAMPolicy): every delete, and an abort or listing of a
// multipart upload or its parts. refused returns each it refused, by
// operation and key.
func fleetWriterClient(base *s3.Client) (client *s3.Client, refused func() []string) {
	var mu sync.Mutex
	var calls []string
	deny := middleware.InitializeMiddlewareFunc("fleetWriter2039", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		var call string
		switch params := in.Parameters.(type) {
		case *s3.DeleteObjectInput:
			call = "DeleteObject " + aws.ToString(params.Key)
		case *s3.DeleteObjectsInput:
			call = "DeleteObjects"
		case *s3.AbortMultipartUploadInput:
			call = "AbortMultipartUpload " + aws.ToString(params.Key)
		case *s3.ListMultipartUploadsInput:
			call = "ListMultipartUploads"
		case *s3.ListPartsInput:
			call = "ListParts " + aws.ToString(params.Key)
		}
		if call == "" {
			return next.HandleInitialize(ctx, in)
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		return middleware.InitializeOutput{}, middleware.Metadata{},
			&smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 2039 denied"}
	})
	client = s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

// refusedCycleObjects returns, sorted, the keys under prefix of the one
// upload that isn't one of known, the refused cycle's, and that upload.
func (e *uploadEmulator) refusedCycleObjects(t *testing.T, prefix string, known ...string) (id string, keys []string) {
	t.Helper()
	for _, k := range e.keys(t, prefix) {
		if u := newUploadIn(prefix, k, known...); u != "" {
			require.True(t, id == "" || id == u, "one refused upload, not %s and %s", id, u)
			id = u
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return id, keys
}

// assertRefusedCycleLeft checks what a cycle whose version was refused, with
// err, left under prefix, other than known's: no final manifest, and objects
// it stored, which it deletes none of, and its failure names each (#2039).
func (e *uploadEmulator) assertRefusedCycleLeft(t *testing.T, prefix string, err error, known ...string) {
	t.Helper()
	_, left := e.refusedCycleObjects(t, prefix, known...)
	assert.NotEmpty(t, left, "the cycle deletes nothing it stored")
	for _, k := range left {
		assert.False(t, isFinalManifestName(path.Base(k)), "the refused cycle recorded %s", k)
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+k, "the refused cycle's failure names what it left")
	}
}

// TestRunOneSync_ARefusedVersionDeletesNothingAndIsCounted pins #2039. A
// cycle whose parent check refused the version it had stored deleted what it
// stored (refusedVersion, #1506), with DeleteObjects that a fleet writer's
// role, delete-free by design, refuses. What it stored stayed, billed, and
// nothing recorded it in the budget ledger, which erred low, though the gate
// enforces on it (#1987). As a cycle's resume does (#2004), the cycle now
// sends no delete. Its failure names what it leaves, the ledger counts it,
// and the next cycle backs up as usual.
func TestRunOneSync_ARefusedVersionDeletesNothingAndIsCounted(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w1", "--volume", "1")
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2039 a\n", "b.txt": "cargoship-test 2039 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", projectID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", costMgr: mgr}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 2039 a, version two\n", time.Now().Add(-time.Hour))
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1, parent := first.Result.UploadID, second.Result.UploadID
	require.Equal(t, v1, second.PrevUploadID)

	// A dataset prune compacts the parent while the cycle stores its chunks,
	// so the cycle's check refuses its version.
	race := newParentRace(t, e, firstDataWrite(p.prefix, v1, parent), parentChanges[2].act(t, e, p.prefix, parent))
	var refused func() []string
	p.s3Client, refused = fleetWriterClient(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) }))
	touchFile(t, src, "b.txt", "cargoship-test 2039 b, version three\n", time.Now().Add(-30*time.Minute))
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent check refuses the version")
	t.Log(err)

	assert.Empty(t, refused(), "a call the writer's role refuses")
	id, left := e.refusedCycleObjects(t, p.prefix, v1, parent)
	require.NotEmpty(t, left, "the cycle stored objects, which it can't delete")
	var bytes int64
	for _, k := range left {
		assert.False(t, isFinalManifestName(path.Base(k)), "the refused version's manifest is stored: %s", k)
		out, herr := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, herr)
		bytes += aws.ToInt64(out.ContentLength)
	}
	names := make([]string, len(left))
	for i, k := range left {
		names[i] = "s3://" + e.bucket + "/" + k
	}
	assert.Contains(t, err.Error(), "the previous version this sync builds on (upload "+parent+") was rewritten")
	assert.Contains(t, err.Error(), fmt.Sprintf(". This writer's role can't delete, by design, the %d %s (%s) this cycle "+
		"stored under s3://%s/%s/uploads/%s/, which no manifest names. ", len(left), plural(len(left), "object", "objects"),
		humanize.IBytes(uint64(bytes)), e.bucket, p.prefix, id))
	them := plural(len(left), "it", "them")
	assert.Contains(t, err.Error(), "billed, and the budget counts "+them+"; a role with s3:DeleteObject "+
		"can delete "+them+": "+strings.Join(names, ", "))

	var raw, stored, objects int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		stored += en.StoredBytes
		objects += en.Objects
		assert.Equal(t, "w1", en.Project)
		assert.Equal(t, cost.UploadLocation(e.bucket, p.prefix), en.Location)
	}
	assert.Equal(t, bytes, raw, "the ledger counts the bytes left")
	assert.Equal(t, bytes, stored, "as S3 stores them")
	assert.Equal(t, int64(len(left)), objects, "and the objects")

	// The next cycle backs up as usual, on the compacted parent.
	p.s3Client, refused = fleetWriterClient(e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	assert.True(t, res.Result.Success)
	assert.Equal(t, parent, res.PrevUploadID)
	assert.Empty(t, refused())
}

// deletesDeniedBefore is a proxy in front of next that answers every
// DeleteObjects and DeleteObject with AccessDenied, as a role without
// s3:DeleteObject is answered, and forwards every other request. It returns
// its URL and how many deletes it refused.
func deletesDeniedBefore(t *testing.T, next string) (string, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(next)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete || r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			denied.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 2039 denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &denied
}

// TestSync_ARefusedVersionsObjectsADeleteLeavesAreCounted pins #2039 for
// `cargoship sync`, which runs with the user's own role and still deletes
// what a refused version stored. When that delete fails, what it leaves
// stays billed, and nothing recorded it. It is recorded now, as the sync
// records what it stores, and its failure says so.
func TestSync_ARefusedVersionsObjectsADeleteLeavesAreCounted(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	prefix := fmt.Sprintf("refused-sync-2039-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2039 a\n", "b.txt": "cargoship-test 2039 b\n"})
	v1, parent := twoVersionSync(t, e, src, prefix)

	// A dataset prune compacts the parent while the sync stores its chunks.
	race := newParentRace(t, e, firstDataWrite(prefix, v1, parent), parentChanges[2].act(t, e, prefix, parent))
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	touchFile(t, src, "b.txt", "cargoship-test 2039 b, version three\n", time.Now().Add(-30*time.Minute))
	err := runSyncCmd(t, e, src, prefix, "--project", "p")
	require.True(t, race.fired, "the sync never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent check refuses the version")
	t.Log(err)
	require.Positive(t, denied.Load(), "the sync deletes what it stored")

	id, left := e.refusedCycleObjects(t, prefix, v1, parent)
	require.NotEmpty(t, left)
	var bytes int64
	for _, k := range left {
		out, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, herr)
		bytes += aws.ToInt64(out.ContentLength)
	}
	assert.Contains(t, err.Error(), fmt.Sprintf("The objects this sync stored are left under s3://%s/%s/uploads/%s/ (%d, %s, "+
		"which the budget counts), and nothing names them: ", e.bucket, prefix, id, len(left), humanize.IBytes(uint64(bytes))))
	var raw, objects int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		objects += en.Objects
		assert.Equal(t, "p", en.Project)
		assert.Equal(t, cost.UploadLocation(e.bucket, prefix), en.Location)
	}
	assert.Equal(t, bytes, raw, "the ledger counts the bytes left")
	assert.Equal(t, int64(len(left)), objects, "and the objects")
}

// TestRunOneSync_ARefusedVersionNamesTheFirst20: the line names the first 20
// objects a refused cycle left, then how many more. Without a budget store
// there is nothing to count them in, and it says nothing of one.
func TestRunOneSync_ARefusedVersionNamesTheFirst20(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	files := map[string]string{}
	for i := range 22 {
		files[fmt.Sprintf("f%02d.txt", i)] = fmt.Sprintf("cargoship-test 2039 f%02d\n", i)
	}
	src := writeSourceTree(t, files)
	p := fleetCycleParams(t, e, src, e.s3)
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent := first.Result.UploadID

	race := newParentRace(t, e, firstDataWrite(p.prefix, parent), parentChanges[0].act(t, e, p.prefix, parent))
	var refused func() []string
	p.s3Client, refused = fleetWriterClient(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) }))
	for name := range files {
		touchFile(t, src, name, "cargoship-test 2039, version two of "+name+"\n", time.Now().Add(-30*time.Minute))
	}
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err)
	t.Log(err)

	assert.Empty(t, refused(), "a call the writer's role refuses")
	_, left := e.refusedCycleObjects(t, p.prefix, parent)
	require.Len(t, left, 22, "one object per file, none deleted")
	names := make([]string, 20)
	for i, k := range left[:20] {
		names[i] = "s3://" + e.bucket + "/" + k
	}
	assert.Contains(t, err.Error(), "the 22 objects (")
	assert.Contains(t, err.Error(), ", which no manifest names. They stay billed; a role with s3:DeleteObject can delete "+
		"them: "+strings.Join(names, ", ")+", and 2 more")
	for _, k := range left[20:] {
		assert.NotContains(t, err.Error(), k)
	}
}

// TestRunOneSync_ARefusedVersionItCantListIsSaid: a refused cycle that can't
// list what it stored says so, and that the budget doesn't count it.
func TestRunOneSync_ARefusedVersionItCantListIsSaid(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2039 a\n", "b.txt": "cargoship-test 2039 b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent := first.Result.UploadID

	// Once the cycle stored a data object, S3 denies a listing of its root.
	var stored atomic.Bool
	written := firstDataWrite(p.prefix, parent)
	race := newParentRace(t, e, func(r *http.Request, key, listPrefix string) bool {
		if written(r, key, listPrefix) {
			stored.Store(true)
			return true
		}
		return false
	}, parentChanges[0].act(t, e, p.prefix, parent))
	deny := middleware.InitializeMiddlewareFunc("denyRefusedRoot2039", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && stored.Load() &&
			newUploadIn(p.prefix, aws.ToString(l.Prefix)+"x", parent) != "" {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 2039 denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	proxied := s3.New(e.s3.Options(), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(race.url)
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(deny, middleware.After) })
	})
	var refused func() []string
	p.s3Client, refused = fleetWriterClient(proxied)
	touchFile(t, src, "a.txt", "cargoship-test 2039 a, version two\n", time.Now().Add(-30*time.Minute))
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err)
	t.Log(err)

	assert.Empty(t, refused(), "a call the writer's role refuses")
	id, left := e.refusedCycleObjects(t, p.prefix, parent)
	require.NotEmpty(t, left)
	assert.Contains(t, err.Error(), fmt.Sprintf(". This writer's role can't delete, by design, what this cycle stored under "+
		"s3://%s/%s/uploads/%s/, and it couldn't be listed (", e.bucket, p.prefix, id))
	assert.Contains(t, err.Error(), "cargoship-test 2039 denied")
	assert.Contains(t, err.Error(), "): any object there stays billed, and the budget doesn't count it")
}

// TestResume_ARefusedResumeOfACycleDeletesNothingAndIsCounted pins #2050
// review round 1. A `cargoship resume` of an interrupted ghostship cycle,
// whose version a check refused because the version it builds on changed
// while it ran, still deleted what the upload stored (refusedIncremental),
// with a DeleteObjects a fleet writer's role refuses. What the cycle and the
// resume stored stayed, billed, unnamed, and nothing recorded it in the
// budget ledger. It sends no delete now, as the cycle doesn't (#2039): its
// failure names what the upload left, the ledger counts it, and the upload's
// local resume state is kept.
func TestResume_ARefusedResumeOfACycleDeletesNothingAndIsCounted(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", "1")
	prefix, parent, id := syncCycles1773[1].run(t, e, 0)
	var known []string
	for _, v := range deletionTestVersions(t, e, prefix) {
		known = append(known, v.UploadID)
	}
	require.Contains(t, known, parent)

	// A dataset prune compacts the parent while the resume stores its chunks.
	race := newParentRace(t, e, firstDataWrite(prefix, known...), parentChanges[2].act(t, e, prefix, parent))
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	out, err := runResumeCmd(t, id)
	t.Log(out)
	require.True(t, race.fired, "the resume never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the check refuses the version")
	t.Log(err)

	assert.Zero(t, denied.Load(), "deletes the writer's role refuses")
	got, left := e.refusedCycleObjects(t, prefix, known...)
	require.Equal(t, id, got)
	require.NotEmpty(t, left, "the cycle and its resume stored objects, which the role can't delete")
	var bytes int64
	names := make([]string, len(left))
	for i, k := range left {
		assert.False(t, isFinalManifestName(path.Base(k)), "the refused version's manifest is stored: %s", k)
		o, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, herr)
		bytes += aws.ToInt64(o.ContentLength)
		names[i] = "s3://" + e.bucket + "/" + k
	}
	assert.Contains(t, err.Error(), fmt.Sprintf(". This writer's role can't delete, by design, the %d %s (%s) this upload "+
		"stored under s3://%s/%s/uploads/%s/, which no manifest names. ", len(left), plural(len(left), "object", "objects"),
		humanize.IBytes(uint64(bytes)), e.bucket, prefix, id))
	them := plural(len(left), "it", "them")
	assert.Contains(t, err.Error(), "billed, and the budget counts "+them+"; a role with s3:DeleteObject can delete "+them+
		": "+strings.Join(names, ", ")+". With such a role, "+refusedDeleteWay(e.bucket, prefix, id)+". Upload "+id+
		"'s local resume state is kept")
	assert.NotContains(t, err.Error(), "were deleted")
	assert.True(t, resume.StateExists(id), "nothing deleted what the upload's state names, so it is kept")
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	assert.Equal(t, parent, st.RefusedParent, "#2055: the kept state is marked refused, so a resume refuses it up front")

	var raw, objects int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		objects += en.Objects
		assert.Equal(t, cost.UploadLocation(e.bucket, prefix), en.Location)
	}
	assert.Equal(t, bytes, raw, "the ledger counts the bytes left")
	assert.Equal(t, int64(len(left)), objects, "and the objects")
}

// TestSync_ARefusedVersionsLeftoversItCantListAreSaidUncounted: #2050
// review round 1 (nit). A refused sync that can neither delete what it
// stored nor list it says the budget doesn't count it, as a cycle says.
func TestSync_ARefusedVersionsLeftoversItCantListAreSaidUncounted(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	prefix := fmt.Sprintf("refused-sync-list-2039-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2039 a\n", "b.txt": "cargoship-test 2039 b\n"})
	v1, parent := twoVersionSync(t, e, src, prefix)

	// Once the sync stored a data object, S3 denies a listing of its root.
	var stored atomic.Bool
	race := newParentRace(t, e, firstDataWrite(prefix, v1, parent), func() error {
		stored.Store(true)
		return parentChanges[2].act(t, e, prefix, parent)()
	})
	target, err := url.Parse(race.url)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("list-type") && stored.Load() &&
			newUploadIn(prefix, r.URL.Query().Get("prefix")+"x", v1, parent) != "" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 2039 denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	// Nor may it delete, so the pipeline's cleanup leaves what it stored too.
	denying, _ := deletesDeniedBefore(t, srv.URL)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	touchFile(t, src, "b.txt", "cargoship-test 2039 b, version three\n", time.Now().Add(-30*time.Minute))
	err = runSyncCmd(t, e, src, prefix, "--project", "p")
	require.True(t, race.fired, "the sync never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent check refuses the version")
	t.Log(err)

	id, left := e.refusedCycleObjects(t, prefix, v1, parent)
	require.NotEmpty(t, left, "the sync couldn't list what it stored, so it deleted none of it")
	assert.Contains(t, err.Error(), fmt.Sprintf("The objects this sync stored are left under s3://%s/%s/uploads/%s/ "+
		"(they couldn't be listed again, so the budget doesn't count them: ", e.bucket, prefix, id))
	assert.Contains(t, err.Error(), "cargoship-test 2039 denied")
	assert.Empty(t, ledgerEntriesOf(t, id))
}

// TestResume_ARefusedResumeWhoseDeleteFailsCountsWhatItLeaves pins #2050
// review round 2 (Low 2). A resume of a `cargoship sync`, or of an upload,
// whose version is refused because its parent changed while it ran deletes
// what the upload stored (refusedIncremental). When that delete failed, as
// under a policy without s3:DeleteObject, what it left stayed billed and
// uncounted, though a sync's own refusal counts it (#2039). The resume
// counts it now the same way, and its failure says so.
func TestResume_ARefusedResumeWhoseDeleteFailsCountsWhatItLeaves(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", "1")
	prefix, parent, id := syncCycles1773[0].run(t, e, 0)
	var known []string
	for _, v := range deletionTestVersions(t, e, prefix) {
		known = append(known, v.UploadID)
	}
	require.Contains(t, known, parent)

	// A dataset prune compacts the parent while the resume stores its chunks.
	race := newParentRace(t, e, firstDataWrite(prefix, known...), parentChanges[2].act(t, e, prefix, parent))
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	out, err := runResumeCmd(t, id)
	t.Log(out)
	require.True(t, race.fired, "the resume never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the check refuses the version")
	t.Log(err)
	require.Positive(t, denied.Load(), "the resume deletes what the upload stored")

	got, left := e.refusedCycleObjects(t, prefix, known...)
	require.Equal(t, id, got)
	require.NotEmpty(t, left)
	var bytes int64
	for _, k := range left {
		o, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, herr)
		bytes += aws.ToInt64(o.ContentLength)
	}
	assert.Contains(t, err.Error(), fmt.Sprintf("The objects this upload stored are left under s3://%s/%s/uploads/%s/ (%d, %s, "+
		"which the budget counts), and nothing names them: ", e.bucket, prefix, id, len(left), humanize.IBytes(uint64(bytes))))
	var raw, objects int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		objects += en.Objects
		assert.Equal(t, cost.UploadLocation(e.bucket, prefix), en.Location)
	}
	assert.Equal(t, bytes, raw, "the ledger counts the bytes left")
	assert.Equal(t, int64(len(left)), objects, "and the objects")
}
