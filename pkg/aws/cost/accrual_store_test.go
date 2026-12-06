package cost

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		{"refused by Validate", `{"format": 1, "entries": [{"id": "", "class": "STANDARD"}]}`, ErrBudgetStoreCorrupt},
		{"a newer format", `{"format": 2, "entries": "a shape this build doesn't know"}`, errAccrualNewerFormat},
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
	l.Digests = map[string]AccrualDigest{"alpha": {Carried: AccrualCount{Records: 2, Bytes: 10}}}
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
			return s.shardKey(3), []byte(`{"format": 2}`)
		}, errAccrualNewerFormat},
		{"unparseable", func(s *s3AccrualStore) (string, []byte) {
			return s.metaKey(), []byte(`{"format": 1`)
		}, ErrBudgetStoreCorrupt},
		{"misplaced", func(s *s3AccrualStore) (string, []byte) {
			e := testEntry("a1", "alpha", config.StorageClassStandard, gib, 1, day(2027, 1, 5))
			data, err := encodeAccrualDoc([]AccrualEntry{e}, nil)
			require.NoError(t, err)
			return s.shardKey((accrualShard("alpha") + 1) % accrualShards), data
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
// is served, with no token (a save from it can only create objects) and no
// time (it doesn't settle); one never written isn't (#1078).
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
	assert.Empty(t, got.token)
	assert.True(t, got.now.IsZero())
}

// substrateS3 is an S3 client on an in-process Substrate emulator, with a
// bucket.
func substrateS3(t *testing.T) *s3.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("the Substrate emulator: not in -short")
	}
	ts := substrate.StartTestServer(t)
	client := s3.NewFromConfig(aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(ts.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String("accrual-test")})
	require.NoError(t, err)
	return client
}

// TestS3AccrualStore_DateHeader: the time a read gives, which settles the
// ledger, is S3's (the Date header of its responses), not this host's, for
// an absent ledger and for a written one; and the store's conditional
// writes hold against a real S3 API.
func TestS3AccrualStore_DateHeader(t *testing.T) {
	client := substrateS3(t)
	store := newS3Store(context.Background(), client, "accrual-test", "team/", nil).accrualStore()

	r, err := store.loadAccrual()
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), r.now, time.Minute, "a 404's Date")
	require.Equal(t, time.UTC, r.now.Location())

	l := testLedger(t)
	require.NoError(t, store.saveAccrual(l, r.token))
	require.ErrorIs(t, store.saveAccrual(AccrualLedger{}, r.token), ErrBudgetStoreConflict)

	got, err := store.loadAccrual()
	require.NoError(t, err)
	sameLedger(t, l, got.ledger, "round trip")
	assert.WithinDuration(t, time.Now(), got.now, time.Minute, "a GET's Date")
}
