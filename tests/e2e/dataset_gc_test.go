//go:build e2e

// End-to-end regressions for dataset garbage collection (`dataset prune` and
// `delete`), driven through the real binary against the in-process emulator.
package e2e

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// gcSync runs `cargoship sync src dest` and returns the new upload's ID.
func gcSync(t *testing.T, src, dest string) string {
	t.Helper()
	out := runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the sync output:\n%s", out)
	}
	return m[1]
}

// gcMoveObject moves one object within bucket.
func gcMoveObject(t *testing.T, bucket, from, to string) {
	t.Helper()
	ctx := context.Background()
	client := fixtureS3Client()
	if _, err := client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(bucket),
		CopySource: aws.String(bucket + "/" + from), Key: aws.String(to)}); err != nil {
		t.Fatalf("copy %s to %s: %v", from, to, err)
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)}); err != nil {
		t.Fatalf("delete %s: %v", from, err)
	}
}

// gcRestoreAll restores a whole upload or dataset version (restore args after
// the destination) and checks every file in want, by base name.
func gcRestoreAll(t *testing.T, want map[string]string, args ...string) {
	t.Helper()
	dir := t.TempDir()
	full := append([]string{"restore", args[0], dir}, args[1:]...)
	full = append(full, "--all", "--region", "us-east-1")
	if out, err := runCargoshipAllowErr(t, full...); err != nil {
		t.Fatalf("cargoship %v failed: %v\n%s", full, err, out)
	}
	for name, content := range want {
		path := findFileByBaseOrEmpty(dir, name)
		if path == "" {
			t.Errorf("restore %v is missing %s", args, name)
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != content {
			t.Errorf("restore %v: %s = %q, want %q", args, name, got, content)
		}
	}
}

// TestPrune_ForkedDatasetKeepsEveryKeptVersionRestorable is the #1019
// regression. v1←v2←v3, then v4a←v3 and v4b←v3 (two writers syncing from the
// same parent). keep-last 2 keeps both v4s; only the older was compacted, so the
// HEAD (v4b) still chained through the deleted v3 and could not be restored.
func TestPrune_ForkedDatasetKeepsEveryKeptVersionRestorable(t *testing.T) {
	const bucket = "prune-forked-dataset"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	dest := "s3://" + bucket + "/ds"
	files := map[string]string{
		"base.txt":  "cargoship-fork-base\n",
		"two.txt":   "cargoship-fork-two-v2\n",
		"three.txt": "cargoship-fork-three-v3\n",
	}
	writeFile(t, filepath.Join(src, "base.txt"), files["base.txt"])
	v1 := gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "two.txt"), files["two.txt"])
	gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "three.txt"), files["three.txt"])
	gcSync(t, src, dest)

	const fourA, fourB = "cargoship-fork-four-a\n", "cargoship-fork-four-b-longer\n"
	writeFile(t, filepath.Join(src, "four-a.txt"), fourA)
	v4a := gcSync(t, src, dest)

	// The second writer never sees v4a: hide its manifest while it syncs.
	v4aManifest := "ds/uploads/" + v4a + "/manifest.json.gz"
	gcMoveObject(t, bucket, v4aManifest, "hidden/"+v4a+".json.gz")
	if err := os.Remove(filepath.Join(src, "four-a.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "four-b.txt"), fourB)
	v4b := gcSync(t, src, dest)
	gcMoveObject(t, bucket, "hidden/"+v4a+".json.gz", v4aManifest)

	headFiles := map[string]string{"four-b.txt": fourB}
	forkFiles := map[string]string{"four-a.txt": fourA}
	for k, v := range files {
		headFiles[k], forkFiles[k] = v, v
	}
	gcRestoreAll(t, headFiles, dest, "--dataset-id", v1) // the fixture is sound

	runCargoship(t, "dataset", "prune", dest, "--dataset-id", v1, "--keep-last", "2", "--force", "--region", "us-east-1")

	gcRestoreAll(t, headFiles, dest, "--dataset-id", v1)
	gcRestoreAll(t, headFiles, dest+"/uploads/"+v4b)
	gcRestoreAll(t, forkFiles, dest+"/uploads/"+v4a)
}

// gcRun runs cargoship with stdin as its standard input and returns the
// combined output and the exit error (nil on success).
func gcRun(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, args...)
	cmd.Env = os.Environ()
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// promptWatcher collects a command's output and closes seen once it contains
// prompt.
type promptWatcher struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	prompt string
	seen   chan struct{}
	once   sync.Once
}

func (w *promptWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.prompt) {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

func (w *promptWatcher) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// gcRunAtPrompt starts cargoship, waits for prompt in its output, runs during
// (what lands while the operator reads the prompt), then answers. It returns
// the combined output and the exit error.
func gcRunAtPrompt(t *testing.T, prompt, answer string, during func(), args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cargoshipBin, args...)
	cmd.Env = os.Environ()
	w := &promptWatcher{prompt: prompt, seen: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = w, w
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-w.seen:
	case err := <-exited:
		t.Fatalf("cargoship %v exited (%v) before prompting %q:\n%s", args, err, prompt, w.String())
	case <-ctx.Done():
		t.Fatalf("no %q prompt from cargoship %v:\n%s", prompt, args, w.String())
	}
	during()
	if _, err := io.WriteString(stdin, answer+"\n"); err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	err = <-exited
	return w.String(), err
}

// gcThreeVersions syncs v1 {base.txt, a.txt}, v2 (a.txt modified) and v3
// (c.txt added) to bucket/ds and returns the source, the destination URL, the
// three upload IDs and the HEAD's files.
func gcThreeVersions(t *testing.T, bucket string) (src, dest string, ids [3]string, head map[string]string) {
	t.Helper()
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src = t.TempDir()
	dest = "s3://" + bucket + "/ds"
	head = map[string]string{
		"base.txt": "cargoship-gc-base-unchanged\n",
		"a.txt":    "cargoship-gc-a-version-two\n",
		"c.txt":    "cargoship-gc-c-v3\n",
	}
	writeFile(t, filepath.Join(src, "base.txt"), head["base.txt"])
	writeFile(t, filepath.Join(src, "a.txt"), "cargoship-gc-a-v1\n")
	ids[0] = gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "a.txt"), head["a.txt"])
	ids[1] = gcSync(t, src, dest)
	writeFile(t, filepath.Join(src, "c.txt"), head["c.txt"])
	ids[2] = gcSync(t, src, dest)
	return src, dest, ids, head
}

// gcManifest reads upload id's manifest from bucket/prefix.
func gcManifest(t *testing.T, bucket, prefix, id string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), fixtureS3Client(), bucket, prefix, id)
	if err != nil {
		t.Fatalf("read manifest %s: %v", id, err)
	}
	return m
}

// gcObjectsOf returns the keys under bucket/prefix/uploads/id/.
func gcObjectsOf(t *testing.T, bucket, prefix, id string) []string {
	t.Helper()
	out, err := fixtureS3Client().ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/uploads/" + id + "/")})
	if err != nil {
		t.Fatalf("list %s: %v", id, err)
	}
	var keys []string
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

// TestDelete_RefusesAnUploadACompactedVersionReads is the #1022 delete half. A
// compacted v2 has no parent but names v1's base.txt by key, so the
// PreviousManifestID chain guard saw no dependent and `delete v1` removed an
// object the HEAD reads.
func TestDelete_RefusesAnUploadACompactedVersionReads(t *testing.T) {
	const bucket = "delete-compacted-reference"
	_, dest, ids, head := gcThreeVersions(t, bucket)

	// Compact v2 the way prune does: its merged chain, self-contained.
	ctx := context.Background()
	fetch := func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, fixtureS3Client(), bucket, "ds", id)
	}
	chain, err := manifest.ResolveChain(ctx, gcManifest(t, bucket, "ds", ids[1]), fetch)
	if err != nil {
		t.Fatalf("resolve v2's chain: %v", err)
	}
	merged := manifest.MergeChain(chain)
	merged.PreviousManifestID, merged.SyncType = "", manifest.SyncTypeFull
	if err := merged.UploadToS3(ctx, fixtureS3Client(), true); err != nil {
		t.Fatalf("write compacted v2: %v", err)
	}
	before := gcObjectsOf(t, bucket, "ds", ids[0])

	out, err := gcRun(t, "yes\n", "delete", "--bucket", bucket, "--prefix", "ds", "--upload-id", ids[0], "--region", "us-east-1")
	if err == nil {
		t.Errorf("delete of v1 succeeded although the compacted v2 reads its objects:\n%s", out)
	}
	if !strings.Contains(out, ids[1]) {
		t.Errorf("the refusal does not name the referencing upload %s:\n%s", ids[1], out)
	}
	if after := gcObjectsOf(t, bucket, "ds", ids[0]); len(after) != len(before) {
		t.Errorf("v1's objects: %d before, %d after a refused delete", len(before), len(after))
	}
	gcRestoreAll(t, head, dest, "--dataset-id", ids[0])
}

// TestPrune_ChecksForANewVersionBeforeCompacting is the #1022 prune half: a
// sync that lands while prune waits at its prompt must stop prune before it
// rewrites anything. It used to compact v2 first, then abort, leaving a
// compacted manifest the delete guard could not see.
func TestPrune_ChecksForANewVersionBeforeCompacting(t *testing.T) {
	const bucket = "prune-recheck-before-compact"
	src, dest, ids, _ := gcThreeVersions(t, bucket)

	out, err := gcRunAtPrompt(t, "Type 'yes' to confirm", "yes", func() {
		writeFile(t, filepath.Join(src, "d.txt"), "cargoship-gc-d-lands-during-the-prompt\n")
		gcSync(t, src, dest)
	}, "dataset", "prune", dest, "--dataset-id", ids[0], "--keep-last", "2", "--region", "us-east-1")
	if err == nil || !strings.Contains(out, "new version appeared") {
		t.Fatalf("prune did not abort on the version that landed at its prompt (err %v):\n%s", err, out)
	}
	if got := gcManifest(t, bucket, "ds", ids[1]).PreviousManifestID; got != ids[0] {
		t.Errorf("v2 was rewritten by an aborted prune: its parent is %q, want %q", got, ids[0])
	}
	if objectExistsGC(t, bucket, "ds/uploads/"+ids[1]+"/manifest.json.gz.pre-compact.bak") {
		t.Error("an aborted prune left a .pre-compact.bak: it compacted before checking")
	}
}

// TestPrune_LegacyDatasetCompletes is the #1022 legacy half. A dataset written
// before #521 records no DatasetID; its identity is its root's upload ID. The
// compacted HEAD lost its parent, so it became its own dataset, the
// concurrency check always saw a "new" HEAD, and prune always aborted after
// compacting.
func TestPrune_LegacyDatasetCompletes(t *testing.T) {
	const bucket = "prune-legacy-dataset"
	_, dest, ids, head := gcThreeVersions(t, bucket)
	for _, id := range ids {
		m := gcManifest(t, bucket, "ds", id)
		m.DatasetID, m.VersionOrdinal = "", 0
		if err := m.UploadToS3(context.Background(), fixtureS3Client(), true); err != nil {
			t.Fatalf("rewrite %s as legacy: %v", id, err)
		}
	}

	runCargoship(t, "dataset", "prune", dest, "--dataset-id", ids[0], "--keep-last", "1", "--force", "--region", "us-east-1")

	if got := gcManifest(t, bucket, "ds", ids[2]).DatasetID; got != ids[0] {
		t.Errorf("the compacted HEAD's dataset is %q, want %q (its chain root)", got, ids[0])
	}
	for _, id := range ids[:2] {
		if objectExistsGC(t, bucket, "ds/uploads/"+id+"/manifest.json.gz") {
			t.Errorf("pruned version %s's manifest survived", id)
		}
	}
	gcRestoreAll(t, head, dest, "--dataset-id", ids[0])
}

// objectExistsGC reports whether key exists in bucket.
func objectExistsGC(t *testing.T, bucket, key string) bool {
	t.Helper()
	_, err := fixtureS3Client().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err == nil
}

// gcKeysUnder lists every key in bucket under prefix.
func gcKeysUnder(t *testing.T, bucket, prefix string) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(fixtureS3Client(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			t.Fatalf("list %s: %v", prefix, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// TestDelete_RelocatedCopyLeavesTheOriginal is the #1023 regression. delete
// resolved a copy's keys against the prefix recorded in its manifest, which is
// the original's: deleting the copy at final/ removed the original's chunk at
// staging/ and orphaned the copy's.
func TestDelete_RelocatedCopyLeavesTheOriginal(t *testing.T) {
	const bucket = "delete-relocated-copy"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	uploadID, _, content := uploadChunkedArchive(t, bucket, "staging")
	original := gcKeysUnder(t, bucket, "staging/")
	copyPrefix(t, bucket, "staging", "final")
	args := []string{"delete", "--bucket", bucket, "--prefix", "final", "--upload-id", uploadID, "--region", "us-east-1"}

	// A copy is refused unless the operator says it is one.
	out, err := gcRun(t, "yes\n", args...)
	if err == nil {
		t.Errorf("delete of a relocated copy went ahead without --allow-relocated:\n%s", out)
	}
	if got := gcKeysUnder(t, bucket, "staging/"); len(got) != len(original) {
		t.Fatalf("deleting the copy at final/ removed the original's objects: %d of %d left under staging/\n%s", len(got), len(original), out)
	}

	out, err = gcRun(t, "yes\n", append(args, "--allow-relocated")...)
	if err != nil {
		t.Fatalf("delete --allow-relocated of the copy failed: %v\n%s", err, out)
	}
	if left := gcKeysUnder(t, bucket, "final/"); len(left) != 0 {
		t.Errorf("the copy's objects survived its delete: %v", left)
	}
	if got := gcKeysUnder(t, bucket, "staging/"); len(got) != len(original) {
		t.Errorf("the original lost objects: %d of %d left", len(got), len(original))
	}
	want := map[string]string{"prefix-a.bin": string(content), "prefix-b.bin": string(content)}
	gcRestoreAll(t, want, "s3://"+bucket+"/staging/uploads/"+uploadID)
}

// TestPrune_RefusesARelocatedDataset is the prune half of #1023: prune's plan
// and compaction resolve keys at the prefix each manifest records, so pruning a
// copy at final/ deleted the original's objects at staging/.
func TestPrune_RefusesARelocatedDataset(t *testing.T) {
	const bucket = "prune-relocated-dataset"
	_, _, ids, _ := gcThreeVersions(t, bucket)
	original := gcKeysUnder(t, bucket, "ds/")
	copyPrefix(t, bucket, "ds", "final")

	out, err := gcRun(t, "", "dataset", "prune", "s3://"+bucket+"/final", "--dataset-id", ids[0], "--keep-last", "1", "--force", "--region", "us-east-1")
	if got := gcKeysUnder(t, bucket, "ds/"); len(got) != len(original) {
		t.Errorf("pruning the copy at final/ removed the original's objects: %d of %d left under ds/\n%s", len(got), len(original), out)
	}
	if err == nil || !strings.Contains(out, "copied or moved") {
		t.Errorf("prune of a relocated dataset was not refused (err %v):\n%s", err, out)
	}
}

// TestDelete_ReChecksDependentsAfterThePrompt is the #1025 regression. The
// dependents guard ran before the confirmation prompt and nothing after it, so
// a sync that chained a new version through the target while the operator read
// the prompt was stranded by the delete.
func TestDelete_ReChecksDependentsAfterThePrompt(t *testing.T) {
	const bucket = "delete-recheck-after-prompt"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	dest := "s3://" + bucket + "/ds"
	want := map[string]string{"base.txt": "cargoship-recheck-base\n", "late.txt": "cargoship-recheck-lands-at-the-prompt\n"}
	writeFile(t, filepath.Join(src, "base.txt"), want["base.txt"])
	v1 := gcSync(t, src, dest)
	before := gcObjectsOf(t, bucket, "ds", v1)

	var v2 string
	out, err := gcRunAtPrompt(t, "Type 'yes' to confirm deletion", "yes", func() {
		writeFile(t, filepath.Join(src, "late.txt"), want["late.txt"])
		v2 = gcSync(t, src, dest)
	}, "delete", "--bucket", bucket, "--prefix", "ds", "--upload-id", v1, "--region", "us-east-1")
	if err == nil {
		t.Errorf("delete went ahead although %s chained through %s during the prompt:\n%s", v2, v1, out)
	}
	if after := gcObjectsOf(t, bucket, "ds", v1); len(after) != len(before) {
		t.Fatalf("v1's objects: %d before, %d after the delete; v2 is stranded\n%s", len(before), len(after), out)
	}
	if !strings.Contains(out, v2) {
		t.Errorf("the refusal does not name the new dependent %s:\n%s", v2, out)
	}
	gcRestoreAll(t, want, dest+"/uploads/"+v2)
}

// TestDelete_YesSkipsOnlyThePrompt is the #1026 regression. --force was
// documented as "skip the confirmation prompt" but also disabled the dependents
// and unreadable-manifest guards, so a script that used it only to skip the
// prompt deleted an upload newer versions chain through. --force is now a
// deprecated alias for --yes, and neither bypasses a guard.
func TestDelete_YesSkipsOnlyThePrompt(t *testing.T) {
	const bucket = "delete-yes-guards"
	_, dest, ids, head := gcThreeVersions(t, bucket)
	args := func(extra ...string) []string {
		return append([]string{"delete", "--bucket", bucket, "--prefix", "ds", "--upload-id", ids[0], "--region", "us-east-1"}, extra...)
	}
	before := gcObjectsOf(t, bucket, "ds", ids[0])

	for _, skip := range []string{"--force", "--yes"} {
		out, err := gcRun(t, "", args(skip)...)
		if err == nil {
			t.Errorf("delete %s of an upload that v2 and v3 chain through went ahead:\n%s", skip, out)
		}
		if after := gcObjectsOf(t, bucket, "ds", ids[0]); len(after) != len(before) {
			t.Fatalf("delete %s removed v1's objects (%d of %d left), stranding v2 and v3:\n%s", skip, len(after), len(before), out)
		}
		if skip == "--force" && !strings.Contains(out, "deprecated") {
			t.Errorf("--force does not say it is deprecated:\n%s", out)
		}
	}
	gcRestoreAll(t, head, dest, "--dataset-id", ids[0])

	// #1891 review round 2: v2 and v3 no longer resolve without v1, so they
	// keep none of its files, and their syncs don't track deletes, so
	// --allow-dependents alone is refused too, and names the files it drops.
	out, err := gcRun(t, "", args("--yes", "--allow-dependents")...)
	if err == nil || !strings.Contains(out, "--allow-dropping-files") {
		t.Errorf("delete --yes --allow-dependents of the only version that holds v1's files wasn't refused (%v):\n%s", err, out)
	}
	if after := gcObjectsOf(t, bucket, "ds", ids[0]); len(after) != len(before) {
		t.Fatalf("the refused delete removed v1's objects (%d of %d left):\n%s", len(after), len(before), out)
	}

	// The explicit overrides still delete.
	if out, err := gcRun(t, "", args("--yes", "--allow-dependents", "--allow-dropping-files")...); err != nil {
		t.Fatalf("delete --yes --allow-dependents --allow-dropping-files failed: %v\n%s", err, out)
	}
	if after := gcObjectsOf(t, bucket, "ds", ids[0]); len(after) != 0 {
		t.Errorf("delete --yes --allow-dependents --allow-dropping-files left v1's objects: %v", after)
	}
}
