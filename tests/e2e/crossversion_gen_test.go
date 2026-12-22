//go:build e2e

// Cross-version fixture generation (#322, #2007).
//
// TestGenerateArchiveFixtures drives ACTUAL RELEASED BINARIES against the
// in-process emulator and captures the S3 object trees they write into
// testdata/archives/. scripts/gen-archive-fixtures.sh downloads the binaries
// and runs it; otherwise it skips.
//
// A released binary is an AWS client this repo no longer controls, so it runs
// only here, and only with the environment isolatedEnv builds from nothing:
// a temporary HOME, USERPROFILE and XDG directories; AWS config and
// credentials files that are empty; dummy emulator credentials and no profile;
// the emulator as its only endpoint; and an HTTP(S) proxy that forwards
// nothing. Every request the binary sends the emulator goes through
// emulatorFront, which logs it, and every request bound anywhere else meets
// proxyTrap, which records it and fails it. A generation run fails on the
// first recorded proxy connection or on a request not signed with the dummy
// key, and -v prints the emulator's log of each command. Before any of that,
// the binary must match the release's published checksums.txt.
package e2e

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// extraFixtureSets lists the sets a release's fixture captures beyond direct
// and chunked. Each shape is captured at the first chosen release that writes
// it and at the newest, so the corpus covers both ends without a set per
// release.
var extraFixtureSets = map[string][]string{
	// Format 2.1, the first with frames: a sync chain of three versions.
	"v0.24.0": {"chain"},
	// The first release that binds an encrypted manifest to its upload (#568).
	// encrypted-direct is an encrypted manifest over direct objects, which no
	// release writes since #1037 (v0.44.0), so only an old binary can make it.
	"v0.30.0": {"encrypted", "encrypted-direct"},
	// Format 2.2 (dataset versions), and the first `dataset prune`, which
	// compacts the oldest version it keeps behind a .pre-compact.bak.
	"v0.31.0": {"chain", "compacted"},
	// The last release that kept the slash after the bucket in s3://b//x
	// (rootedSet, #2132): from v0.44.0 (#1012) a prefix has no surrounding
	// slashes. Its sync kept a trailing slash too (rootedSlashSet, #2545).
	"v0.43.1": {"rooted-direct", "rooted-chunked", "rooted-chain", "rooted-slash-sync"},
	// Direct objects under files/ (#1020), prune's backup and deletes fixed
	// (#906, #1086), and the first chosen release whose balance keeps the
	// chunks its files still name (#903, v0.42.0). Earlier balances fail
	// under a prefix and strand files at a bucket root, so they write no
	// archive to read.
	"v0.44.0": {"compacted", "balanced"},
	// Format 2.3, the newest release. It is also the newest whose direct
	// uploader keyed a file under the prefix as path.Join cleaned it (#2052),
	// and whose prune compacted such a chain (cleanedSet, #2689): the
	// second version, or the head, which merges the two before it.
	"v0.51.1": {"chain", "compacted", "balanced", "encrypted", "cleaned-direct-compacted", "cleaned-direct-compacted-head"},
}

// fixtureSets returns every set captured for version: the two layouts, then
// its extra sets.
func fixtureSets(version string) []string {
	return slices.Concat(layouts, extraFixtureSets[version])
}

// fixturePrefix is the S3 prefix every fixture is written under.
const fixturePrefix = "archives"

// rootedSet reports whether set is written to s3://bucket//archives, a
// rooted set (#2132). A release before v0.44.0 kept the slash after the
// bucket, so it recorded the prefix "/archives" and stored every key of the
// upload under "/archives/uploads/<id>/", its manifest, its chunks and its
// direct files alike. A file path can't begin with that slash, so the set's
// fixture.json records it as KeyPrefix.
func rootedSet(set string) bool {
	return strings.HasPrefix(set, "rooted-")
}

// rootedSlashSet reports whether set is a rooted set written to
// s3://bucket//archives/, with the trailing slash (#2545). A sync before
// v0.44.0 kept that slash too, as upload didn't: it recorded the prefix
// "/archives/" and stored every key of the upload under
// "/archives//uploads/<id>/". A file path can't hold the empty segment, so
// the set's fixture.json records "/archives//" as KeyPrefix.
func rootedSlashSet(set string) bool {
	return strings.HasPrefix(set, "rooted-slash-")
}

// cleanedSet reports whether set is written to s3://bucket/archives//dataset,
// a prefix path.Join cleans (#2689). A release before v0.52.0 kept the
// prefix as typed for an upload's manifests, under
// "archives//dataset/uploads/<id>/", and stored each of a direct upload's
// files under it as path.Join cleaned it, at
// "archives/dataset/uploads/<id>/files/<path>" (#2052), so the set's
// fixture.json records "archives//dataset/" as KeyPrefix and
// "archives/dataset/" as CleanedKeyPrefix.
func cleanedSet(set string) bool {
	return strings.HasPrefix(set, "cleaned-")
}

// cleanedFixturePrefix is the prefix a cleaned set is written under, and
// cleanedFixtureKeyPrefix the prefix path.Join cleaned it to.
const (
	cleanedFixturePrefix    = fixturePrefix + "//dataset"
	cleanedFixtureKeyPrefix = fixturePrefix + "/dataset/"
)

// fixtureSetsEnv names the only sets a generation run captures, separated by
// spaces, so a set added to a release's corpus is captured without
// regenerating those committed: a run of every set rewrites each fixture
// with new upload IDs. Empty captures every set.
const fixtureSetsEnv = "CARGOSHIP_FIXTURE_SETS"

// TestGenerateArchiveFixtures captures archives from released binaries. It skips
// unless scripts/gen-archive-fixtures.sh has staged the binaries and named the
// versions, so a normal `go test -tags e2e` run never runs one.
func TestGenerateArchiveFixtures(t *testing.T) {
	binDir := os.Getenv("CARGOSHIP_FIXTURE_BINDIR")
	versionList := os.Getenv("CARGOSHIP_FIXTURE_VERSIONS")
	if binDir == "" || versionList == "" {
		t.Skip("fixture generation is opt-in; run scripts/gen-archive-fixtures.sh")
	}
	// Under a real-AWS opt-in testenv leaves the credential chain alone, and a
	// released binary must never see it.
	if testenv.RealAWS() {
		t.Fatal("refusing to run released binaries with a real-AWS opt-in set; unset it")
	}

	// Every binary is checked before any runs.
	versions := strings.Fields(versionList)
	only := strings.Fields(os.Getenv(fixtureSetsEnv))
	for _, set := range only {
		if !slices.ContainsFunc(versions, func(v string) bool { return slices.Contains(fixtureSets(v), set) }) {
			t.Fatalf("%s names %q, which the generator captures for none of %v", fixtureSetsEnv, set, versions)
		}
	}
	for _, version := range versions {
		if err := verifyReleaseBinary(filepath.Join(binDir, version), version); err != nil {
			t.Fatalf("%s: refusing to run the binary: %v", version, err)
		}
	}

	front := startEmulatorFront(t, substrateURL)
	trap := startProxyTrap(t)
	trap.selfTest(t, front.url)
	frontBefore := front.count()
	// The last check, after every set: an attempt recorded late still fails
	// the run.
	t.Cleanup(func() {
		if n := trap.count(); n > 0 {
			t.Errorf("released binaries made %d connection(s) through the proxy: %v", n, trap.all())
		}
	})

	for _, version := range versions {
		bin := filepath.Join(binDir, version, "cargoship")
		t.Run(version+"/version", func(t *testing.T) {
			r := newReleaseRun(t, version, bin, front, trap)
			// A silent asset mismatch would label fixtures with the wrong
			// release, which is worse than having none.
			out, _ := r.mustRun(t, "--version")
			if !strings.Contains(" "+strings.Join(strings.Fields(out), " ")+" ", " "+strings.TrimPrefix(version, "v")+" ") {
				t.Fatalf("%s binary reports %q", version, strings.TrimSpace(out))
			}
		})
		for _, set := range fixtureSets(version) {
			if len(only) > 0 && !slices.Contains(only, set) {
				continue
			}
			t.Run(version+"/"+set, func(t *testing.T) {
				generateFixture(t, newReleaseRun(t, version, bin, front, trap), set)
			})
		}
	}
	t.Logf("released binaries sent %d request(s), all to the emulator and signed with the dummy key, and made %d proxy connection(s)",
		front.count()-frontBefore, trap.count())
}

// verifyReleaseBinary checks the binary staged in dir against the release's
// published checksums: dir holds the release asset for version
// (cargoship_<version>_<os>_<arch>.tar.gz), the release's checksums.txt, and
// the cargoship extracted from the asset. checksums.txt must name the asset
// exactly once with its SHA-256, and the binary must be the asset's cargoship,
// byte for byte. scripts/gen-archive-fixtures.sh checks the asset before it
// extracts it; this checks again, and the binary too, because the generator
// can be run on a directory staged any other way.
func verifyReleaseBinary(dir, version string) error {
	assets, err := filepath.Glob(filepath.Join(dir, "cargoship_"+strings.TrimPrefix(version, "v")+"_*.tar.gz"))
	if err != nil {
		return err
	}
	if len(assets) != 1 {
		return fmt.Errorf("want one release asset in %s, found %d %v", dir, len(assets), assets)
	}
	asset := assets[0]
	sums, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		return fmt.Errorf("read the release's checksums: %w", err)
	}
	var want []string
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == filepath.Base(asset) {
			want = append(want, strings.ToLower(f[0]))
		}
	}
	if len(want) != 1 {
		return fmt.Errorf("checksums.txt has %d entries for %s, want 1", len(want), filepath.Base(asset))
	}
	raw, err := os.ReadFile(asset)
	if err != nil {
		return err
	}
	if got := sha256Hex(raw); got != want[0] {
		return fmt.Errorf("%s has SHA-256 %s; checksums.txt says %s", filepath.Base(asset), got, want[0])
	}

	member, err := tarMember(raw, "cargoship")
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(asset), err)
	}
	bin, err := os.ReadFile(filepath.Join(dir, "cargoship"))
	if err != nil {
		return err
	}
	if sha256Hex(bin) != sha256Hex(member) {
		return fmt.Errorf("%s/cargoship isn't the cargoship in %s", dir, filepath.Base(asset))
	}
	return nil
}

// tarMember returns the content of the one regular file named name in the
// gzipped tar archive raw.
func tarMember(raw []byte, name string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	var found []byte
	n := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg || path.Clean(hdr.Name) != name {
			continue
		}
		n++
		if found, err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
	if n != 1 {
		return nil, fmt.Errorf("holds %d files named %s, want 1", n, name)
	}
	return found, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// generateFixture has one released binary write one fixture set and copies
// the bucket it wrote into testdata/.
func generateFixture(t *testing.T, r *releaseRun, set string) {
	t.Helper()

	bucket := fmt.Sprintf("gen-%s-%s", strings.ReplaceAll(r.version, ".", "-"), set)
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	fm := fixtureManifest{Version: r.version, Layout: "chunked", Prefix: fixturePrefix}
	if rootedSet(set) {
		// #2132: the prefix as the release recorded it, so the readers'
		// URL is s3://bucket//archives/uploads/<id>, as typed.
		fm.Prefix, fm.KeyPrefix = "/"+fixturePrefix, "/"
		if rootedSlashSet(set) {
			// #2545: the URL as typed, s3://bucket//archives/, which the
			// release's sync recorded as "/archives/".
			fm.Prefix, fm.KeyPrefix = "/"+fixturePrefix+"/", "/"+fixturePrefix+"//"
		}
		r.prefix = fm.Prefix
	}
	if cleanedSet(set) {
		fm.Prefix, fm.KeyPrefix, fm.CleanedKeyPrefix = cleanedFixturePrefix, cleanedFixturePrefix+"/", cleanedFixtureKeyPrefix
		r.prefix = fm.Prefix
	}
	dest := fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix)
	src := t.TempDir()

	// Note deliberately NOT passed: --direct-upload-threshold-mb. Older releases
	// accepted that flag and ignored it (the #316 no-op-flag bug), so layout is
	// chosen by DATA SHAPE — file sizes that fall on either side of the
	// direct-upload heuristic — which every version honors. write asserts the
	// binary took the layout the shape selects.
	if set == "direct" || set == "encrypted-direct" || set == "rooted-direct" || set == "cleaned-direct-compacted" ||
		set == "cleaned-direct-compacted-head" {
		fm.Layout = "direct"
	}
	if set != "direct" && set != "chunked" {
		fm.Set = set
	}
	upload := []string{"upload", src, dest, "--region", "us-east-1"}
	if fm.Layout == "chunked" {
		// Not for direct data: from v0.51.0 a chunk-shaping flag packs every
		// file into chunks (#1461).
		upload = append(upload, "--shard-count", "2")
	}
	var want map[string][]byte
	var kmsKeyID string
	switch set {
	case "direct", "chunked", "rooted-direct", "rooted-chunked":
		want = fixtureSourceFiles(t, src, fm.Layout)
		fm.UploadIDs = []string{r.write(t, bucket, fm.Layout, upload...)}
	case "chain", "compacted", "rooted-chain", "rooted-slash-sync":
		// rooted-slash-sync is the chain's three syncs, but v0.43.1 found
		// none of its versions under "/archives//uploads/", so each is a
		// full version of a dataset of its own (#2545).
		want = map[string][]byte{}
		for v := 1; v <= len(chainVersions); v++ {
			for name, content := range writeChainVersion(t, src, v) {
				want[name] = content
			}
			fm.UploadIDs = append(fm.UploadIDs, r.write(t, bucket, "chunked",
				"sync", src, dest, "--region", "us-east-1", "--shard-count", "2"))
		}
		if set == "compacted" {
			r.prune(t, bucket, fm.UploadIDs)
		}
	case "cleaned-direct-compacted", "cleaned-direct-compacted-head":
		// Three direct syncs, then the prune that compacts the second: it
		// merges the first's data.bin into it, at the first's key under the
		// prefix as path.Join cleaned it, and removes the first's manifest.
		// #2689 review round 4: cleaned-direct-compacted-head's prune keeps
		// the head alone, so it compacts the head, which merges the first's
		// data.bin and the second's notes.txt, each at its own version's key
		// there, and removes both their manifests.
		want = map[string][]byte{}
		for v := 1; v <= len(directChainVersions); v++ {
			for name, content := range writeDirectChainVersion(t, src, v) {
				want[name] = content
			}
			fm.UploadIDs = append(fm.UploadIDs, r.write(t, bucket, "direct",
				"sync", src, dest, "--region", "us-east-1"))
		}
		keep := 2
		if set == "cleaned-direct-compacted-head" {
			keep = 1
		}
		r.pruneKeepLast(t, bucket, fm.UploadIDs, keep)
		for _, id := range fm.UploadIDs {
			if len(listKeys(t, bucket, cleanedFixtureKeyPrefix+"uploads/"+id+"/files/")) == 0 {
				t.Fatalf("%s: sync %s stored no file under %s, so it isn't the layout before #2052", r.version, id, cleanedFixtureKeyPrefix)
			}
		}
	case "balanced":
		want = fixtureSourceFiles(t, src, "chunked")
		fm.UploadIDs = []string{r.write(t, bucket, "chunked", upload...)}
		r.balance(t, bucket, fm.UploadIDs[0])
	case "encrypted", "encrypted-direct":
		want = fixtureSourceFiles(t, src, fm.Layout)
		kmsKeyID = createFixtureKMSKey(t, r.version+"/"+set)
		fm.UploadIDs = []string{r.write(t, bucket, fm.Layout,
			append(upload, "--kms-key-id", kmsKeyID, "--encrypt-manifest")...)}
	default:
		t.Fatalf("unknown fixture set %q", set)
	}
	fm.UploadID = fm.UploadIDs[len(fm.UploadIDs)-1]

	manifests := uploadManifests(t, bucket, fm.Prefix)
	fm.ManifestKey = manifests[fm.UploadID]
	if fm.ManifestKey == "" {
		t.Fatalf("%s/%s: upload %s has no manifest; the bucket holds %v", r.version, set, fm.UploadID, manifests)
	}

	// Read the path strings back out of the archive's OWN manifests rather than
	// assuming their shape. `restore --file` matches against these, and older
	// releases record absolute source paths — an assumption here would silently
	// address nothing.
	var recorded map[string]string
	if kmsKeyID != "" {
		recorded, fm.Bucket = r.encryptedFilePaths(t, bucket, fm.UploadID)
	} else {
		recorded = chainFilePaths(t, bucket, fm.Prefix, fm.UploadID)
	}
	if len(recorded) != len(want) {
		t.Fatalf("%s/%s: the manifests name %d files %v, wrote %d", r.version, set, len(recorded), recorded, len(want))
	}
	for base, mp := range recorded {
		content, ok := want[base]
		if !ok {
			t.Fatalf("%s/%s: manifest names %q, which we never wrote", r.version, set, mp)
		}
		sum := sha256.Sum256(content)
		fm.Files = append(fm.Files, fixtureFile{
			ManifestPath: mp,
			Base:         base,
			SHA256:       hex.EncodeToString(sum[:]),
			Size:         int64(len(content)),
		})
	}
	sort.Slice(fm.Files, func(i, j int) bool { return fm.Files[i].Base < fm.Files[j].Base })

	dir := filepath.Join(archivesDir, r.version, set)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	captureObjectTree(t, bucket, dir, fm.KeyPrefix, fm.CleanedKeyPrefix)
	if kmsKeyID != "" {
		captureKMSKey(t, dir, kmsKeyID)
	}
	writeFixtureManifest(t, dir, fm)

	t.Logf("captured %s/%s → %s (uploads %v)", r.version, set, dir, fm.UploadIDs)
}

// --- the released binary's run ----------------------------------------------

// releaseRun runs one released binary in the isolated environment.
type releaseRun struct {
	version string
	bin     string
	env     []string
	workDir string
	front   *emulatorFront
	trap    *proxyTrap
	// prefix is the prefix write finds the release's uploads under:
	// fixturePrefix, or for a rooted set "/" + fixturePrefix (rootedSet).
	prefix string
}

func newReleaseRun(t *testing.T, version, bin string, front *emulatorFront, trap *proxyTrap) *releaseRun {
	t.Helper()
	r := &releaseRun{
		version: version,
		bin:     bin,
		env:     isolatedEnv(t, front.url, trap.url),
		workDir: t.TempDir(),
		front:   front,
		trap:    trap,
		prefix:  fixturePrefix,
	}
	t.Logf("%s runs with exactly this environment: %s", version, strings.Join(r.env, " "))
	return r
}

// isolatedEnv is the whole environment a released binary runs with. It is
// built from nothing rather than filtered from os.Environ(), so no variable of
// the machine running the generator reaches the binary.
func isolatedEnv(t *testing.T, endpoint, proxy string) []string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	empty := filepath.Join(root, "empty")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const local = "127.0.0.1,localhost"
	return []string{
		// No magika and no aws CLI: nothing for the binary to run that
		// reaches anything.
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"USERPROFILE=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"TMPDIR=" + tmp,
		"AWS_CONFIG_FILE=" + empty,
		"AWS_SHARED_CREDENTIALS_FILE=" + empty,
		"AWS_ACCESS_KEY_ID=test",
		"AWS_SECRET_ACCESS_KEY=test",
		"AWS_REGION=us-east-1",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_ENDPOINT_URL=" + endpoint,
		"HTTPS_PROXY=" + proxy,
		"HTTP_PROXY=" + proxy,
		"https_proxy=" + proxy,
		"http_proxy=" + proxy,
		"NO_PROXY=" + local,
		"no_proxy=" + local,
	}
}

// run runs the binary with args and returns its stdout and stderr. It fails
// the test if the command made any connection through the proxy, and logs the
// requests the emulator saw from it.
func (r *releaseRun) run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Env = r.env
	cmd.Dir = r.workDir
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf

	frontBefore, trapBefore := r.front.count(), r.trap.count()
	err = cmd.Run()
	reqs := r.front.since(frontBefore)
	t.Logf("%s %s: %d request(s), all to the emulator: %s", r.version, args[0], len(reqs), summarizeRequests(reqs))
	for _, q := range reqs {
		t.Logf("    %s", q)
	}
	if attempts := r.trap.since(trapBefore); len(attempts) > 0 {
		t.Fatalf("%s %s connected through the proxy, so a request left for somewhere other than the emulator: %v\n%s%s",
			r.version, strings.Join(args, " "), attempts, outBuf.String(), errBuf.String())
	}
	if err := signedWithDummyKey(reqs); err != nil {
		t.Fatalf("%s %s: %v", r.version, strings.Join(args, " "), err)
	}
	return outBuf.String(), errBuf.String(), err
}

// dummyAccessKey is the only access key a released binary is given.
const dummyAccessKey = "test"

// signedWithDummyKey fails on a request that isn't signed with the dummy
// access key: one unsigned, or signed with a key the binary found somewhere
// other than its environment.
func signedWithDummyKey(reqs []frontRequest) error {
	for _, q := range reqs {
		if q.AccessKey != dummyAccessKey {
			return fmt.Errorf("sent the emulator %s signed with access key %q, not the dummy %q", q, q.AccessKey, dummyAccessKey)
		}
	}
	return nil
}

// mustRun is run, failing the test on a non-zero exit. It returns stdout and
// the combined output.
func (r *releaseRun) mustRun(t *testing.T, args ...string) (stdout, combined string) {
	t.Helper()
	stdout, stderr, err := r.run(t, args...)
	if err != nil {
		t.Fatalf("%s %s failed: %v\n%s%s", r.version, strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout, stdout + stderr
}

// write runs a command that writes one upload, and returns that upload's ID.
// It fails unless the command added exactly one manifest under the prefix and
// the upload took layout, judged both by what the binary said and by what it
// stored: a chunked upload stores shard chunks and a direct one none. That is
// the difference between "two fixtures" and "the same fixture twice".
func (r *releaseRun) write(t *testing.T, bucket, layout string, args ...string) string {
	t.Helper()
	before := uploadManifests(t, bucket, r.prefix)
	_, out := r.mustRun(t, args...)
	var added []string
	for id := range uploadManifests(t, bucket, r.prefix) {
		if _, ok := before[id]; !ok {
			added = append(added, id)
		}
	}
	if len(added) != 1 {
		t.Fatalf("%s %s wrote %d upload manifest(s) %v, want 1\n%s", r.version, args[0], len(added), added, out)
	}
	id := added[0]

	saidDirect := strings.Contains(out, "direct upload mode")
	chunks := 0
	for _, key := range listKeys(t, bucket, fmt.Sprintf("%s/uploads/%s/", r.prefix, id)) {
		if strings.Contains(key, "/shard-") {
			chunks++
		}
	}
	if (layout == "direct") != saidDirect || (layout == "direct") != (chunks == 0) {
		t.Fatalf("%s: wanted the %s layout but the binary said direct=%v and stored %d shard chunk(s)\n%s",
			r.version, layout, saidDirect, chunks, out)
	}
	return id
}

// prune has the release compact the chain in ids: it keeps the newest two
// versions, so the oldest kept is rewritten self-contained and the root is
// deleted.
func (r *releaseRun) prune(t *testing.T, bucket string, ids []string) {
	t.Helper()
	r.pruneKeepLast(t, bucket, ids, 2)
}

// pruneKeepLast has the release prune the chain in ids to its newest keep
// versions: the oldest kept is rewritten self-contained, and every version
// before it is deleted (#2689 review round 4).
func (r *releaseRun) pruneKeepLast(t *testing.T, bucket string, ids []string, keep int) {
	t.Helper()
	_, out := r.mustRun(t, "dataset", "prune", fmt.Sprintf("s3://%s/%s", bucket, r.prefix),
		"--dataset-id", ids[0], "--keep-last", strconv.Itoa(keep), "--force", "--region", "us-east-1")
	manifests := uploadManifests(t, bucket, r.prefix)
	compacted := len(ids) - keep
	for _, id := range ids[:compacted] {
		if _, ok := manifests[id]; ok {
			t.Fatalf("%s: prune kept the version %s it should have removed\n%s", r.version, id, out)
		}
	}
	backup := fmt.Sprintf("%s/uploads/%s/manifest.json.gz.pre-compact.bak", r.prefix, ids[compacted])
	if !slices.Contains(listKeys(t, bucket, r.prefix+"/"), backup) {
		t.Fatalf("%s: prune left no %s, so it compacted nothing\n%s", r.version, backup, out)
	}
}

// balance has the release rebalance upload id. The chunked data's two files
// share one chunk in one of the two shards, so a 1.5x threshold moves one of
// them into a new chunk in the other.
func (r *releaseRun) balance(t *testing.T, bucket, id string) {
	t.Helper()
	args := []string{"balance", fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, id),
		"--execute", "--threshold", "1.5", "--region", "us-east-1"}
	// Later releases ask before an early deletion, and say so in their help.
	if help, _ := r.mustRun(t, "balance", "--help"); strings.Contains(help, "--yes") {
		args = append(args, "--yes")
	}
	_, out := r.mustRun(t, args...)
	for _, key := range listKeys(t, bucket, fmt.Sprintf("%s/uploads/%s/", fixturePrefix, id)) {
		if strings.Contains(path.Base(key), "chunk-rebalance-") {
			return
		}
	}
	t.Fatalf("%s: balance wrote no rebalance chunk\n%s", r.version, out)
}

// encryptedFilePaths returns each file's path by base name, and the bucket,
// as the release's own `info --json` decodes its encrypted manifest: an
// encrypted manifest can't be read with a narrow type, and today's reader is
// what the fixture tests.
func (r *releaseRun) encryptedFilePaths(t *testing.T, bucket, id string) (map[string]string, string) {
	t.Helper()
	stdout, _ := r.mustRun(t, "info", fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, id),
		"--json", "--region", "us-east-1")
	var doc archiveManifest
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%s info --json printed no manifest: %v\n%s", r.version, err, stdout)
	}
	if doc.Bucket != bucket {
		t.Fatalf("%s: the encrypted manifest records bucket %q, wrote to %q", r.version, doc.Bucket, bucket)
	}
	paths := map[string]string{}
	for _, f := range doc.Files {
		paths[path.Base(f.Path)] = f.Path
	}
	return paths, doc.Bucket
}

// --- source data ------------------------------------------------------------

// pattern returns n deterministic bytes. It compresses hard, so a 6 MiB file
// stores as a few KB.
func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + int(seed)) % 251)
	}
	return b
}

// fixtureSourceFiles writes the source tree for a fixture and returns the exact
// bytes written, keyed by name.
//
// Content is deterministic (a fixed byte pattern, no randomness) so regenerating
// a version's fixture produces identical source data and the diff shows only
// what the writer actually changed.
func fixtureSourceFiles(t *testing.T, dir, layout string) map[string][]byte {
	t.Helper()

	files := map[string][]byte{}
	switch layout {
	case "direct":
		// Small files with a small average size take the direct-upload fast path.
		files["notes.txt"] = []byte("cross-version fixture: plain text\n")
		files["data.bin"] = pattern(4096, 7)
	case "chunked":
		// Average file size >= 5 MB defeats the direct-upload heuristic in every
		// release, so these land in the sharded tar.zst layout. The pattern
		// compresses hard, so the committed fixture stays a couple of KB.
		files["big-a.bin"] = pattern(6*1024*1024, 11)
		files["big-b.bin"] = pattern(6*1024*1024, 23)
	default:
		t.Fatalf("unknown layout %q", layout)
	}

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// chainVersions are what each sync of a chain changes: the first writes the
// chunked data, the second rewrites big-b.bin and adds big-c.bin, and the third
// rewrites big-a.bin. A rewrite changes the size as well as the content, so no
// release's change detection misses it, and every file stays over the 5 MB
// average that keeps each version chunked.
var chainVersions = []map[string]func() []byte{
	{
		"big-a.bin": func() []byte { return pattern(6*1024*1024, 11) },
		"big-b.bin": func() []byte { return pattern(6*1024*1024, 23) },
	},
	{
		"big-b.bin": func() []byte { return pattern(6*1024*1024+4096, 29) },
		"big-c.bin": func() []byte { return pattern(6*1024*1024, 37) },
	},
	{
		"big-a.bin": func() []byte { return pattern(6*1024*1024+8192, 41) },
	},
}

// directChainVersions are what each sync of a direct chain changes (#2689):
// the first writes the direct data, the second rewrites notes.txt, and the
// third adds more.txt. data.bin is the first's alone, so the head reads it
// through the version the prune compacted. Every file is small, so each sync
// takes the direct layout, and a rewrite changes the size as well as the
// content.
var directChainVersions = []map[string]func() []byte{
	{
		"notes.txt": func() []byte { return []byte("cross-version fixture: plain text\n") },
		"data.bin":  func() []byte { return pattern(4096, 7) },
	},
	{
		"notes.txt": func() []byte { return []byte("cross-version fixture: plain text, rewritten by the second sync\n") },
	},
	{
		"more.txt": func() []byte { return []byte("cross-version fixture: added by the third sync\n") },
	},
}

// writeDirectChainVersion writes version v (from 1) of a direct chain's
// source tree into dir and returns the files it wrote.
func writeDirectChainVersion(t *testing.T, dir string, v int) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for name, gen := range directChainVersions[v-1] {
		files[name] = gen()
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// writeChainVersion writes version v (from 1) of a chain's source tree into
// dir and returns the files it wrote.
func writeChainVersion(t *testing.T, dir string, v int) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for name, gen := range chainVersions[v-1] {
		files[name] = gen()
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// --- reading what the binary wrote ------------------------------------------

// uploadManifests maps each upload under prefix with a manifest to that
// manifest's key, plaintext or encrypted.
func uploadManifests(t *testing.T, bucket, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	base := prefix + "/uploads/"
	for _, key := range listKeys(t, bucket, base) {
		id, name, ok := strings.Cut(strings.TrimPrefix(key, base), "/")
		if ok && (name == "manifest.json.gz" || name == "manifest.encrypted.json.gz") {
			out[id] = key
		}
	}
	return out
}

// chainFilePaths returns each file of head's effective view by base name, with
// the path the newest manifest in its chain that lists it recorded.
func chainFilePaths(t *testing.T, bucket, prefix, head string) map[string]string {
	t.Helper()
	paths := map[string]string{}
	seen := map[string]bool{}
	for id := head; id != ""; {
		if seen[id] {
			t.Fatalf("the chain from %s loops at %s", head, id)
		}
		seen[id] = true
		key := fmt.Sprintf("%s/uploads/%s/manifest.json.gz", prefix, id)
		obj, err := fixtureS3Client().GetObject(context.Background(), &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			t.Fatalf("get manifest %s: %v", key, err)
		}
		doc := parseArchiveManifest(t, key, readAllAndClose(t, obj))
		for _, f := range doc.Files {
			if base := path.Base(f.Path); paths[base] == "" {
				paths[base] = f.Path
			}
		}
		id = doc.PreviousManifestID
	}
	return paths
}

// listKeys returns every key in bucket under prefix.
func listKeys(t *testing.T, bucket, prefix string) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(fixtureS3Client(), &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			t.Fatalf("list %s/%s: %v", bucket, prefix, err)
		}
		for _, obj := range page.Contents {
			keys = append(keys, aws.ToString(obj.Key))
		}
	}
	return keys
}

// captureObjectTree copies every object in bucket to dir, preserving key paths
// so the tree can be replayed verbatim later. Each key must start with
// keyPrefix, which is cut from its path (fixtureManifest.KeyPrefix), or with
// cleanedKeyPrefix when it isn't "", which is cut from its path under
// objects-cleaned/ (fixtureManifest.CleanedKeyPrefix, #2689), and the rest of
// it must be a path that holds every segment of the key: one with an empty
// segment would be replayed at another key.
func captureObjectTree(t *testing.T, bucket, dir, keyPrefix, cleanedKeyPrefix string) {
	t.Helper()
	ctx := context.Background()
	client := fixtureS3Client()

	for _, key := range listKeys(t, bucket, "") {
		tree := "objects"
		rel, ok := strings.CutPrefix(key, keyPrefix)
		if !ok && cleanedKeyPrefix != "" {
			tree = cleanedObjectsDir
			rel, ok = strings.CutPrefix(key, cleanedKeyPrefix)
		}
		if !ok || rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.Contains(rel, "//") {
			t.Fatalf("can't capture the key %q under the key prefix %q: a file path would lose a segment of it", key, keyPrefix)
		}
		body, err := client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		data := readAllAndClose(t, body)

		// The upload ID is part of the key, so keys are stored relative to
		// the bucket root and replayed as-is.
		dest := filepath.Join(dir, tree, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// --- KMS --------------------------------------------------------------------

// kmsStateFile holds an encrypted fixture's KMS key as the emulator stored it.
// The emulator's ciphertext names its key, and Decrypt needs that key's record,
// which no API can recreate under the same ID.
const kmsStateFile = "kms-state.json"

// kmsNamespace is the emulator's state namespace for KMS (substrate's
// kmsNamespace).
const kmsNamespace = "kms"

// createFixtureKMSKey creates a symmetric key in the emulator and returns its
// ARN.
func createFixtureKMSKey(t *testing.T, description string) string {
	t.Helper()
	out, err := fixtureKMSClient().CreateKey(context.Background(), &kms.CreateKeyInput{
		Description: aws.String("cargoship cross-version fixture " + description),
	})
	if err != nil {
		t.Fatalf("create KMS key: %v", err)
	}
	return aws.ToString(out.KeyMetadata.Arn)
}

// captureKMSKey writes the emulator's records of the key keyARN names to dir.
func captureKMSKey(t *testing.T, dir, keyARN string) {
	t.Helper()
	keyID := keyARN[strings.LastIndex(keyARN, "/")+1:]
	ctx := context.Background()
	keys, err := substrateState.List(ctx, kmsNamespace, "")
	if err != nil {
		t.Fatalf("list KMS state: %v", err)
	}
	records := map[string]string{}
	for _, k := range keys {
		if !strings.HasSuffix(k, "/"+keyID) {
			continue
		}
		v, err := substrateState.Get(ctx, kmsNamespace, k)
		if err != nil {
			t.Fatalf("get KMS state %s: %v", k, err)
		}
		records[k] = string(v)
	}
	if len(records) == 0 {
		t.Fatalf("the emulator holds no record of KMS key %s", keyID)
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, kmsStateFile), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- the emulator's front, and the proxy trap -------------------------------

// emulatorFront is a reverse proxy in front of the emulator, and a released
// binary's only endpoint. It logs every request it forwards.
type emulatorFront struct {
	url  string
	mu   sync.Mutex
	reqs []frontRequest
}

// frontRequest is one logged request: the access key it was signed with, the
// service and Region it was signed for, and the operation. An unsigned
// request has no access key.
type frontRequest struct {
	AccessKey, Service, Region, Op, Method, Path string
}

func (q frontRequest) String() string {
	return fmt.Sprintf("%s:%s (%s, %s %s)", q.Service, q.Op, q.Region, q.Method, q.Path)
}

func startEmulatorFront(t *testing.T, target string) *emulatorFront {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	f := &emulatorFront{}
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(u)
		r.Out.Host = r.In.Host // the binary signed this Host
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.record(req)
		rp.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *emulatorFront) record(req *http.Request) {
	q := frontRequest{Method: req.Method, Path: req.URL.Path, Service: "unsigned"}
	// A header signature, or a presigned URL's.
	scope := req.URL.Query().Get("X-Amz-Credential")
	if _, cred, ok := strings.Cut(req.Header.Get("Authorization"), "Credential="); ok {
		scope, _, _ = strings.Cut(cred, ",")
	}
	if parts := strings.Split(scope, "/"); len(parts) == 5 {
		q.AccessKey, q.Region, q.Service = parts[0], parts[2], parts[3]
	}
	switch target := req.Header.Get("X-Amz-Target"); {
	case target != "":
		q.Op = target[strings.LastIndex(target, ".")+1:]
	case strings.HasPrefix(req.Header.Get("Content-Type"), "application/x-www-form-urlencoded"):
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		q.Op = form.Get("Action")
	case q.Service == "s3":
		q.Op = s3Operation(req)
	default:
		q.Op = req.Method
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, q)
	f.mu.Unlock()
}

func (f *emulatorFront) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *emulatorFront) since(n int) []frontRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]frontRequest(nil), f.reqs[n:]...)
}

// s3Operation names the S3 operation a REST request makes.
func s3Operation(req *http.Request) string {
	q := req.URL.Query()
	has := func(k string) bool { _, ok := q[k]; return ok }
	_, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	object := key != ""
	switch {
	case req.Method == http.MethodGet && object && has("uploadId"):
		return "ListParts"
	case req.Method == http.MethodGet && object && has("tagging"):
		return "GetObjectTagging"
	case req.Method == http.MethodGet && object:
		return "GetObject"
	case req.Method == http.MethodGet && has("list-type"):
		return "ListObjectsV2"
	case req.Method == http.MethodGet && has("uploads"):
		return "ListMultipartUploads"
	case req.Method == http.MethodGet && has("versions"):
		return "ListObjectVersions"
	case req.Method == http.MethodGet && has("location"):
		return "GetBucketLocation"
	case req.Method == http.MethodHead && object:
		return "HeadObject"
	case req.Method == http.MethodHead:
		return "HeadBucket"
	case req.Method == http.MethodPut && object && has("partNumber"):
		return "UploadPart"
	case req.Method == http.MethodPut && object && has("tagging"):
		return "PutObjectTagging"
	case req.Method == http.MethodPut && object && req.Header.Get("X-Amz-Copy-Source") != "":
		return "CopyObject"
	case req.Method == http.MethodPut && object:
		return "PutObject"
	case req.Method == http.MethodPost && object && has("uploads"):
		return "CreateMultipartUpload"
	case req.Method == http.MethodPost && object && has("uploadId"):
		return "CompleteMultipartUpload"
	case req.Method == http.MethodPost && has("delete"):
		return "DeleteObjects"
	case req.Method == http.MethodDelete && object && has("uploadId"):
		return "AbortMultipartUpload"
	case req.Method == http.MethodDelete && object:
		return "DeleteObject"
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return req.Method + "?" + strings.Join(keys, "&")
}

// summarizeRequests counts reqs by service and operation.
func summarizeRequests(reqs []frontRequest) string {
	counts := map[string]int{}
	for _, q := range reqs {
		counts[q.Service+":"+q.Op]++
	}
	ops := make([]string, 0, len(counts))
	for op, n := range counts {
		ops = append(ops, fmt.Sprintf("%s×%d", op, n))
	}
	sort.Strings(ops)
	return strings.Join(ops, " ")
}

// proxyTrap is the HTTP and HTTPS proxy a released binary is given. It
// forwards nothing: it records the first line of each connection (the CONNECT
// target or absolute URL of a request bound off the loopback) and closes it,
// so the request fails. NO_PROXY keeps the emulator's traffic off it.
type proxyTrap struct {
	url      string
	mu       sync.Mutex
	attempts []string
}

func startProxyTrap(t *testing.T) *proxyTrap {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the proxy trap: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	p := &proxyTrap{url: "http://" + ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.take(conn)
		}
	}()
	return p
}

// take records conn and closes it. The record is made before the close, so a
// client that saw its request fail has been recorded.
func (p *proxyTrap) take(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts = append(p.attempts, fmt.Sprintf("%s %q", conn.RemoteAddr(), strings.TrimSpace(line)))
}

func (p *proxyTrap) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.attempts)
}

func (p *proxyTrap) since(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.attempts[n:]...)
}

func (p *proxyTrap) all() []string { return p.since(0) }

// selfTest shows a released binary's environment sends anything bound off
// the loopback to the trap, so the trap's zero count means nothing was. It
// re-runs this test binary as TestFixtureProxyHelper with isolatedEnv's
// environment, and the helper sends a request to a name that can't resolve
// through Go's default transport, which reads the proxy variables as a
// released binary's does. The trap must record that CONNECT and fail it. A
// misspelt proxy variable, or a NO_PROXY that covers the name, would let the
// request go direct and fail this. It then clears the record.
func (p *proxyTrap) selfTest(t *testing.T, endpoint string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestFixtureProxyHelper$", "-test.count=1", "-test.v")
	cmd.Env = append(isolatedEnv(t, endpoint, p.url), proxyHelperEnv+"=1")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the proxy self-test's helper failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("--- PASS: TestFixtureProxyHelper")) {
		t.Fatalf("the proxy self-test's helper didn't run:\n%s", out)
	}
	got := p.all()
	if len(got) != 1 || !strings.Contains(got[0], "CONNECT egress-check.invalid:443") {
		t.Fatalf("in a released binary's environment, a request to egress-check.invalid reached the proxy trap as %v; want one CONNECT", got)
	}
	p.mu.Lock()
	p.attempts = nil
	p.mu.Unlock()
	t.Logf("proxy trap at %s: in a released binary's environment, a request bound off the loopback goes to it and fails (%s)", p.url, got[0])
}

// proxyHelperEnv marks a run of this test binary as the proxy self-test's
// helper. TestMain then starts no emulator and builds nothing.
const proxyHelperEnv = "CARGOSHIP_FIXTURE_PROXY_HELPER"

// TestFixtureProxyHelper is selfTest's helper, not a test of its own: it skips
// unless selfTest runs it. It sends a request to a name that can't resolve
// through http.DefaultClient, which honours HTTPS_PROXY and NO_PROXY, and
// requires it to fail.
func TestFixtureProxyHelper(t *testing.T) {
	if os.Getenv(proxyHelperEnv) == "" {
		t.Skip("the proxy self-test's helper; selfTest runs it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://egress-check.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a request to egress-check.invalid succeeded")
	}
	t.Logf("a request to egress-check.invalid failed, as it must: %v", err)
}

// TestFixtureIsolationSelfTest runs the generator's isolation checks without a
// released binary, so CI keeps them working: the proxy trap's self-test in a
// released binary's environment, and the front's record of who signed a
// request.
func TestFixtureIsolationSelfTest(t *testing.T) {
	front := startEmulatorFront(t, substrateURL)
	trap := startProxyTrap(t)
	trap.selfTest(t, front.url)
	if n := trap.count(); n != 0 {
		t.Fatalf("the self-test left %d attempt(s) recorded", n)
	}

	// Two signed requests through the front: one with the dummy key, which
	// passes, and one with another key, which must not.
	for _, key := range []string{dummyAccessKey, "AKIAOTHERKEY"} {
		before := front.count()
		client := s3.NewFromConfig(aws.Config{
			Region:       "us-east-1",
			BaseEndpoint: aws.String(front.url),
			Credentials:  credentials.NewStaticCredentialsProvider(key, "secret", ""),
		}, func(o *s3.Options) { o.UsePathStyle = true })
		_, _ = client.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String("isolation-self-test")})
		reqs := front.since(before)
		if len(reqs) != 1 || reqs[0].AccessKey != key || reqs[0].Service != "s3" || reqs[0].Region != "us-east-1" ||
			reqs[0].Op != "HeadBucket" {
			t.Fatalf("the front recorded %+v for one HeadBucket signed with %q", reqs, key)
		}
		err := signedWithDummyKey(reqs)
		if (key == dummyAccessKey) != (err == nil) {
			t.Errorf("signedWithDummyKey(a request signed with %q) = %v", key, err)
		}
	}
	if err := signedWithDummyKey([]frontRequest{{Service: "unsigned", Method: http.MethodGet, Path: "/"}}); err == nil {
		t.Error("signedWithDummyKey passed an unsigned request")
	}
}

// TestVerifyReleaseBinary pins the checks the generator makes before it runs a
// downloaded binary, on a staged release it builds itself.
func TestVerifyReleaseBinary(t *testing.T) {
	const version = "v0.99.0"
	const asset = "cargoship_0.99.0_darwin_arm64.tar.gz"
	bin := []byte("the released binary")
	tarball := func(t *testing.T, members map[string][]byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(zw)
		names := make([]string, 0, len(members))
		for name := range members {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(members[name])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(members[name]); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	good := tarball(t, map[string][]byte{"cargoship": bin, "LICENSE": []byte("license")})
	entry := func(b []byte, name string) string { return sha256Hex(b) + "  " + name + "\n" }

	tests := []struct {
		name    string
		asset   []byte // nil: no asset staged
		sums    string
		binary  []byte
		wantErr string // empty: verifies
	}{
		{name: "matches", asset: good, sums: entry([]byte("other"), "checksums.sbom") + entry(good, asset), binary: bin},
		{name: "binary-mode marker", asset: good, sums: sha256Hex(good) + " *" + asset + "\n", binary: bin},
		{name: "no asset", sums: entry(good, asset), binary: bin, wantErr: "want one release asset"},
		{name: "no entry", asset: good, sums: entry(good, "cargoship_0.99.0_linux_arm64.tar.gz"), binary: bin,
			wantErr: "0 entries"},
		{name: "two entries", asset: good, sums: entry(good, asset) + entry(good, asset), binary: bin, wantErr: "2 entries"},
		{name: "asset differs", asset: tarball(t, map[string][]byte{"cargoship": []byte("swapped")}), sums: entry(good, asset),
			binary: bin, wantErr: "checksums.txt says"},
		{name: "binary isn't the asset's", asset: good, sums: entry(good, asset), binary: []byte("swapped"),
			wantErr: "isn't the cargoship in"},
		{name: "asset holds no cargoship", asset: tarball(t, map[string][]byte{"LICENSE": []byte("x")}),
			binary: bin, wantErr: "holds 0 files named cargoship"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sums := tt.sums
			if tt.asset != nil {
				if err := os.WriteFile(filepath.Join(dir, asset), tt.asset, 0o644); err != nil {
					t.Fatal(err)
				}
				if sums == "" {
					sums = entry(tt.asset, asset)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(sums), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cargoship"), tt.binary, 0o755); err != nil {
				t.Fatal(err)
			}
			err := verifyReleaseBinary(dir, version)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("verifyReleaseBinary = %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("verifyReleaseBinary = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}
