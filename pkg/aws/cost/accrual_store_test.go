package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	substrate "github.com/scttfrdmn/substrate/emulator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// testLedger is a valid ledger of two projects, in different shards.
func testLedger(t *testing.T) AccrualLedger {
	t.Helper()
	a := testEntry("a1", "alpha", config.StorageClassStandard, gib, 1, day(2027, 1, 5))
	b := testEntry("b1", "beta", config.StorageClassDeepArchive, 2*gib, 4, day(2027, 1, 9))
	b.MinDays = 180
	require.NotEqual(t, accrualShard("alpha"), accrualShard("beta"), "the test needs two shards")
	l := AccrualLedger{Entries: []AccrualEntry{a, b}}
	require.NoError(t, l.Validate())
	return l
}

// sameLedger checks two ledgers hold the same entries and digests, in any
// order.
func sameLedger(t *testing.T, want, got AccrualLedger, msg string) {
	t.Helper()
	byID := func(l AccrualLedger) map[string]AccrualEntry {
		m := map[string]AccrualEntry{}
		for _, e := range l.Entries {
			m[e.ID] = e
		}
		return m
	}
	w, g := byID(want), byID(got)
	require.Equal(t, slices.Sorted(maps.Keys(w)), slices.Sorted(maps.Keys(g)), "%s: entry ids", msg)
	for id, e := range w {
		wj, err := json.Marshal(e)
		require.NoError(t, err)
		gj, err := json.Marshal(g[id])
		require.NoError(t, err)
		assert.JSONEq(t, string(wj), string(gj), "%s: entry %s", msg, id)
	}
	wd, err := json.Marshal(want.Digests)
	require.NoError(t, err)
	gd, err := json.Marshal(got.Digests)
	require.NoError(t, err)
	assert.JSONEq(t, string(wd), string(gd), "%s: digests", msg)
}

// TestAccrualSibling: a local store's ledger is a file of its own beside the
// budget file, which no release opens (#1444 §2.5).
func TestAccrualSibling(t *testing.T) {
	tests := []struct{ store, want string }{
		{"/home/u/.cargoship/budgets.json", "/home/u/.cargoship/budgets.accrual.json"},
		{"/data/team-store", "/data/team-store.accrual.json"},
		{"/data/budgets.yaml", "/data/budgets.yaml.accrual.json"},
		{"/data/x.accrual.json", "/data/x.accrual.accrual.json"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, accrualSibling(tt.store), tt.store)
	}
}

// TestLocalAccrualStore: the sibling file round-trips the ledger with a
// format of 1, a save from a stale read is a conflict, and a file this build
// can't read (unparseable, refused by Validate, or a newer format's) is
// never written over.
func TestLocalAccrualStore(t *testing.T) {
	dir := t.TempDir()
	store := &localAccrualStore{budget: localStore{path: filepath.Join(dir, "budgets.json")}}
	file := filepath.Join(dir, "budgets.accrual.json")

	empty, err := store.loadAccrual()
	require.NoError(t, err)
	assert.Equal(t, localTokenAbsent, empty.token)
	assert.Empty(t, empty.ledger.Entries)
	assert.WithinDuration(t, time.Now(), empty.now, time.Minute, "a local store's time is this host's")

	l := testLedger(t)
	require.NoError(t, store.saveAccrual(l, empty.token))
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var probe map[string]any
	require.NoError(t, json.Unmarshal(data, &probe))
	assert.EqualValues(t, 1, probe["format"])

	got, err := store.loadAccrual()
	require.NoError(t, err)
	sameLedger(t, l, got.ledger, "round trip")

	require.ErrorIs(t, store.saveAccrual(AccrualLedger{}, empty.token), ErrBudgetStoreConflict, "a save from a read before the last write")
	require.NoError(t, store.saveAccrual(l, got.token), "a save from the latest read")

	for _, tt := range []struct {
		name, body string
		is         error
	}{
		{"unparseable", "{not json", ErrBudgetStoreCorrupt},
		{"no format", `{"entries": []}`, ErrBudgetStoreCorrupt},
		{"format 0", `{"format": 0, "entries": []}`, ErrBudgetStoreCorrupt},
		{"refused by Validate", `{"format": 1, "entries": [{"id": "", "class": "STANDARD"}]}`, ErrBudgetStoreCorrupt},
		{"a newer format", `{"format": 4, "entries": "a shape this build doesn't know"}`, errAccrualNewerFormat},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(file, []byte(tt.body), 0o600))
			_, err := store.loadAccrual()
			require.ErrorIs(t, err, tt.is)
			require.ErrorIs(t, store.saveAccrual(l, ""), tt.is, "even with no token to check")
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(after), "never written over")
		})
	}
}

// TestS3AccrualStore_Shards: an S3 store's ledger is meta.json and the
// shards under accrual/v1/, each project's entries and digest in its own
// shard, every object of format 1. A save that changes nothing writes
// nothing, and one from a stale read is a conflict.
func TestS3AccrualStore_Shards(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)

	r, err := store.loadAccrual()
	require.NoError(t, err)
	assert.True(t, r.now.IsZero(), "the fake sends no Date: no time, so no settling")

	l := testLedger(t)
	l.Digests = map[string]AccrualDigest{"alpha": {Carried: AccrualSeen{Records: 2, Bytes: 10, First: day(2026, 1, 1), Last: day(2026, 1, 2)}}}
	require.NoError(t, store.saveAccrual(l, r.token))

	shardOf := func(p string) string { return store.shardKey(accrualShard(p)) }
	keys := slices.Sorted(maps.Keys(f.objects))
	assert.Equal(t, slices.Sorted(slices.Values([]string{store.metaKey(), shardOf("alpha"), shardOf("beta")})), keys,
		"meta.json and the two projects' shards; no empty shard is created")
	for _, k := range keys {
		assert.True(t, strings.HasPrefix(k, ".cargoship/accrual/v1/"), k)
		var probe map[string]any
		require.NoError(t, json.Unmarshal(f.objects[k], &probe), k)
		assert.EqualValues(t, 1, probe["format"], k)
	}
	assert.Contains(t, string(f.objects[shardOf("alpha")]), `"a1"`)
	assert.Contains(t, string(f.objects[shardOf("alpha")]), `"carried"`, "alpha's digest is in alpha's shard")
	assert.NotContains(t, string(f.objects[shardOf("beta")]), `"a1"`)

	got, err := store.loadAccrual()
	require.NoError(t, err)
	sameLedger(t, l, got.ledger, "round trip")

	puts := f.puts
	require.NoError(t, store.saveAccrual(got.ledger, got.token))
	assert.Equal(t, puts, f.puts, "an unchanged ledger writes nothing")

	require.ErrorIs(t, store.saveAccrual(AccrualLedger{}, r.token), ErrBudgetStoreConflict, "a save from a read before the last write")
}

// TestS3AccrualStore_Refusals: an S3 ledger this build can't use is refused,
// naming the object: a shard of a newer format, one that doesn't parse, and
// one that holds a project another shard should (a save would leave the copy
// behind).
func TestS3AccrualStore_Refusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		body func(s *s3AccrualStore) (key string, body []byte)
		is   error
	}{
		{"a newer format", func(s *s3AccrualStore) (string, []byte) {
			return s.shardKey(3), []byte(`{"format": 4}`)
		}, errAccrualNewerFormat},
		{"unparseable", func(s *s3AccrualStore) (string, []byte) {
			return s.metaKey(), []byte(`{"format": 1`)
		}, ErrBudgetStoreCorrupt},
		{"meta.json holding entries", func(s *s3AccrualStore) (string, []byte) {
			data, err := encodeAccrualDoc([]AccrualEntry{testEntry("a1", "alpha", config.StorageClassStandard, gib, 1, day(2027, 1, 5))}, nil)
			require.NoError(t, err)
			return s.metaKey(), data
		}, ErrBudgetStoreCorrupt},
		{"misplaced", func(s *s3AccrualStore) (string, []byte) {
			e := testEntry("a1", "alpha", config.StorageClassStandard, gib, 1, day(2027, 1, 5))
			data, err := encodeAccrualDoc([]AccrualEntry{e}, nil)
			require.NoError(t, err)
			return s.shardKey((accrualShard("alpha") + 1) % accrualShards), data
		}, ErrBudgetStoreCorrupt},
		// #1474: the global budget's window is meta.json's alone.
		{"a shard holding the global budget's window", func(s *s3AccrualStore) (string, []byte) {
			return s.shardKey(accrualShard("alpha")), []byte(`{"format": 1, "global_period": {"type": "monthly", "max_budget": 0, "alert_threshold": 0}}`)
		}, ErrBudgetStoreCorrupt},
		{"refused by Validate", func(s *s3AccrualStore) (string, []byte) {
			e := testEntry("a1", "alpha", config.StorageClassStandard, gib, 1, day(2027, 1, 5))
			e.RawBytes = -1
			data, err := encodeAccrualDoc([]AccrualEntry{e}, nil)
			require.NoError(t, err)
			return s.shardKey(accrualShard("alpha")), data
		}, ErrBudgetStoreCorrupt},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeS3()
			store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
			key, body := tt.body(store)
			f.objects[key], f.etags[key] = body, `"e1"`
			_, err := store.loadAccrual()
			require.ErrorIs(t, err, tt.is)
			assert.Contains(t, err.Error(), key, "the error names the object")
		})
	}
}

// TestS3AccrualStore_AnIDInTwoShards: an entry id in two shards (each valid
// alone) is refused: settling both copies would count its accrual twice.
func TestS3AccrualStore_AnIDInTwoShards(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
	for _, project := range []string{"alpha", "beta"} {
		data, err := encodeAccrualDoc([]AccrualEntry{testEntry("same", project, config.StorageClassStandard, gib, 1, day(2027, 1, 5))}, nil)
		require.NoError(t, err)
		key := store.shardKey(accrualShard(project))
		f.objects[key], f.etags[key] = data, `"`+project+`"`
	}
	_, err := store.loadAccrual()
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
}

// deniedS3 is an s3API whose credentials may not get or put objects under
// accrual/: a policy scoped to the legacy objects.
type deniedS3 struct {
	s3API
	get, put bool
}

func accessDenied() error {
	return &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

func (d deniedS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if d.get && strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, accessDenied()
	}
	return d.s3API.GetObject(ctx, in, opts...)
}

func (d deniedS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if d.put && strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, accessDenied()
	}
	return d.s3API.PutObject(ctx, in, opts...)
}

// TestS3AccrualStore_AccessDenied: a policy scoped to global.json and
// projects/* gets an error naming the object, the permission, and the
// accrual/* resource the policy needs. A read refused isn't served from the
// mirror, even one that was written: a permission change mustn't hide
// behind an older copy.
func TestS3AccrualStore_AccessDenied(t *testing.T) {
	f := newFakeS3()
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	open := newS3Store(context.Background(), f, "test-bucket", "team/", &mirror).accrualStore().(*s3AccrualStore)
	r, err := open.loadAccrual()
	require.NoError(t, err)
	require.NoError(t, open.saveAccrual(testLedger(t), r.token))
	_, err = os.Stat(filepath.Join(filepath.Dir(mirror.path), "budgets.accrual.json"))
	require.NoError(t, err, "the mirror was written")

	get := newS3Store(context.Background(), deniedS3{s3API: f, get: true}, "test-bucket", "team/", &mirror).accrualStore()
	_, err = get.loadAccrual()
	require.ErrorIs(t, err, errAccrualAccessDenied)
	for _, want := range []string{"s3:GetObject", "s3://test-bucket/team/accrual/v1/", "arn:aws:s3:::test-bucket/team/accrual/*", "s3:PutObject"} {
		assert.Contains(t, err.Error(), want)
	}

	put := newS3Store(context.Background(), deniedS3{s3API: f, put: true}, "test-bucket", "team/", &mirror).accrualStore()
	r, err = put.loadAccrual()
	require.NoError(t, err)
	l := r.ledger
	l.Entries = append(l.Entries, testEntry("a2", "alpha", config.StorageClassStandard, gib, 1, day(2027, 2, 5)))
	err = put.saveAccrual(l, r.token)
	require.ErrorIs(t, err, errAccrualAccessDenied)
	assert.Contains(t, err.Error(), "s3:PutObject")
	assert.Contains(t, err.Error(), "arn:aws:s3:::test-bucket/team/accrual/*")
}

// unreachableGetS3 is an s3API that can't reach S3.
type unreachableGetS3 struct{ s3API }

func (unreachableGetS3) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("dial tcp: no route to host")
}

// TestS3AccrualStore_Mirror: with S3 unreachable, a mirror that was written
// for this location is served as a view (marked as the mirror's, which no
// save is made from), with no token and no time (it doesn't settle); one
// never written isn't (#1078), and nor is one another location's mirror
// wrote, or a local store's own ledger in the same file (the mirror is the
// default local store's file).
func TestS3AccrualStore_Mirror(t *testing.T) {
	f := newFakeS3()
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	down := newS3Store(context.Background(), unreachableGetS3{f}, "test-bucket", "team/", &mirror).accrualStore()
	_, err := down.loadAccrual()
	require.Error(t, err, "no mirror written yet")

	up := newS3Store(context.Background(), f, "test-bucket", "team/", &mirror).accrualStore()
	r, err := up.loadAccrual()
	require.NoError(t, err)
	l := testLedger(t)
	require.NoError(t, up.saveAccrual(l, r.token))

	got, err := down.loadAccrual()
	require.NoError(t, err)
	sameLedger(t, l, got.ledger, "the mirror")
	assert.True(t, got.mirror, "a view, which no save is made from")
	assert.Empty(t, got.token)
	assert.True(t, got.now.IsZero())

	elsewhere := newS3Store(context.Background(), unreachableGetS3{f}, "other-bucket", "team/", &mirror).accrualStore()
	_, err = elsewhere.loadAccrual()
	require.Error(t, err, "another location's mirror isn't served")

	own := mirror.accrualStore()
	r, err = own.loadAccrual()
	require.NoError(t, err, "a local store reads the file, whatever it mirrors")
	require.NoError(t, own.saveAccrual(r.ledger, r.token))
	_, err = down.loadAccrual()
	require.Error(t, err, "a local store's own ledger isn't served as the S3 store's mirror")
}

// failingGetS3 is an s3API whose gets fail with err.
type failingGetS3 struct {
	s3API
	err error
}

func (f failingGetS3) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, f.err
}

// TestS3AccrualStore_NoMirrorOnceTheCommandEnds: a read cut short by the
// command's end (its context canceled, or past its deadline) isn't S3 out
// of reach: it fails, and the mirror isn't served in its place.
func TestS3AccrualStore_NoMirrorOnceTheCommandEnds(t *testing.T) {
	f := newFakeS3()
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	up := newS3Store(context.Background(), f, "test-bucket", "team/", &mirror).accrualStore()
	r, err := up.loadAccrual()
	require.NoError(t, err)
	require.NoError(t, up.saveAccrual(testLedger(t), r.token))
	got, err := newS3Store(context.Background(), unreachableGetS3{f}, "test-bucket", "team/", &mirror).accrualStore().loadAccrual()
	require.NoError(t, err)
	require.True(t, got.mirror, "S3 out of reach: the mirror, or the case tests nothing")

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		down := newS3Store(context.Background(), failingGetS3{s3API: f, err: fmt.Errorf("operation error S3: GetObject: %w", cause)}, "test-bucket", "team/", &mirror).accrualStore()
		got, err := down.loadAccrual()
		require.ErrorIs(t, err, cause)
		assert.False(t, got.mirror)
	}
}

// onPutS3 is an s3API that calls onPut with how many PUTs it has made, after
// each.
type onPutS3 struct {
	*fakeS3
	n     *atomic.Int32
	onPut func(n int32)
}

func (s onPutS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	out, err := s.fakeS3.PutObject(ctx, in, opts...)
	s.onPut(s.n.Add(1))
	return out, err
}

// TestSaveAccrualMerged_StopsWhenTheCommandEnds: a save that keeps
// conflicting stops once the store's context ends (Ctrl-C): the backoff it
// is in is cut short, and no attempt follows. The error says why, with the
// conflict it was retrying.
func TestSaveAccrualMerged_StopsWhenTheCommandEnds(t *testing.T) {
	f := newFakeS3()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var at atomic.Int64
	client := onPutS3{fakeS3: f, n: &atomic.Int32{}, onPut: func(n int32) {
		if n == 6 { // the next backoff is 250 ms at least (mergeSaveDelay)
			at.Store(time.Now().UnixNano())
			time.AfterFunc(20*time.Millisecond, cancel)
		}
	}}
	store := newS3Store(ctx, client, "test-bucket", ".cargoship/", nil).accrualStore().(*s3AccrualStore)
	for _, key := range store.keys() {
		f.alwaysFail412[key] = true
	}
	_, err := saveAccrualMerged(store, nil, func(accrualRead, int) (AccrualLedger, error) { return testLedger(t), nil }, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "with the conflict it was retrying")
	require.NotZero(t, at.Load(), "six attempts conflicted, or the case tests nothing")
	assert.Less(t, time.Since(time.Unix(0, at.Load())), 200*time.Millisecond, "the backoff was cut short")
	assert.EqualValues(t, 6, client.n.Load(), "no attempt after the end")
}

// TestS3AccrualStore_AStaleWriterConflicts: a save from a read before
// another writer's write of the same shard is refused (If-Match its ETag at
// the read), and the other writer's shard is left as it wrote it.
func TestS3AccrualStore_AStaleWriterConflicts(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
	r, err := store.loadAccrual()
	require.NoError(t, err)
	require.NoError(t, store.saveAccrual(testLedger(t), r.token))

	stale, err := store.loadAccrual()
	require.NoError(t, err)
	fresh, err := store.loadAccrual()
	require.NoError(t, err)
	l := fresh.ledger.clone()
	l.Entries = append(l.Entries, testEntry("a2", "alpha", config.StorageClassStandard, gib, 1, day(2027, 2, 5)))
	require.NoError(t, store.saveAccrual(l, fresh.token))
	shard := store.shardKey(accrualShard("alpha"))
	written := bytes.Clone(f.objects[shard])

	s := stale.ledger.clone()
	s.Entries = append(s.Entries, testEntry("a3", "alpha", config.StorageClassStandard, gib, 1, day(2027, 2, 6)))
	require.ErrorIs(t, store.saveAccrual(s, stale.token), ErrBudgetStoreConflict)
	assert.Equal(t, written, f.objects[shard], "the other writer's shard is as it wrote it")
}

// substrateS3At is an S3 client on an in-process Substrate emulator, with a
// bucket, every response's Date header at, through a proxy, so a test can
// tell S3's time from this host's; a zero at leaves the emulator's.
func substrateS3At(t *testing.T, at time.Time) *s3.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("the Substrate emulator: not in -short")
	}
	ts := substrate.StartTestServer(t)
	endpoint := ts.URL
	if !at.IsZero() {
		target, err := url.Parse(ts.URL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.ModifyResponse = func(r *http.Response) error {
			r.Header.Set("Date", at.UTC().Format(http.TimeFormat))
			return nil
		}
		ps := httptest.NewServer(proxy)
		t.Cleanup(ps.Close)
		endpoint = ps.URL
	}
	client := s3.NewFromConfig(aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String("accrual-test")})
	require.NoError(t, err)
	return client
}

// storeTime is the time substrateS3At's responses give, far from this
// host's.
var storeTime = time.Date(2035, 1, 1, 12, 0, 0, 0, time.UTC)

// everyShardLedger is a valid ledger with an entry in every shard.
func everyShardLedger(t *testing.T) AccrualLedger {
	t.Helper()
	var l AccrualLedger
	seen := map[int]bool{}
	for i := 0; len(seen) < accrualShards; i++ {
		project := fmt.Sprintf("project-%d", i)
		if seen[accrualShard(project)] {
			continue
		}
		seen[accrualShard(project)] = true
		l.Entries = append(l.Entries, testEntry("e-"+project, project, config.StorageClassStandard, gib, 1, day(2027, 1, 5)))
	}
	require.NoError(t, l.Validate())
	return l
}

// TestS3AccrualStore_DateHeader: the time a read gives, which settles the
// ledger, is S3's (the Date header of its responses), not this host's: for
// an absent ledger (404s), and for a ledger with every object written (GETs
// alone); and the store's conditional writes hold against a real S3 API.
func TestS3AccrualStore_DateHeader(t *testing.T) {
	client := substrateS3At(t, storeTime)
	store := newS3Store(context.Background(), client, "accrual-test", "team/", nil).accrualStore()

	r, err := store.loadAccrual()
	require.NoError(t, err)
	assert.Equal(t, storeTime, r.now, "a 404's Date")
	require.Equal(t, time.UTC, r.now.Location())

	l := everyShardLedger(t)
	require.NoError(t, store.saveAccrual(l, r.token))
	require.ErrorIs(t, store.saveAccrual(AccrualLedger{}, r.token), ErrBudgetStoreConflict, "If-None-Match")

	got, err := store.loadAccrual()
	require.NoError(t, err)
	sameLedger(t, l, got.ledger, "round trip")
	assert.Equal(t, storeTime, got.now, "the GETs' Date, with every object there")

	stale := got
	again, err := store.loadAccrual()
	require.NoError(t, err)
	changed := again.ledger.clone()
	changed.Entries[0].RawBytes++
	require.NoError(t, store.saveAccrual(changed, again.token))
	moved := stale.ledger.clone()
	moved.Entries[0].RawBytes += 2
	require.ErrorIs(t, store.saveAccrual(moved, stale.token), ErrBudgetStoreConflict, "If-Match")
}
