//go:build integration

package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chunkedPad is what each file of the chunked corpus is padded to: above the
// 5 MB average at which an upload stores its files in tar.zst chunks.
const chunkedPad = 6 << 20

// TestReleaseBinaryRoundTrip runs the binary under test through `upload`,
// `verify` and `restore --all` and checks that every file comes back
// byte-identical, at the path it had under the upload root, none missing or
// extra. It does so for both ways an upload stores files: one object a file
// (direct) and tar.zst chunks. In the Release workflow the binary is the
// draft's own, so this is the check that what the release ships round-trips on
// real S3 (#3119).
func TestReleaseBinaryRoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		pad    int
		direct bool
	}{
		{"direct", 0, true},
		{"chunked", chunkedPad, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			roundTrip(t, tc.name, tc.pad, tc.direct)
		})
	}
}

// uploadResult is the part of `upload --json`'s object this test reads.
type uploadResult struct {
	UploadID string `json:"upload_id"`
	Files    int    `json:"files"`
	Bytes    int64  `json:"bytes"`
	Direct   bool   `json:"direct"`
}

func roundTrip(t *testing.T, mode string, pad int, direct bool) {
	src := t.TempDir()
	want, total := plantCorpus(t, src, pad)

	prefix := fmt.Sprintf("artifact-roundtrip-%s-%d", mode, time.Now().UnixNano())
	dest := "s3://" + bucket + "/" + prefix
	t.Cleanup(func() { deletePrefix(t, prefix) })

	stdout := cargoship(t, "upload", src, dest, "--json", "--quiet", "--region", region)
	var res uploadResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &res), "upload --json's stdout: %s", stdout)
	require.NotEmpty(t, res.UploadID, "upload --json named no upload: %s", stdout)
	require.Equal(t, len(want), res.Files, "upload stored %d files of the %d planted", res.Files, len(want))
	require.Equal(t, total, res.Bytes, "upload stored %d bytes of the %d planted", res.Bytes, total)
	require.Equal(t, direct, res.Direct, "the %s corpus must be stored %s", mode, mode)

	uploadURL := dest + "/uploads/" + res.UploadID
	cargoship(t, "verify", uploadURL, "--region", region)

	restoreDir := filepath.Join(t.TempDir(), "restored")
	cargoship(t, "restore", uploadURL, restoreDir, "--all", "--region", region)

	got := hashTree(t, restoreDir)
	for _, p := range sortedKeys(want) {
		sum, ok := got[p]
		switch {
		case !ok:
			assert.Failf(t, "missing after round-trip", "%s was not restored", p)
		case sum != want[p]:
			assert.Failf(t, "ARTIFACT BYTE MISMATCH", "%s: restored SHA-256 %s, uploaded %s", p, sum, want[p])
		}
	}
	for _, p := range sortedKeys(got) {
		if _, ok := want[p]; !ok {
			assert.Failf(t, "extra file after round-trip", "%s was restored but never uploaded", p)
		}
	}
	t.Logf("VERIFICATION_ARTIFACT source=%s sha256=%s mode=%s files=%d bytes=%d",
		binSource, binSHA256, mode, len(want), total)
}

// cargoship runs the binary under test with args and returns its stdout. It
// fails the test, with both streams, when the binary exits non-zero.
func cargoship(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- the binary under test
	cmd.Env = os.Environ()
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("cargoship %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// plantCorpus writes a hostile corpus under dir: an empty file, compressible
// and incompressible content, deep nesting, unicode, spaces and dotfiles in
// names, and three files of one size that share a basename at different
// depths, so a restore that flattens or swaps them fails. Each file but the
// empty one is padded with random bytes to pad. It returns each file's SHA-256
// by its slash path under dir, and the total size.
func plantCorpus(t *testing.T, dir string, pad int) (map[string]string, int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(0x3119)) // #nosec G404 -- test data, not a secret
	random := func(n int) []byte {
		b := make([]byte, n)
		_, _ = rng.Read(b)
		return b
	}
	padded := func(b []byte) []byte {
		if len(b) >= pad {
			return b
		}
		return append(b, random(pad-len(b))...)
	}
	files := map[string][]byte{
		"empty.txt":                         {},
		"compressible.txt":                  padded(bytes.Repeat([]byte("cargoship round-trip\n"), 4096)),
		"incompressible.bin":                padded(random(256 << 10)),
		"deep/a/b/c/d/e/leaf.txt":           padded([]byte("leaf\n")),
		"unicode/naïve café ☕.txt":          padded([]byte("unicode\n")),
		"spaces in name/file with spaces.d": padded([]byte("spaces\n")),
		".hidden/.dotfile":                  padded([]byte("dot\n")),
	}
	for _, p := range []string{"data.csv", "x/data.csv", "x/y/data.csv"} {
		files[p] = padded(random(4096))
	}

	want := make(map[string]string, len(files))
	var total int64
	for p, b := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, b, 0o644))
		sum, err := fileSHA256(full)
		require.NoError(t, err)
		want[p] = sum
		total += int64(len(b))
	}
	return want, total
}

// hashTree returns the SHA-256 of each regular file under dir, by its slash
// path under dir.
func hashTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		sum, err := fileSHA256(p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = sum
		return nil
	})
	require.NoError(t, err, "walk the restored tree")
	return got
}

// deletePrefix removes every object and multipart upload under prefix, so a
// real test bucket keeps nothing of the run.
func deletePrefix(t *testing.T, prefix string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		t.Errorf("clean up %s: load the AWS config: %v", prefix, err)
		return
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })
	p := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Errorf("clean up %s: list: %v", prefix, err)
			return
		}
		if len(page.Contents) == 0 {
			continue
		}
		ids := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, o := range page.Contents {
			ids = append(ids, types.ObjectIdentifier{Key: o.Key})
		}
		out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)},
		})
		if err != nil {
			t.Errorf("clean up %s: delete: %v", prefix, err)
			return
		}
		for _, e := range out.Errors {
			t.Errorf("clean up %s: delete %s: %s", prefix, aws.ToString(e.Key), aws.ToString(e.Message))
		}
	}
	mpus, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
	if err != nil {
		t.Errorf("clean up %s: list multipart uploads: %v", prefix, err)
		return
	}
	for _, u := range mpus.Uploads {
		if _, err := client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId,
		}); err != nil {
			t.Errorf("clean up %s: abort the multipart upload of %s: %v", prefix, aws.ToString(u.Key), err)
		}
	}
}

// sortedKeys returns m's keys in order, so failures read the same each run.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
