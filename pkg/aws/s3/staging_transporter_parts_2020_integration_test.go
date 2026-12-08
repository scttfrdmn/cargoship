//go:build integration

package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// partLog2020 records the parts a client uploads: the bytes of each, as the
// slice its body reads, so they can be looked at again once the upload has
// ended.
type partLog2020 struct {
	mu    sync.Mutex
	parts [][]byte
}

// sizes is the size of each part, in order.
func (l *partLog2020) sizes() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	sizes := make([]int, len(l.parts))
	for i, p := range l.parts {
		sizes[i] = len(p)
	}
	return sizes
}

// bodies is the slice each part's body read, in order.
func (l *partLog2020) bodies() [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]byte(nil), l.parts...)
}

// partLogging2020 wraps base so each UploadPart's body is recorded. It
// refuses an UploadPart past the max-th, so a loop that uploads a part
// for each short read ends there, not after millions of requests.
func partLogging2020(base *s3.Client, maxParts int) (*s3.Client, *partLog2020) {
	l := &partLog2020{}
	logParts := middleware.InitializeMiddlewareFunc("logParts2020", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if up, ok := in.Parameters.(*s3.UploadPartInput); ok {
			l.mu.Lock()
			if cr, ok := up.Body.(*ChunkReader); ok {
				l.parts = append(l.parts, cr.data)
			}
			n := len(l.parts)
			l.mu.Unlock()
			if n > maxParts {
				return middleware.InitializeOutput{}, middleware.Metadata{},
					fmt.Errorf("cargoship-test 2020: part %d, more than the %d the archive fills", n, maxParts)
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(logParts, middleware.After)
		})
	}), l
}

// finalBytesWithEOF2020 returns its last bytes together with io.EOF, as
// io.Reader allows, instead of on the call after them.
type finalBytesWithEOF2020 struct{ r *bytes.Reader }

func (f *finalBytesWithEOF2020) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == nil && f.r.Len() == 0 {
		err = io.EOF
	}
	return n, err
}

// noProgress2020 is a reader that returns no bytes and no error, for ever.
type noProgress2020 struct{}

func (noProgress2020) Read([]byte) (int, error) { return 0, nil }

// archiveBytes2020 is size bytes, one value through each 16 KiB and another
// in the next, so a part out of place or missing changes the object's hash.
// The staging content analysis tries every pattern length at every offset of
// a 16 KiB window, so noise takes it minutes a part, -race or not; a window
// of one value it reads at once.
func archiveBytes2020(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(1 + (i>>14)%251)
	}
	return b
}

// stagedUpload2020 uploads data through a StagingTransporter with staging on,
// in parts of partSize, reading it through r. It returns the bucket, the
// parts uploaded, and the upload's error.
func stagedUpload2020(t *testing.T, key string, data []byte, r io.Reader, partSize int64) (*s3.Client, string, *partLog2020, error) {
	t.Helper()
	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2020-" + strings.ToLower(strings.NewReplacer("_", "-", "/", "-").Replace(t.Name()))
	if len(bucket) > 63 {
		bucket = bucket[:63]
	}
	bucket = strings.TrimRight(bucket, "-")
	createSubstrateTestBucket(t, base, bucket)
	maxParts := (len(data) + int(partSize) - 1) / int(partSize)
	client, parts := partLogging2020(base, maxParts)

	ctx := context.Background()
	st, err := NewStagingTransporter(ctx, client, awsconfig.S3Config{
		Bucket:             bucket,
		StorageClass:       awsconfig.StorageClassStandard,
		MultipartChunkSize: partSize,
		Concurrency:        4,
	}, &StagingConfig{EnableStaging: true, StageAheadChunks: 3, MaxStagingMemoryMB: 16}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Stop() })
	_, err = st.UploadWithStaging(ctx, Archive{Key: key, Reader: r, Size: int64(len(data))})
	return base, bucket, parts, err
}

// assertStored2020 checks that the object at bucket/key holds data.
func assertStored2020(t *testing.T, client *s3.Client, bucket, key string, data []byte) {
	t.Helper()
	out, err := client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	got, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	want := sha256.Sum256(data)
	have := sha256.Sum256(got)
	assert.Equal(t, len(data), len(got), "the object holds every byte of the archive")
	assert.Equal(t, hex.EncodeToString(want[:]), hex.EncodeToString(have[:]), "the object's bytes are the archive's")
}

// TestUploadWithStaging_EachPartIsFull pins #2020's read loop. It read each
// part with a single Read, so a reader that returns its last bytes together
// with io.EOF, as io.Reader allows, lost them, and the upload succeeded with
// an object short of the archive. A reader that returns fewer bytes than
// asked, as a pipe or a network body does, gave a part for each read, and S3
// refuses a part under 5 MiB that isn't the last. Each part is now filled,
// and only the last is short.
//
// #2031's review: an archive that ends short fails the upload, and stores
// no object. io.ReadFull, which the first fix filled parts with, passed a
// reader's own io.ErrUnexpectedEOF through as its short fill, so a truncated
// stream, as a cut-off HTTP body, gzip or tar stream ends, uploaded as a
// whole archive: at a part boundary, one part short. A reader that ends
// with io.EOF before the archive's size is short too.
//
// #2031's review, round 3: a reader that stops making progress, returning
// (0, nil) for ever, fails the upload with io.ErrNoProgress, where a fill
// that took no bytes for none would loop for ever. And an archive of an exact
// number of parts ends on a read of (0, io.EOF), which fills nothing: that
// isn't uploaded as an empty last part.
func TestUploadWithStaging_EachPartIsFull(t *testing.T) {
	const partSize = 5 << 20
	data := archiveBytes2020(2*partSize + 3<<20 + 7)
	truncated := func(at int) func([]byte) io.Reader {
		return func(b []byte) io.Reader {
			return io.MultiReader(bytes.NewReader(b[:at]), iotest.ErrReader(io.ErrUnexpectedEOF))
		}
	}
	tests := []struct {
		name    string
		data    []byte // the archive; data when nil
		reader  func([]byte) io.Reader
		parts   []int  // the parts uploaded
		wantErr string // "" when the upload stores the archive
	}{
		{name: "final bytes with EOF", reader: func(b []byte) io.Reader { return &finalBytesWithEOF2020{r: bytes.NewReader(b)} },
			parts: []int{partSize, partSize, 3<<20 + 7}},
		{name: "one byte a read", reader: func(b []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(b)) },
			parts: []int{partSize, partSize, 3<<20 + 7}},
		{name: "an exact number of parts", data: archiveBytes2020(2 * partSize), reader: func(b []byte) io.Reader {
			return bytes.NewReader(b)
		}, parts: []int{partSize, partSize}},
		{name: "unexpected EOF mid-part", reader: truncated(partSize + 1<<20), parts: []int{partSize},
			wantErr: "unexpected EOF"},
		{name: "unexpected EOF at a part boundary", reader: truncated(partSize), parts: []int{partSize},
			wantErr: "unexpected EOF"},
		{name: "EOF before the archive's size", reader: func(b []byte) io.Reader { return bytes.NewReader(b[:partSize+1<<20]) },
			parts:   []int{partSize, 1 << 20},
			wantErr: fmt.Sprintf("read %d bytes of the archive, but its size is %d", partSize+1<<20, len(data))},
		{name: "a reader that stops making progress", reader: func(b []byte) io.Reader {
			return io.MultiReader(bytes.NewReader(b[:partSize+1<<20]), noProgress2020{})
		}, parts: []int{partSize}, wantErr: io.ErrNoProgress.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "archives/" + strings.ReplaceAll(tt.name, " ", "-") + ".tar.zst"
			data := data
			if tt.data != nil {
				data = tt.data
			}
			client, bucket, parts, err := stagedUpload2020(t, key, data, tt.reader(data), partSize)
			sizes := parts.sizes()
			require.NotEmpty(t, sizes)
			for i, n := range sizes[:len(sizes)-1] {
				assert.Equal(t, partSize, n, "part %d of %d is full-size", i+1, len(sizes))
			}
			assert.Equal(t, tt.parts, sizes, "the parts uploaded")
			if tt.wantErr == "" {
				require.NoError(t, err)
				assertStored2020(t, client, bucket, key, data)
				return
			}
			require.Error(t, err, "an archive that ends short fails the upload")
			assert.Contains(t, err.Error(), tt.wantErr)
			_, err = client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			assert.Error(t, err, "no object is stored")
			mpus, err := client.ListMultipartUploads(context.Background(), &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
			require.NoError(t, err)
			assert.Empty(t, mpus.Uploads, "the multipart upload is aborted")
		})
	}
}

// TestUploadWithStaging_AStagedPartKeepsItsBytes pins the buffer the read
// loop reused for every part (#1742's review). A part's staging request reads
// the part's bytes on a staging worker after StageChunks returns: the content
// analysis reads the first 10 MiB, and the worker the rest. The loop read the
// next part into the same buffer meanwhile, so a worker could stage the next
// part's bytes in place of its own, a data race. -race didn't report it on a
// 40 MiB upload in 16 MiB parts, which the worker staged: the goroutines
// synchronize elsewhere between parts, so -race sees the accesses ordered.
// This looks at the bytes instead: the slice each
// part was uploaded from, which its staging request reads too, still holds
// that part once the parts after it have been read. Each part now has a buffer
// of its own.
func TestUploadWithStaging_AStagedPartKeepsItsBytes(t *testing.T) {
	const partSize = 5 << 20
	data := archiveBytes2020(2*partSize + 3<<20 + 7)
	const key = "archives/staged.tar.zst"
	client, bucket, parts, err := stagedUpload2020(t, key, data, bytes.NewReader(data), partSize)
	require.NoError(t, err)
	bodies := parts.bodies()
	require.Len(t, bodies, 3)
	for i, b := range bodies {
		want := data[i*partSize : min((i+1)*partSize, len(data))]
		assert.True(t, bytes.Equal(want, b), "part %d holds its own bytes once the parts after it are read", i+1)
	}
	assertStored2020(t, client, bucket, key, data)
}
