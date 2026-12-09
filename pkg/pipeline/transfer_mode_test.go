package pipeline

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestApplyUploadSettings_TransferMode: a resume keeps the recorded transfer
// mode whatever the workload would choose (#1282), and a state saved before the
// mode was recorded chooses as before.
func TestApplyUploadSettings_TransferMode(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		files, bytes   int64
		wantDirectMode bool
	}{
		{"chunked stays chunked on a tiny tree", resume.TransferModeChunked, 3, 3 << 10, false},
		{"direct stays direct on a tree automatic mode would pack", resume.TransferModeDirect, 5000, 50 << 30, true},
		{"no recorded mode: automatic, tiny tree", "", 3, 3 << 10, true},
		{"no recorded mode: automatic, many files", "", 5000, 50 << 30, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b"}
			ApplyUploadSettings(&cfg, &resume.UploadSettings{TransferMode: tc.mode}, io.Discard)
			p, err := NewPipeline(&cfg)
			require.NoError(t, err)
			defer p.cancel()
			assert.Equal(t, tc.wantDirectMode, p.shouldUseDirectUpload(tc.files, tc.bytes))
		})
	}
}

// TestRecordTransferMode: the mode lands in the local state's settings. A
// state with none, saved before #1011, records none (#1722,
// TestRecordTransferMode_LeavesAnOldStatesSettingsUnrecorded).
func TestRecordTransferMode(t *testing.T) {
	for _, direct := range []bool{true, false} {
		p := &Pipeline{uploadState: &resume.UploadState{Settings: &resume.UploadSettings{}}}
		p.recordTransferMode(direct)
		want := resume.TransferModeChunked
		if direct {
			want = resume.TransferModeDirect
		}
		assert.Equal(t, want, p.uploadState.(*resume.UploadState).Settings.TransferMode)
	}
	(&Pipeline{}).recordTransferMode(true) // no state: no-op
}

// fakeLister answers ListObjectsV2 with keys, or err, and records the prefix
// asked for.
type fakeLister struct {
	keys   []string
	err    error
	prefix string
	calls  int
}

func (f *fakeLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.calls++
	f.prefix = aws.ToString(in.Prefix)
	if f.err != nil {
		return nil, f.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.keys {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

// TestKeepListedTransferMode: with no recorded mode and nothing stored
// recorded, a resume keeps the mode of the objects listed under the upload
// (#1359), and anything short of one clear answer changes nothing.
func TestKeepListedTransferMode(t *testing.T) {
	const base = "pfx/uploads/u/"
	for _, tc := range []struct {
		name       string
		keys       []string
		err        error
		kept       string // a mode KeepTransferMode already applied
		encrypt    bool
		wantDirect bool
		wantChunks bool // RequireChunkedUpload applied
		wantCalls  int
	}{
		{"a direct object", []string{base + "files/a.txt", base + "manifest.partial.json.gz"}, nil, "", false, true, false, 1},
		{"a chunk", []string{base + "shard-2/chunk-1.tar.zst"}, nil, "", false, false, true, 1},
		{"only manifests", []string{base + "manifest.partial.json.gz"}, nil, "", false, false, false, 1},
		{"nothing", nil, nil, "", false, false, false, 1},
		{"both", []string{base + "files/a.txt", base + "shard-0/chunk-0.tar"}, nil, "", false, false, false, 1},
		{"a list error", nil, errors.New("AccessDenied"), "", false, false, false, 1},
		{"a mode already kept", []string{base + "files/a.txt"}, nil, resume.TransferModeChunked, false, false, true, 0},
		{"an encrypted manifest", []string{base + "files/a.txt"}, nil, "", true, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{S3Bucket: "b", S3Prefix: "pfx", DirectUploadMaxFiles: 1000, EncryptManifest: tc.encrypt}
			KeepTransferMode(cfg, tc.kept)
			l := &fakeLister{keys: tc.keys, err: tc.err}
			keepListedTransferMode(context.Background(), l, cfg, "u")
			assert.Equal(t, tc.wantCalls, l.calls, "ListObjectsV2 calls")
			if l.calls > 0 {
				assert.Equal(t, base, l.prefix, "it lists the upload's own keys")
			}
			assert.Equal(t, tc.wantDirect, cfg.EnableDirectUpload, "direct mode")
			assert.Equal(t, tc.wantChunks, cfg.DirectUploadMaxFiles < 0, "chunked mode")
		})
	}
}

// TestKeepListedTransferMode_HandedIn pins #1856 review round 1: a mode a
// caller listed and handed in (KeepListedTransferMode) is kept as a listing's
// is, and the pipeline doesn't list the upload again, so the two listings
// can't disagree. A mode already kept, or an encrypted manifest, wins.
func TestKeepListedTransferMode_HandedIn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		kept       string
		encrypt    bool
		wantDirect bool
		wantChunks bool
	}{
		{name: "direct", mode: resume.TransferModeDirect, wantDirect: true},
		{name: "chunked", mode: resume.TransferModeChunked, wantChunks: true},
		{name: "neither or both", mode: ""},
		{name: "a mode already kept", mode: resume.TransferModeDirect, kept: resume.TransferModeChunked, wantChunks: true},
		{name: "an encrypted manifest", mode: resume.TransferModeDirect, encrypt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{S3Bucket: "b", S3Prefix: "pfx", DirectUploadMaxFiles: 1000, EncryptManifest: tc.encrypt,
				Quiet: true}
			KeepTransferMode(cfg, tc.kept)
			KeepListedTransferMode(cfg, "u", tc.mode)
			l := &fakeLister{keys: []string{"pfx/uploads/u/shard-0/chunk-0.tar", "pfx/uploads/u/files/a.txt"}}
			keepListedTransferMode(context.Background(), l, cfg, "u")
			assert.Zero(t, l.calls, "the pipeline doesn't list it again")
			assert.Equal(t, tc.wantDirect, cfg.EnableDirectUpload, "direct mode")
			assert.Equal(t, tc.wantChunks, cfg.DirectUploadMaxFiles < 0, "chunked mode")
		})
	}
}
