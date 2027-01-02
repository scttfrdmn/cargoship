package manifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// body2646 is how a cutAs2646 answers a GET.
type body2646 struct {
	// getErr fails the GET.
	getErr error
	// corrupt flips a byte of the answer; half serves its first half.
	corrupt, half bool
	// end is what the body ends with, past what it serves: io.EOF when nil.
	end error
	// length is the Content-Length reported: the answer's, what is served's,
	// or none.
	length length2646
}

// length2646 is the Content-Length a cutAs2646 reports.
type length2646 int

const (
	noLength2646     length2646 = iota // none
	answerLength2646                   // the answer's, the whole object or the range asked
	servedLength2646                   // of what it serves: the object stored is that long
	// servedRange2646 reports none, and the range served as the answer's
	// Content-Range: the object stored ends there.
	servedRange2646
)

// cutAs2646 is a ChunkDownloader that cancels the restore's context as it is
// asked for an object, as a signal landing then does, and then answers as
// body says, with the object, or the range of it asked for.
type cutAs2646 struct {
	object []byte
	cancel context.CancelFunc
	body   body2646
}

func (d *cutAs2646) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	d.cancel()
	if d.body.getErr != nil {
		return nil, d.body.getErr
	}
	out := &s3.GetObjectOutput{}
	answer := bytes.Clone(d.object)
	var start int64
	if in.Range != nil {
		var end int64
		if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
			return nil, fmt.Errorf("bad range %q: %w", *in.Range, err)
		}
		answer = answer[start : end+1]
	}
	if d.body.corrupt {
		answer[len(answer)/2] ^= 0xff
	}
	served := answer
	if d.body.half {
		served = answer[:len(answer)/2]
	}
	if in.Range != nil {
		n := len(answer)
		if d.body.length == servedRange2646 {
			n = len(served)
		}
		out.ContentRange = aws.String(fmt.Sprintf("bytes %d-%d/%d", start, start+int64(n)-1, len(d.object)))
	}
	switch d.body.length {
	case answerLength2646:
		out.ContentLength = aws.Int64(int64(len(answer)))
	case servedLength2646:
		out.ContentLength = aws.Int64(int64(len(served)))
	}
	end := d.body.end
	if end == nil {
		end = io.EOF
	}
	out.Body = io.NopCloser(&endsWith2646{r: bytes.NewReader(served), end: end})
	return out, nil
}

// endsWith2646 reads r, then fails with end.
type endsWith2646 struct {
	r   io.Reader
	end error
}

func (e *endsWith2646) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, e.end
	}
	return n, err
}

// read2646 is one shape of a read a restore makes: the manifest, the object
// it reads, the file it restores, and whether it streams the object.
type read2646 struct {
	name     string
	m        *Manifest
	object   []byte
	target   string
	streamed bool
	// kind indexes a row's wants: 0 a chunk whose size the manifest doesn't
	// record, 1 one whose size it does, 2 a direct object, 3 a frame.
	kind int
}

// reads2646 is the reads a restore makes of an S3 object: of a whole chunk,
// buffered or streamed, with its size recorded or not; of a direct object;
// and of a chunk's frame. Each file restored has a checksum.
func reads2646(t *testing.T) []read2646 {
	t.Helper()
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	sum := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2646 a cut read|"), 8<<10)}
	b := framedFile{"b.txt", bytes.Repeat([]byte("cargoship-test 2646 and another|"), 8<<10)}
	chunk := func(recorded bool) (*Manifest, []byte) {
		object := plainTarZst(t, []framedFile{a})
		m := framedManifest(key, []framedFile{a}, nil, nil)
		m.ChecksumAlgorithm, m.Files[0].Checksum = ChecksumAlgorithmSHA256, sum(a.content)
		if recorded {
			m.Chunks[0].Checksum, m.Chunks[0].CompressedSize = sum(object), int64(len(object))
		}
		return m, object
	}
	direct := &Manifest{Version: ManifestVersion, UploadID: "20260909-direct", Bucket: "test-bucket", Region: "us-east-1",
		CompressionType: "none", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Files: []FileEntry{{Path: a.name, Size: int64(len(a.content)), ModTime: time.Now(), Checksum: sum(a.content),
			S3Key: "backups/uploads/20260909-direct/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	framed, frames, offsets := buildStdlibFramedChunk(t, []framedFile{a, b}, 16<<10)
	require.Greater(t, len(frames), 1)
	fm := framedManifest(key, []framedFile{a, b}, frames, offsets)
	fm.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	fm.Files[0].Checksum, fm.Files[1].Checksum = sum(a.content), sum(b.content)

	var reads []read2646
	for _, streamed := range []bool{false, true} {
		suffix := ""
		if streamed {
			suffix = ", streamed"
		}
		m, object := chunk(false)
		reads = append(reads, read2646{"chunk" + suffix, m, object, a.name, streamed, 0})
		m, object = chunk(true)
		reads = append(reads, read2646{"chunk with its size recorded" + suffix, m, object, a.name, streamed, 1})
		reads = append(reads, read2646{"direct object" + suffix, direct, a.content, a.name, streamed, 2})
	}
	return append(reads, read2646{"frame", fm, framed, a.name, false, 3})
}

// TestBatchRestore_TheSignalsFailuresAreReadsCutShort pins the #2646
// review's fifth round. A file's failure counts as the cancellation's
// (RestoreStats.Canceled), so a command exits 130 or 143 for it, only when
// the restore's context was cancelled and the file's S3 read didn't arrive
// in full: its GET was cut, or its body ended at a cut or, cleanly, short
// of the length its answer declared, or of the size the manifest records
// when it declared none. The error a failure ended with decided, so:
//   - a timeout, of the GET or of its body, counted, and exited 130;
//   - a chunk stored truncated whose size the manifest doesn't record, read
//     in full, counted, as tar's truncation is an unexpected EOF;
//   - a direct object whose body ended cleanly short counted as an integrity
//     failure, and exited 1 for a Ctrl-C.
func TestBatchRestore_TheSignalsFailuresAreReadsCutShort(t *testing.T) {
	opErr := func(err error) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: err}
	}
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	// mismatch is the SDK's error as a body's checksum, checked at its end,
	// doesn't match the object's.
	mismatch := errors.New("checksum did not match: algorithm CRC32, expect uS2UBQ==, actual kPQfSA==")
	rows := []struct {
		name string
		body body2646
		// want is whether the file's failure is the cancellation's, read
		// as a chunk whose size the manifest doesn't record, as one whose
		// size it does, as a direct object, and as a frame.
		want [4]int64
	}{
		{"its GET cancelled", body2646{getErr: opErr(fmt.Errorf("canceled, %w", context.Canceled))}, [4]int64{1, 1, 1, 1}},
		{"its GET timed out", body2646{getErr: opErr(fmt.Errorf("operation error: %w", context.DeadlineExceeded))},
			[4]int64{0, 0, 0, 0}},
		{"its GET's connection timed out", body2646{getErr: opErr(&net.OpError{Op: "dial", Net: "tcp",
			Err: os.ErrDeadlineExceeded})}, [4]int64{0, 0, 0, 0}},
		{"its GET refused", body2646{getErr: opErr(&smithy.GenericAPIError{Code: "AccessDenied",
			Message: "cargoship-test 2646"})}, [4]int64{0, 0, 0, 0}},
		{"its body cancelled", body2646{half: true, end: context.Canceled, length: answerLength2646}, [4]int64{1, 1, 1, 1}},
		{"its connection reset", body2646{half: true, end: reset, length: answerLength2646}, [4]int64{1, 1, 1, 1}},
		{"its body timed out", body2646{half: true, end: timeout, length: answerLength2646}, [4]int64{0, 0, 0, 0}},
		{"its body ended short of its length", body2646{half: true, length: answerLength2646}, [4]int64{1, 1, 1, 1}},
		// With no length declared, the size the manifest records is the
		// one: a chunk's, when it records it, or a direct object's file's;
		// a frame's is the range its answer says it holds.
		{"its body ended short, with no length", body2646{half: true}, [4]int64{0, 1, 1, 1}},
		// The SDK checks a body's checksum as it ends, so a body with no
		// length declared, cut cleanly, ends with its check failing.
		{"its body ended short, with no length, its checksum check failing", body2646{half: true, end: mismatch},
			[4]int64{0, 1, 1, 1}},
		{"the object stored short, read in full", body2646{half: true, length: servedLength2646}, [4]int64{0, 0, 0, 0}},
		// A frame's answer says the range it holds, so a frame whose
		// object is stored short is told from one cut.
		{"the object stored short, read in full, with no length", body2646{half: true, length: servedRange2646},
			[4]int64{0, 1, 1, 0}},
		{"the object stored corrupt, read in full", body2646{corrupt: true, length: answerLength2646}, [4]int64{0, 0, 0, 0}},
		{"the object stored corrupt, read in full, its checksum check failing", body2646{corrupt: true, end: mismatch,
			length: answerLength2646}, [4]int64{0, 0, 0, 0}},
	}
	for _, rd := range reads2646(t) {
		for _, row := range rows {
			t.Run(rd.name+"/"+row.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(restoreCtx(t))
				defer cancel()
				se := NewSelectiveExtractor(rd.m, &cutAs2646{object: rd.object, cancel: cancel, body: row.body}, 0)
				if rd.streamed {
					se.bufferCap = 1
				}
				stats, err := se.BatchRestore(ctx, []string{rd.target}, t.TempDir())
				require.NoError(t, err)
				require.Equal(t, int64(1), stats.Failed, "the file fails: %v", stats.Errors)
				want := row.want[rd.kind]
				assert.Equal(t, want, stats.Canceled, "is the cancellation's (1) or its own (0): %v", stats.Errors)
			})
		}
	}
}

// TestS3Body_SaysHowItEnded pins the body a restore reads each S3 object
// through (s3Body, the #2646 review's fifth round): it arrived in full when
// it ended at io.EOF after exactly the length declared, or any length when
// none is known, and was cut when it ended at a cut, or, cleanly, short of
// the length declared. A timeout is neither. The sixth round: a cut fails
// the read, and every one after it, with a cutReadError, which the
// readers on the way pass up to the failure it causes.
func TestS3Body_SaysHowItEnded(t *testing.T) {
	object := []byte("cargoship-test 2646: an object of a known length")
	mismatch := errors.New("checksum did not match: algorithm CRC32, expect uS2UBQ==, actual kPQfSA==")
	tests := []struct {
		name          string
		served        []byte
		end           error
		declared      int64
		complete, cut bool
	}{
		{"in full", object, io.EOF, int64(len(object)), true, false},
		{"short of its length", object[:10], io.EOF, int64(len(object)), false, true},
		{"cancelled", object[:10], context.Canceled, int64(len(object)), false, true},
		{"reset", object[:10], &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)},
			int64(len(object)), false, true},
		{"its transport's unexpected EOF", object[:10], io.ErrUnexpectedEOF, int64(len(object)), false, true},
		{"closed under it", object[:10], errors.New("http2: response body closed"), int64(len(object)), false, true},
		{"timed out", object[:10], &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, int64(len(object)),
			false, false},
		{"a deadline", object[:10], fmt.Errorf("read: %w", context.DeadlineExceeded), int64(len(object)), false, false},
		{"of unknown length", object[:10], io.EOF, -1, true, false},
		{"its checksum check failing, short", object[:10], mismatch, int64(len(object)), false, true},
		{"its checksum check failing, in full", object, mismatch, int64(len(object)), false, false},
		{"its checksum check failing, of unknown length", object[:10], mismatch, -1, false, false},
		{"another error", object[:10], errors.New("cargoship-test 2646: something else"), int64(len(object)), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newS3Body(&endsWith2646{r: bytes.NewReader(tt.served), end: tt.end}, tt.declared, nil)
			got, err := io.ReadAll(b)
			assert.Equal(t, tt.served, got)
			var cut *cutReadError
			switch {
			case tt.cut:
				require.ErrorAs(t, err, &cut, "a cut fails the read with a cutReadError")
				if tt.end == io.EOF {
					assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "a clean end short of the length is an unexpected EOF")
				} else {
					assert.ErrorIs(t, err, tt.end, "the cut's error is in it")
				}
				n, again := b.Read(make([]byte, 1))
				assert.Zero(t, n)
				assert.Same(t, cut, again, "and every read after it")
			case tt.end == io.EOF:
				assert.NoError(t, err)
			default:
				assert.ErrorIs(t, err, tt.end, "the error passes through as it is")
				assert.False(t, errors.As(err, &cut), "and isn't a cut")
			}
			assert.Equal(t, tt.complete, b.complete, "arrived in full")
			assert.Equal(t, tt.cut, b.cut(), "was cut")
		})
	}
	assert.False(t, (*s3Body)(nil).cut(), "a cached object's read isn't")
}

// TestCutShaped pins the classifier of the error a GET or its body's read
// fails with (the #2646 review's fifth round): what cutting the request
// gives, and not a timeout, a failure to connect or an S3 error. The seventh
// round: a reset is matched by its errno, ECONNRESET, or WSAECONNRESET on
// Windows, which Unix's words, "connection reset by peer", missed there.
func TestCutShaped(t *testing.T) {
	opErr := func(err error) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: err}
	}
	wsaReset, onWindows := wsaReset2646()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"the cancellation", opErr(fmt.Errorf("canceled, %w", context.Canceled)), true},
		{"a dial the cancellation stopped", &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}, true},
		{"an unexpected EOF", io.ErrUnexpectedEOF, true},
		{"a body short of its recorded size", shortBody("chunk-0", 1, 2), true},
		{"a closed connection", fmt.Errorf("read: %w", net.ErrClosed), true},
		{"a closed connection, said", fmt.Errorf("read: %v", net.ErrClosed), true},
		{"a reset", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{"a reset on Windows", &net.OpError{Op: "wsarecv", Net: "tcp", Err: os.NewSyscallError("wsarecv", wsaReset)},
			onWindows},
		{"a reset on Windows, from S3's read", opErr(fmt.Errorf("read body: %w", &net.OpError{Op: "wsarecv", Net: "tcp",
			Err: os.NewSyscallError("wsarecv", wsaReset)})), onWindows},
		{"an HTTP/2 body closed", errors.New("http2: response body closed"), true},
		{"nothing", nil, false},
		{"a deadline", opErr(fmt.Errorf("operation error: %w", context.DeadlineExceeded)), false},
		{"a timeout", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, false},
		{"a timeout beside the cancellation", errors.Join(context.DeadlineExceeded, context.Canceled), false},
		{"a dial refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			false},
		{"a dial reset", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, false},
		{"a TLS record", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, false},
		{"a TLS alert", tls.AlertError(40), false},
		{"an unknown authority", x509.UnknownAuthorityError{}, false},
		{"an S3 AccessDenied", opErr(&smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 2646"}), false},
		{"an S3 AccessDenied beside the cancellation", errors.Join(opErr(&smithy.GenericAPIError{Code: "AccessDenied"}),
			context.Canceled), false},
		{"anything else", errors.New("cargoship-test 2646: something else"), false},
		// A reset has an errno to match, so its words alone aren't one.
		{"a reset, said", errors.New("read tcp 127.0.0.1:1->127.0.0.1:2: read: connection reset by peer"), false},
		{"a reset on Windows, said", errors.New("read tcp 127.0.0.1:1->127.0.0.1:2: wsarecv: An existing connection was " +
			"forcibly closed by the remote host."), false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, cutShaped(tt.err), tt.name)
	}
}

// readsOn2646 is a ChunkDownloader that answers a GET with object, with no
// length, as a chunked answer is, whose end hasn't come as the reader asks
// past the object: the read is held until the restore's context is done,
// and fails with its error, as a signal cuts it. reading is closed as the
// read past the object starts.
type readsOn2646 struct {
	object  []byte
	reading chan struct{}
	once    sync.Once
}

func (d *readsOn2646) GetObject(ctx context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(&heldEnd2646{ctx: ctx, r: bytes.NewReader(d.object), d: d})}, nil
}

// heldEnd2646 is a readsOn2646's body.
type heldEnd2646 struct {
	ctx context.Context
	r   *bytes.Reader
	d   *readsOn2646
}

func (h *heldEnd2646) Read(p []byte) (int, error) {
	if n, err := h.r.Read(p); n > 0 || err != io.EOF {
		return n, err
	}
	h.d.once.Do(func() { close(h.d.reading) })
	<-h.ctx.Done()
	return 0, h.ctx.Err()
}

// TestBatchRestore_AFailureBeforeACutIsItsOwn pins the #2646 review's sixth
// round, item 2. A chunk's zstd decoder reads the chunk ahead of the
// extraction, and goes on reading until it is stopped, after a member has
// failed; a signal landing then cut that read, and the restore, judging by
// whether the body was cut once the extraction had returned, counted the
// member's checksum failure as the cancellation's: the command exited 130,
// to be run again, for a file the stored data fails. A failure is the
// cancellation's only when the cut reached it: here the member's bytes
// arrived, and fail its checksum, before the signal.
func TestBatchRestore_AFailureBeforeACutIsItsOwn(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"a.txt", []byte("cargoship-test 2646: a member that fails its checksum")}
	m := framedManifest(key, []framedFile{a}, nil, nil)
	other := sha256.Sum256([]byte("cargoship-test 2646: other bytes"))
	m.ChecksumAlgorithm, m.Files[0].Checksum = ChecksumAlgorithmSHA256, hex.EncodeToString(other[:])
	d := &readsOn2646{object: plainTarZst(t, []framedFile{a}), reading: make(chan struct{})}

	ctx, cancel := context.WithCancel(restoreCtx(t))
	defer cancel()
	se := NewSelectiveExtractor(m, d, 0)
	se.bufferCap = 1 // streamed, so the decoder reads the body as the member is extracted
	se.failing = func() {
		select {
		case <-d.reading: // the decoder reads ahead, past the chunk's end
		case <-time.After(2 * time.Second): // one that doesn't, on a single CPU
		}
		cancel() // the signal, after the failure
	}
	stats, err := se.BatchRestore(ctx, []string{a.name}, t.TempDir())
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Failed, "the file fails: %v", stats.Errors)
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], "checksum mismatch")
	assert.Equal(t, int64(0), stats.Canceled, "the failure is the file's own, so the command exits 1: %v", stats.Errors)
}
