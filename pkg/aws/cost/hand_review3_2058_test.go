package cost

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2058 review, round 3: a close by hand's own save settles, as every save
// on S3 does, which must keep its mark, so it writes meta.json; and a close
// whose mark is under way finishes whatever became of its entry since.

// datedS3 is the fake S3 with S3's Date on every response it reads or
// writes, as S3 sends it, so a store's saves settle as they do on S3. The
// fake sends none, and its saves never settle.
type datedS3 struct {
	*fakeS3
}

// datedMetadata is response metadata whose raw response's Date is now.
func datedMetadata() middleware.Metadata {
	resp := &smithyhttp.Response{Response: &http.Response{Header: http.Header{"Date": {time.Now().UTC().Format(http.TimeFormat)}}}}
	_, md, _ := awsmiddleware.AddRawResponse{}.HandleDeserialize(context.Background(), middleware.DeserializeInput{},
		middleware.DeserializeHandlerFunc(func(context.Context, middleware.DeserializeInput) (middleware.DeserializeOutput, middleware.Metadata, error) {
			return middleware.DeserializeOutput{RawResponse: resp}, middleware.Metadata{}, nil
		}))
	return md
}

func (d *datedS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := d.fakeS3.GetObject(ctx, in, opts...)
	if out != nil {
		out.ResultMetadata = datedMetadata()
	}
	return out, err
}

func (d *datedS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	out, err := d.fakeS3.PutObject(ctx, in, opts...)
	if out != nil {
		out.ResultMetadata = datedMetadata()
	}
	return out, err
}

// serializeStore is an S3 to run a pin on, and how to open a store on it,
// or on a hook of it.
type serializeStore struct {
	api   s3API
	store func(api s3API) *s3Store
}

// serializeStores is the fake S3, the fake with S3's Date (datedS3), and
// the Substrate emulator, which -short skips.
func serializeStores() map[string]func(t *testing.T) serializeStore {
	on := func(bucket string) func(api s3API) *s3Store {
		return func(api s3API) *s3Store { return newS3Store(context.Background(), api, bucket, ".cargoship/", nil) }
	}
	return map[string]func(t *testing.T) serializeStore{
		"the fake": func(t *testing.T) serializeStore {
			isolateBudgetStore(t)
			return serializeStore{api: newFakeS3(), store: on("test-bucket")}
		},
		"the fake with S3's Date": func(t *testing.T) serializeStore {
			isolateBudgetStore(t)
			return serializeStore{api: &datedS3{fakeS3: newFakeS3()}, store: on("test-bucket")}
		},
		"Substrate": func(t *testing.T) serializeStore {
			isolateBudgetStore(t)
			return serializeStore{api: substrateS3At(t, time.Time{}), store: on("accrual-test")}
		},
	}
}

// putKeys is an S3 that records the key of each PUT.
type putKeys struct {
	s3API
	mu   sync.Mutex
	keys []string
}

func (p *putKeys) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	p.mu.Lock()
	p.keys = append(p.keys, *in.Key)
	p.mu.Unlock()
	return p.s3API.PutObject(ctx, in, opts...)
}

// TestPlanHand_ACloseKeepsItsMarkThroughItsSavesSettle (M1): every save on
// S3 settles, its read dated by S3's Date, and a close's own planned ledger
// has its entry closed already. The settle keeps the close's mark, so the
// save writes it, in meta.json. Before, the settle dropped it, as a mark
// whose entry is closed.
func TestPlanHand_ACloseKeepsItsMarkThroughItsSavesSettle(t *testing.T) {
	out, _, changed := planHandOf(t, handReq(HandClose), handAll, girEntry())
	require.True(t, changed)
	require.Equal(t, testClosing(), out.Closing)
	settled, err := out.Settle(SettlementBoundary(handRan), handRan)
	require.NoError(t, err)
	assert.Equal(t, testClosing(), settled.Closing, "the save writes its mark")
}

// TestS3Manager_ACloseByHandWritesMetaJSONFirst (M1): on an S3 whose
// responses carry S3's Date, so its saves settle, a close by hand writes
// meta.json, with its mark, before the entry's shard, and the ledger holds
// the mark after. Before, it wrote only the shard there.
func TestS3Manager_ACloseByHandWritesMetaJSONFirst(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -1)
	for name, mk := range serializeStores() {
		t.Run(name, func(t *testing.T) {
			f := mk(t)
			x := girEntry()
			x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
			seedAccrual(t, f.store(f.api), x)
			req := handReq(HandClose)
			req.At = at
			keys := &putKeys{s3API: f.api}
			_, err := testManager(t, f.store(keys), nil).ChangeEntry(ctx, req, true)
			require.NoError(t, err)
			require.NotEmpty(t, keys.keys)
			assert.Equal(t, ".cargoship/accrual/v1/meta.json", keys.keys[0], "meta.json first: %v", keys.keys)
			r, err := f.store(f.api).accrualStore().loadAccrual()
			require.NoError(t, err)
			require.Len(t, r.ledger.Closing, 1, "the mark is written")
			assert.Equal(t, "x", r.ledger.Closing[0].Entry)
		})
	}
}

// TestPlanHand_ACloseUnderWayFinishesWhateverBecameOfItsEntry (L1): a close
// whose save wrote its mark but not its close, as a failed shard PUT
// leaves it, finishes when run again, as a half-done re-attribute does,
// though a later month's settlement took the entry's accrual past --at, or
// a listing measured it after --at: its close is at the latest of --at,
// the settled point and its latest close, and the report says when
// (ClosesAt), its storage counted to then, which errs high. Another change
// is still refused, naming it. Before, the same command was refused as
// before the settled point, or the listing's close, and each refusal named
// the other.
func TestPlanHand_ACloseUnderWayFinishesWhateverBecameOfItsEntry(t *testing.T) {
	settledTo, measured := day(2027, 3, 1), handTime.AddDate(0, 0, 5)
	under := func() AccrualLedger {
		return AccrualLedger{Entries: []AccrualEntry{girEntry()}, Closing: testClosing()}
	}
	for name, tc := range map[string]struct {
		ledger         func(t *testing.T) AccrualLedger
		end            time.Time
		bytes, objects int64 // open at the close
	}{
		"settled past --at": {func(t *testing.T) AccrualLedger {
			l, err := under().Settle(settledTo, handRan)
			require.NoError(t, err)
			require.Equal(t, settledTo, entryByID(t, l, "x").AccrueFrom, "settled past --at, or the case tests nothing")
			return l
		}, settledTo, 10 * gib, 10},
		"measured after --at": {func(t *testing.T) AccrualLedger {
			l := under()
			l.Entries[0].Closes = []AccrualClose{{ID: "measured", At: measured, RemainingBytes: 5 * gib, RemainingObjects: 5, Reason: CloseReconcile}}
			return l
		}, measured, 5 * gib, 5},
	} {
		t.Run(name, func(t *testing.T) {
			l := tc.ledger(t)
			require.NoError(t, l.Validate())
			later := handReq(HandClose)
			later.At = tc.end.Add(time.Hour)
			for _, req := range []HandRequest{handReq(HandReattribute), later} {
				_, _, _, err := planHand(l, req, handRan, handAll)
				require.ErrorIs(t, err, ErrHandChange, "%s", req.Op)
				assert.Contains(t, err.Error(), "run budget entry close again with --at 2027-02-09T00:00:00Z to finish it")
			}

			out, rep, changed, err := planHand(l, handReq(HandClose), handRan, handAll)
			require.NoError(t, err, "the same command finishes it")
			assert.True(t, changed)
			assert.Equal(t, tc.end, rep.ClosesAt, "its storage is counted to then")
			end, closed := closedOf(t, out, "x")
			require.True(t, closed)
			assert.Equal(t, tc.end, end)
			want := earlyDeletion(entryByID(t, l, "x"), tc.bytes, tc.objects, tc.end)
			require.Positive(t, want.ListCost, "the close is inside the minimum, or the case tests nothing")
			assertAmount(t, want.ListCost, want.NetCost, rep.EarlyDeletion, "the rest of the minimum, at the close")
			require.NoError(t, out.Validate())
			_, _, changed, err = planHand(out, handReq(HandClose), handRan, handAll)
			require.NoError(t, err, "and again")
			assert.False(t, changed, "writes nothing again")
		})
	}
}
