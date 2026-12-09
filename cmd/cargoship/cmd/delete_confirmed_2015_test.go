package cmd

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// answeringDeleter answers each DeleteObjects with the keys of the request
// it lists deleted and those it lists refused, and records whether the
// request was quiet.
type answeringDeleter struct {
	deleted, refused map[string]bool
	quiet            []bool
}

func (d *answeringDeleter) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	d.quiet = append(d.quiet, aws.ToBool(in.Delete.Quiet))
	out := &s3.DeleteObjectsOutput{}
	for _, o := range in.Delete.Objects {
		k := aws.ToString(o.Key)
		switch {
		case d.refused[k]:
			out.Errors = append(out.Errors, types.Error{Key: o.Key, Code: aws.String("AccessDenied"), Message: aws.String("Access Denied")})
		case d.deleted[k]:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: o.Key})
		}
	}
	return out, nil
}

// HeadObject finds each key the fake lists deleted gone, and every other
// one still stored: it deletes nothing.
func (d *answeringDeleter) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if d.deleted[aws.ToString(in.Key)] {
		return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"}
	}
	return &s3.HeadObjectOutput{}, nil
}

// TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted pins #2015. In
// Quiet mode a DeleteObjects answer lists only the keys it couldn't delete,
// and deleteKeyBatches counted every other key deleted: an answer that
// listed nothing, from an endpoint that deleted nothing, read as every key
// deleted, and its keys as confirmed. It asks for each key's result, counts
// a key deleted only when the answer lists it so, and reports a key the
// answer doesn't list as a per-key error, and doesn't confirm it.
func TestDeleteKeyBatches_CountsOnlyWhatTheAnswerListsDeleted(t *testing.T) {
	keys := []string{"p/uploads/u/a", "p/uploads/u/b", "p/uploads/u/c"}
	for _, tc := range []struct {
		name             string
		deleted, refused []string
		wantDeleted      []string
		wantFailed       map[string]string // key: code
	}{
		{name: "each key listed deleted", deleted: keys, wantDeleted: keys, wantFailed: map[string]string{}},
		{name: "an answer that lists nothing confirms nothing", wantFailed: map[string]string{
			keys[0]: "NotConfirmed", keys[1]: "NotConfirmed", keys[2]: "NotConfirmed"}},
		{name: "one deleted, one refused, one not listed", deleted: keys[:1], refused: keys[1:2],
			wantDeleted: keys[:1], wantFailed: map[string]string{keys[1]: "AccessDenied", keys[2]: "NotConfirmed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := func(ks []string) map[string]bool {
				m := map[string]bool{}
				for _, k := range ks {
					m[k] = true
				}
				return m
			}
			d := &answeringDeleter{deleted: set(tc.deleted), refused: set(tc.refused)}
			confirmed, failed, err := deleteKeyBatches(context.Background(), d, "b", keys, 0, nil)
			require.NoError(t, err)
			assert.Equal(t, []bool{false}, d.quiet, "each key's result is asked for")
			assert.Len(t, confirmed, len(tc.wantDeleted))
			got := map[string]string{}
			for _, e := range failed {
				got[aws.ToString(e.Key)] = aws.ToString(e.Code)
			}
			assert.Equal(t, tc.wantFailed, got)
			assert.Len(t, failed, len(tc.wantFailed), "one error a key: %v", failed)
			assert.Equal(t, tc.wantDeleted, confirmed, "what is confirmed deleted")
		})
	}
}

// deleteEndpoint is an S3 endpoint for deleteKeyBatches: it answers each
// DeleteObjects with answer, given the keys sent, and each HEAD with 404 for
// a key in gone, 500 for one in failing, and 200 otherwise.
type deleteEndpoint struct {
	answer        func(keys []string) string
	status        int                      // of each DeleteObjects answer, 200 when unset
	statusOf      func(keys []string) int  // when set, the status of the answer to keys
	cut           func(body string) string // when set, the part of each answer sent, short of its Content-Length
	gone, failing map[string]bool
	late          *lateWriter // when set, the client's HTTP client
	mu            sync.Mutex
	heads         []string
}

func (d *deleteEndpoint) client(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			var req struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var keys []string
			for _, o := range req.Objects {
				keys = append(keys, o.Key)
			}
			body := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + d.answer(keys) + `</DeleteResult>`
			status := d.status
			if d.statusOf != nil {
				status = d.statusOf(keys)
			}
			w.Header().Set("Content-Type", "application/xml")
			if d.cut != nil {
				// Part of it is sent, and the server closes the connection
				// once the handler returns short of its Content-Length, as an
				// answer cut off ends.
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				body = d.cut(body)
			}
			if status != 0 {
				w.WriteHeader(status)
			}
			_, _ = io.WriteString(w, body)
		case r.Method == http.MethodHead:
			d.mu.Lock()
			d.heads = append(d.heads, key)
			d.mu.Unlock()
			switch {
			case d.gone[key]:
				w.WriteHeader(http.StatusNotFound)
			case d.failing[key]:
				w.WriteHeader(http.StatusInternalServerError)
			}
		default:
			http.Error(w, "the test endpoint doesn't serve "+r.Method, http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	var hc s3.HTTPClient = awshttp.NewBuildableClient()
	if d.late != nil {
		hc = d.late
	}
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1; o.HTTPClient = copiedBodies{hc} })
}

// copiedBodies sends each request with a copy of its body (#2082). The SDK
// closes a request's body as soon as its answer's head is in (smithy-go's
// ClientHandler), and a body it closed answers WriteTo with io.EOF
// (aws/smithy-go#719; its fix, aws/smithy-go#728, is in no release). Once
// net/http has sent a body, its writing goroutine reads the body once more,
// for any bytes past its Content-Length, and takes that io.EOF for a write
// error: it closes the connection, which the answer is still being read
// from, and the answer reads as "use of closed network connection". A fake
// as fast as deleteEndpoint answers a fraction of a millisecond after the
// request's last byte, and that goroutine ends its write microseconds after
// it, unless a loaded runner deschedules it there: CI's coverage job did. A
// copy is net/http's own, and the SDK closes only its own body. The answer
// unread is S3's to give too: deleteKeyBatches then HEADs each key, and a
// key deleted is still confirmed, by its HEAD's 404. This fake's HEAD
// answers 200 for each key not in gone, so in these tests a key it answered
// deleted read as still stored.
//
// copiedBodies can go once a smithy-go release ships aws/smithy-go#728's
// fix: TestDeleteEndpoint_ReadsAnAnswerInBeforeItsRequestsWriteEnds, run
// without it, shows when. CargoShip's own clients meet the same race,
// which #2085 tracks.
type copiedBodies struct{ c s3.HTTPClient }

// Do sends a copy of r, with a copy of its body.
func (b copiedBodies) Do(r *http.Request) (*http.Response, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return b.c.Do(r)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("copy the request's body: %w", err)
	}
	c := r.Clone(r.Context())
	c.Body = io.NopCloser(bytes.NewReader(body))
	return b.c.Do(c)
}

// lateWriter is an HTTP client whose connection, once net/http has sent a
// request's last byte, holds the goroutine that sent it until the SDK reads
// the request's answer: a loaded runner can deschedule that goroutine there
// for as long, while a fake as fast as deleteEndpoint answers (#2082). The
// goroutine then ends the request's write after its answer is in.
type lateWriter struct {
	c     *http.Client
	mu    sync.Mutex
	gate  *lateGate // the request in flight's
	lates int       // the writes it held the end of until their answer was read
}

// lateGate is a request's: answered is closed at the first read of its
// answer, wrote gets the result of its write, and closed is the channel of
// the connection that held its write.
type lateGate struct {
	answered chan struct{}
	wrote    chan error
	closed   chan struct{}
}

func newLateWriter(t *testing.T) *lateWriter {
	t.Helper()
	w := &lateWriter{}
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lateConn{Conn: c, w: w, closed: make(chan struct{})}, nil
	}}
	t.Cleanup(tr.CloseIdleConnections)
	w.c = &http.Client{Transport: tr}
	return w
}

// lateWait is how long a lateWriter waits on its other side before it goes
// on regardless, so a test fails rather than hangs.
const lateWait = 10 * time.Second

// Do sends r, and holds its write's end until its answer is read.
func (w *lateWriter) Do(r *http.Request) (*http.Response, error) {
	if r.ContentLength <= 0 {
		return w.c.Do(r)
	}
	g := &lateGate{answered: make(chan struct{}), wrote: make(chan error, 1)}
	w.mu.Lock()
	w.gate = g
	w.mu.Unlock()
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			select {
			case g.wrote <- i.Err:
			default:
			}
		},
	}))
	resp, err := w.c.Do(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &lateAnswer{ReadCloser: resp.Body, w: w, g: g}
	return resp, nil
}

// held is the gate of the request whose write c holds.
func (w *lateWriter) held(c *lateConn) *lateGate {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.gate != nil {
		w.gate.closed = c.closed
	}
	return w.gate
}

// lateConn is a lateWriter's connection.
type lateConn struct {
	net.Conn
	w      *lateWriter
	once   sync.Once
	closed chan struct{}
}

// Write sends p, and when p ends a DeleteObjects request's body, holds the
// goroutine that sent it until the request's answer is read.
func (c *lateConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil || !bytes.HasSuffix(p, []byte("</Delete>")) {
		return n, err
	}
	if g := c.w.held(c); g != nil {
		select {
		case <-g.answered:
			c.w.mu.Lock()
			c.w.lates++
			c.w.mu.Unlock()
		case <-time.After(lateWait):
		}
	}
	return n, err
}

// Close closes the connection, and its closed channel.
func (c *lateConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// lateAnswer is the answer of a request a lateWriter sent. Its first read
// lets the request's write end, and waits for it: for its connection to
// close, too, when the write failed, as net/http then closes it.
type lateAnswer struct {
	io.ReadCloser
	w    *lateWriter
	g    *lateGate
	once sync.Once
}

func (a *lateAnswer) release() {
	a.once.Do(func() {
		close(a.g.answered)
		var err error
		select {
		case err = <-a.g.wrote:
		case <-time.After(lateWait):
		}
		if err == nil {
			return
		}
		a.w.mu.Lock()
		closed := a.g.closed
		a.w.mu.Unlock()
		select {
		case <-closed:
		case <-time.After(lateWait):
		}
	})
}

// Read reads the answer, once the request's write has ended.
func (a *lateAnswer) Read(p []byte) (int, error) {
	a.release()
	return a.ReadCloser.Read(p)
}

// Close closes the answer, once the request's write has ended.
func (a *lateAnswer) Close() error {
	a.release()
	return a.ReadCloser.Close()
}

// cutHalf, cutBeforeRoot and cutInsideRoot cut a DeleteObjects answer
// short: halfway, before its root element, and inside it, after its start
// tag.
func cutHalf(b string) string { return b[:len(b)/2] }

func cutBeforeRoot(b string) string { return b[:strings.Index(b, "<DeleteResult")] }

func cutInsideRoot(b string) string {
	root := strings.Index(b, "<DeleteResult")
	return b[:root+strings.Index(b[root:], ">")+1+len("<Del")]
}

// rawDeleted lists keys deleted in a DeleteObjects answer as they are, with
// no XML escaping: a raw CR, as S3 may send one.
func rawDeleted(keys []string) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("<Deleted><Key>" + k + "</Key></Deleted>")
	}
	return b.String()
}

// TestDeleteEndpoint_ReadsAnAnswerInBeforeItsRequestsWriteEnds pins #2082.
// TestDeleteS3ObjectsConfirmed_ConfirmsTheKeysItsAnswersConfirm failed under
// CI's coverage load: the answer to a batch read as "use of closed network
// connection", so every key of it was HEADed, and none confirmed. A
// request whose answer is in before net/http's writing goroutine has ended
// its write (lateWriter) is that order made certain (copiedBodies).
func TestDeleteEndpoint_ReadsAnAnswerInBeforeItsRequestsWriteEnds(t *testing.T) {
	keys := make([]string, 1000) // a body past net/http's write buffer, sent before its write ends
	for i := range keys {
		keys[i] = fmt.Sprintf("p/uploads/u/files/f%04d", i)
	}
	late := newLateWriter(t)
	d := &deleteEndpoint{answer: rawDeleted, late: late}
	confirmed, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", keys, 0, nil)
	require.NoError(t, err)
	if len(failed) > 0 {
		t.Fatalf("%d key(s) not confirmed, the first %s: %s", len(failed), aws.ToString(failed[0].Key), aws.ToString(failed[0].Message))
	}
	assert.Equal(t, keys, confirmed)
	assert.Empty(t, d.heads, "an answer read HEADs no key")
	late.mu.Lock()
	defer late.mu.Unlock()
	assert.Equal(t, 1, late.lates, "the request's write ended after its answer was in")
}

// TestDeleteKeyBatches_HeadsAKeyItsAnswerDoesntConfirm pins the #2035
// review's M1. A key the DeleteObjects answer doesn't list as deleted was
// NotConfirmed, but the answer's keys aren't always the keys sent: XML reads
// a raw CR as an LF, so a direct upload's "Icon\r", common on macOS, came
// back as "Icon\n", and an answer with a character XML can't carry, such as
// U+0001, failed to parse at all, and failed the batch. Each such delete
// failed every run, of keys S3 had deleted. A key the answer doesn't confirm
// is HEADed: a 404 is a delete done. An answer that can't be read HEADs
// each key of its batch. A key still stored is NotConfirmed, as before.
func TestDeleteKeyBatches_HeadsAKeyItsAnswerDoesntConfirm(t *testing.T) {
	icon, ctrl := "p/uploads/u/files/Icon\r", "p/uploads/u/files/x\x01y"
	for _, tc := range []struct {
		name          string
		keys          []string
		answer        func(keys []string) string
		status        int
		cut           func(string) string
		gone, failing []string
		wantErr       string
		wantDeleted   int
		wantFailed    map[string]string // key: what its message holds
		wantHeads     []string
	}{
		{name: "a CR the answer reads as an LF, of a key S3 no longer stores, is deleted",
			keys: []string{icon, "p/uploads/u/files/a"}, answer: rawDeleted, gone: []string{icon},
			wantDeleted: 2, wantFailed: map[string]string{}, wantHeads: []string{icon}},
		{name: "an empty answer, of a key S3 still stores, isn't confirmed",
			keys: []string{"p/uploads/u/files/a"}, answer: func([]string) string { return "" },
			wantFailed: map[string]string{"p/uploads/u/files/a": "doesn't list it as deleted, and it is still stored"},
			wantHeads:  []string{"p/uploads/u/files/a"}},
		{name: "an answer that can't be read, of keys S3 no longer stores, is a delete done",
			keys: []string{ctrl, "p/uploads/u/files/a"}, answer: func([]string) string { return "<Deleted><Key>&#x1;</Key></Deleted>" },
			gone: []string{ctrl, "p/uploads/u/files/a"}, wantDeleted: 2, wantFailed: map[string]string{},
			wantHeads: []string{ctrl, "p/uploads/u/files/a"}},
		{name: "an answer that can't be read, of a key S3 still stores, isn't confirmed",
			keys: []string{ctrl}, answer: func([]string) string { return "<Deleted><Key>&#x1;</Key></Deleted>" },
			wantFailed: map[string]string{ctrl: "couldn't be read"}, wantHeads: []string{ctrl}},
		{name: "a HEAD that fails leaves it unconfirmed, and says why",
			keys: []string{"p/uploads/u/files/a"}, answer: func([]string) string { return "" },
			failing:    []string{"p/uploads/u/files/a"},
			wantFailed: map[string]string{"p/uploads/u/files/a": "a HEAD of it failed"}, wantHeads: []string{"p/uploads/u/files/a"}},
		{name: "an error answer that can't be read stops the batch, as one that can does",
			keys: []string{"p/uploads/u/files/a"}, status: http.StatusInternalServerError,
			answer: func([]string) string { return "<Code>&#x1;</Code>" }, wantErr: "delete batch 0-1"},
		// #2035 review round 2, L1: the SDK gives a DeserializationError for
		// an error answer cut short too, so a throttled batch was HEADed key
		// by key, up to 1,000 HEADs, and the run went on.
		{name: "an error answer cut short stops the batch", keys: []string{"p/uploads/u/files/a"},
			status: http.StatusServiceUnavailable, cut: cutHalf, gone: []string{"p/uploads/u/files/a"},
			answer: func([]string) string { return "" }, wantErr: "delete batch 0-1"},
		// #2035 review round 3, nit: a 2xx answer cut short before its root
		// element is read is a failed request to the SDK (unexpected EOF),
		// not a DeserializationError, so it stops the batch; one cut short
		// inside its root element is one, so each key of its batch is HEADed.
		{name: "a 200 answer cut short before its root element stops the batch: the SDK reads it as a failed request",
			keys: []string{"p/uploads/u/files/a"}, cut: cutBeforeRoot, gone: []string{"p/uploads/u/files/a"}, answer: rawDeleted,
			wantErr: "delete batch 0-1"},
		{name: "a 200 answer cut short inside its root element is HEADed key by key, and the batch completes",
			keys: []string{"p/uploads/u/files/a", "p/uploads/u/files/b"}, cut: cutInsideRoot, gone: []string{"p/uploads/u/files/a"},
			answer: rawDeleted, wantDeleted: 1, wantFailed: map[string]string{"p/uploads/u/files/b": "couldn't be read"},
			wantHeads: []string{"p/uploads/u/files/a", "p/uploads/u/files/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := func(ks []string) map[string]bool {
				m := map[string]bool{}
				for _, k := range ks {
					m[k] = true
				}
				return m
			}
			d := &deleteEndpoint{answer: tc.answer, status: tc.status, cut: tc.cut, gone: set(tc.gone), failing: set(tc.failing)}
			confirmed, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", tc.keys, 0, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, d.heads, "nothing is HEADed")
				return
			}
			require.NoError(t, err)
			assert.Len(t, confirmed, tc.wantDeleted, "deleted")
			got := map[string]string{}
			for _, e := range failed {
				assert.Equal(t, "NotConfirmed", aws.ToString(e.Code))
				got[aws.ToString(e.Key)] = aws.ToString(e.Message)
			}
			require.Len(t, got, len(tc.wantFailed), "%v", got)
			assert.Len(t, failed, len(tc.wantFailed), "one error a key: %v", failed)
			for k, msg := range tc.wantFailed {
				assert.Contains(t, got[k], msg, "%q", k)
			}
			assert.ElementsMatch(t, tc.wantHeads, d.heads, "what is HEADed")
		})
	}
}

// TestDeleteKeyBatches_NamesARefusalOfAKeyAsXMLReadsIt: a refusal whose key
// XML read as another, "Icon\n" for "Icon\r", is no key sent. The key sent
// is HEADed, and still stored, so it isn't confirmed; and the refusal is
// reported as it came, so S3's reason isn't lost.
func TestDeleteKeyBatches_NamesARefusalOfAKeyAsXMLReadsIt(t *testing.T) {
	icon := "p/uploads/u/files/Icon\r"
	d := &deleteEndpoint{answer: func(keys []string) string {
		return "<Error><Key>" + keys[0] + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>"
	}}
	confirmed, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", []string{icon}, 0, nil)
	require.NoError(t, err)
	assert.Empty(t, confirmed)
	got := map[string]string{}
	for _, e := range failed {
		got[aws.ToString(e.Key)] = aws.ToString(e.Code)
	}
	assert.Equal(t, map[string]string{icon: "NotConfirmed", "p/uploads/u/files/Icon\n": "AccessDenied"}, got)
	assert.Len(t, failed, 2, "the key sent, and the refusal as it came: %v", failed)
	assert.Equal(t, []string{icon}, d.heads)
}

// TestDeleteKeyBatches_ConfirmsEachKeyOnceAcrossBatches pins the #2035
// review round 2's L2. A refusal of "Icon\r" that XML read as "Icon\n" puts
// two errors in failed for one key, by design, and confirmedKeys took
// deleted plus len(failed) as the number of keys sent. So when a later
// batch failed outright, its first key, never deleted, was returned as
// confirmed, and the budget store closed it. The keys confirmed are those
// the answers confirmed, and each key not confirmed is counted once.
func TestDeleteKeyBatches_ConfirmsEachKeyOnceAcrossBatches(t *testing.T) {
	icon := "p/uploads/u/files/Icon\r"
	keys := []string{icon}
	for i := range 1000 {
		keys = append(keys, fmt.Sprintf("p/uploads/u/files/f%04d", i))
	}
	d := &deleteEndpoint{
		answer: func(sent []string) string {
			if sent[0] != icon {
				return ""
			}
			return "<Error><Key>" + icon + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>" +
				rawDeleted(sent[1:])
		},
		statusOf: func(sent []string) int {
			if sent[0] != icon {
				return http.StatusInternalServerError // the second batch fails outright
			}
			return http.StatusOK
		},
	}
	confirmed, failed, err := deleteKeyBatches(context.Background(), d.client(t), "b", keys, 0, nil)
	require.ErrorContains(t, err, "delete batch 1000-1001")
	assert.Len(t, confirmed, 999)
	assert.Len(t, failed, 2, "the key sent, and the refusal as it came: %v", failed)
	assert.Equal(t, keys[1:1000], confirmed, "the second batch's key isn't confirmed")
	assert.Equal(t, 1, manifest.UnconfirmedCount(keys, confirmed, failed), "one key isn't deleted")
}

// TestDeleteS3ObjectsConfirmed_CountsEachKeyItCouldntDeleteOnce: the two
// errors of a refusal XML misread are one key, so the error says "1
// object(s)", and names both.
func TestDeleteS3ObjectsConfirmed_CountsEachKeyItCouldntDeleteOnce(t *testing.T) {
	icon := "p/uploads/u/files/Icon\r"
	d := &deleteEndpoint{answer: func(sent []string) string {
		return "<Error><Key>" + icon + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>" +
			rawDeleted(sent[1:])
	}}
	keys := []string{icon, "p/uploads/u/files/a"}
	n, confirmed, err := deleteS3ObjectsConfirmed(context.Background(), d.client(t), "b", keys)
	require.Error(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, keys[1:], confirmed)
	assert.Contains(t, err.Error(), "1 object(s) failed to delete: ")
	assert.Contains(t, err.Error(), "Icon\n: Access Denied", "the refusal as it came is named")
}

// TestDeleteS3ObjectsConfirmed_ConfirmsTheKeysItsAnswersConfirm pins the
// #2035 review round 3's structural item. confirmedKeys inferred the keys
// confirmed from the count deleted and the keys of the errors: the first
// that many keys without one. A refusal XML misread, "Icon\n" for "Icon\r",
// names no key of its batch, but can name a key of another, a real "Icon\n",
// deleted: that key read as refused, and the key after the last one taken
// was taken in its place. With a later batch failed outright, that was a key
// never deleted, confirmed, and a key confirmed wrongly is how a manifest is
// removed while its object stays. The count of the keys not deleted counted
// the real "Icon\n" too. The keys confirmed are those the answers confirm.
func TestDeleteS3ObjectsConfirmed_ConfirmsTheKeysItsAnswersConfirm(t *testing.T) {
	icon, iconLF := "p/uploads/u/files/Icon\r", "p/uploads/u/files/Icon\n"
	batch := func(first, tag string) []string {
		ks := []string{first}
		for i := range 999 {
			ks = append(ks, fmt.Sprintf("p/uploads/u/files/%s%04d", tag, i))
		}
		return ks
	}
	b1, b2, never := batch(icon, "f"), batch(iconLF, "g"), "p/uploads/u/files/z"
	both := append(append([]string{}, b1...), b2...)
	for _, tc := range []struct {
		name    string
		keys    []string
		wantErr string
	}{
		{name: "two batches: the second's Icon\\n, deleted, is confirmed, and the first's key is counted once",
			keys: both, wantErr: "1 object(s) failed to delete: "},
		{name: "a third batch failed outright: its key, never deleted, isn't confirmed",
			keys: append(append([]string{}, both...), never), wantErr: "delete batch 2000-2001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &deleteEndpoint{
				answer: func(sent []string) string {
					if sent[0] != icon {
						return rawDeleted(sent)
					}
					return "<Error><Key>" + icon + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>" +
						rawDeleted(sent[1:])
				},
				statusOf: func(sent []string) int {
					if sent[0] == never {
						return http.StatusInternalServerError
					}
					return http.StatusOK
				},
			}
			n, confirmed, err := deleteS3ObjectsConfirmed(context.Background(), d.client(t), "b", tc.keys)
			require.ErrorContains(t, err, tc.wantErr)
			want := append(append([]string{}, b1[1:]...), b2...)
			assert.Equal(t, want, confirmed, "the keys the answers confirm deleted, in order")
			assert.Equal(t, len(want), n)
			assert.Equal(t, []string{icon}, d.heads, "the key the misread refusal was of is HEADed, and still stored")
		})
	}
}

// TestDeleteS3ObjectsConfirmed_ARefusalOfAKeyGoneIsNoFailure pins the #2035
// review round 3's Low 2. A refusal XML misread, "Icon\n" for "Icon\r", is
// no key sent; when the HEAD of the key sent finds it gone, every key sent
// is deleted, but the refusal left in failed failed the delete, of "0
// object(s)". A delete fails only when a key sent isn't deleted.
func TestDeleteS3ObjectsConfirmed_ARefusalOfAKeyGoneIsNoFailure(t *testing.T) {
	icon := "p/uploads/u/files/Icon\r"
	d := &deleteEndpoint{answer: func(sent []string) string {
		return "<Error><Key>" + icon + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>" +
			rawDeleted(sent[1:])
	}, gone: map[string]bool{icon: true}}
	keys := []string{icon, "p/uploads/u/files/a"}
	n, confirmed, err := deleteS3ObjectsConfirmed(context.Background(), d.client(t), "b", keys)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, keys, confirmed)
	assert.Equal(t, []string{icon}, d.heads)
}

// TestUnconfirmedCount: each key sent that failed holds an error of is
// counted once, and an error of a key not sent, as XML misread one, isn't
// counted (#2035 review round 2, L2).
func TestUnconfirmedCount(t *testing.T) {
	keyErr := func(k string) types.Error { return types.Error{Key: aws.String(k)} }
	for _, tc := range []struct {
		name            string
		keys, confirmed []string
		failed          []types.Error
		want            int
	}{
		{name: "none", keys: []string{"a"}, confirmed: []string{"a"}, want: 0},
		{name: "one error a key", keys: []string{"a", "b", "c"}, confirmed: []string{"b"}, failed: []types.Error{keyErr("a"), keyErr("c")}, want: 2},
		{name: "two errors of one key", keys: []string{"a", "b"}, confirmed: []string{"b"}, failed: []types.Error{keyErr("a"), keyErr("a")}, want: 1},
		{name: "a refusal of a key XML misread", keys: []string{"Icon\r"}, failed: []types.Error{keyErr("Icon\r"), keyErr("Icon\n")}, want: 1},
		// #2035 review round 3.
		{name: "a refusal XML misread names a key confirmed in another batch", keys: []string{"Icon\r", "Icon\n"},
			confirmed: []string{"Icon\n"}, failed: []types.Error{keyErr("Icon\r"), keyErr("Icon\n")}, want: 1},
		{name: "a refusal XML misread, of a key gone", keys: []string{"Icon\r"}, confirmed: []string{"Icon\r"},
			failed: []types.Error{keyErr("Icon\n")}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, manifest.UnconfirmedCount(tc.keys, tc.confirmed, tc.failed))
		})
	}
}
