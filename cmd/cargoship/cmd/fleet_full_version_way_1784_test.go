package cmd

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// bareForceSync is the advice #1784 removes: a sync with no excludes.
const bareForceSync = "run `cargoship sync --force` once for this source and writer"

// cacheEntryRemoval is how removeCacheEntryFor names the removal of the
// manifest cache entry at path on the platform the test runs on (#2046):
// through compose, quoted for a POSIX shell, or, on Windows, where the
// agent runs without compose, in PowerShell.
func cacheEntryRemoval(path string) string {
	if runtime.GOOS == "windows" {
		return "with " + removalCommand(path) + " in PowerShell"
	}
	return "with " + removalCommand(path)
}

// removalCommand is the command, in backticks, a refusal names to remove
// the file at path on the platform the test runs on (#2046): rm through
// compose, quoted for a POSIX shell, or Remove-Item on Windows.
func removalCommand(path string) string {
	if runtime.GOOS == "windows" {
		return "`" + shellarg.RemoveCommand(path) + "`"
	}
	return "`" + composeExec + " " + shellarg.RemoveCommand(path) + "`"
}

// hostRemoval is how a refusal names the removal of the file at path on a
// host that runs the agent without compose, on the platform the test runs
// on (#2046): rm, quoted for a POSIX shell, after the compose command, or
// on Windows, where the agent runs without compose, Remove-Item in
// PowerShell.
func hostRemoval(path string) string {
	if runtime.GOOS == "windows" {
		return "`" + shellarg.RemoveCommand(path) + "` in PowerShell"
	}
	return "`" + shellarg.RemoveCommand(path) + "` on a host"
}

// forceSyncCommand is how a refusal names the `cargoship sync --force` of
// p's source on the platform the test runs on (#2046): through compose, or
// on Windows, where the agent runs without compose, as it is, in
// PowerShell.
func forceSyncCommand(p syncRunParams) string {
	if runtime.GOOS == "windows" {
		return "`" + fleetForceSyncCommand(p) + "` once, in PowerShell"
	}
	return "`" + composeExec + " " + fleetForceSyncCommand(p) + "`"
}

// onPlatform is posix, or on Windows pwsh: a command's text as CargoShip
// quotes it for the platform's shell (#2046, shellarg.Quote).
func onPlatform(posix, pwsh string) string {
	if runtime.GOOS == "windows" {
		return pwsh
	}
	return posix
}

// watchPathParams is cacheTestParams for a watch path that excludes paths and
// encrypts, as a signed config sets them.
func watchPathParams(t *testing.T, store *manifestcache.Store) syncRunParams {
	t.Helper()
	p := cacheTestParams(t, store)
	p.excludePatterns = []string{"*.tmp", "scratch/"}
	p.enc = syncEncryption{kmsKeyID: "arn:aws:kms:us-west-2:111122223333:key/cargoship-test-1784", encryptManifest: true}
	p.region = "us-west-2"
	p.storageClass = "GLACIER_IR"
	return p
}

// TestFleetRefusals_NameAFullVersionThatKeepsTheWatchPathsExcludes pins
// #1784. Three refusals of an agent cycle sent the operator to `cargoship
// sync --force`, which scans with no excludes, so its full version backed up
// whatever the watch path's exclude_patterns keep out, and stored it without
// the watch path's encryption. A cycle that reads S3 now names the sync that
// keeps them: the watch path's source, destination and writer, each
// exclude pattern, and its encryption. A cycle that diffs against its
// manifest cache can't read S3 and stays on the entry, so its way is to
// remove the entry, and the next cycle uploads the full version itself.
func TestFleetRefusals_NameAFullVersionThatKeepsTheWatchPathsExcludes(t *testing.T) {
	sync := []string{
		"cargoship sync --force /share/data s3://fleet-bucket/base --writer-id lab-nas-1",
		"--exclude '*.tmp' --exclude scratch/",
		"--kms-key-id arn:aws:kms:us-west-2:111122223333:key/cargoship-test-1784 --encrypt-manifest",
		"--region us-west-2 --storage-class GLACIER_IR",
		onPlatform("docker compose exec ghostship", "once, in PowerShell"),
	}
	for _, c := range []struct {
		name  string
		read  error
		want  func(store *manifestcache.Store) []string
		cache bool
	}{
		{"the previous state can't be read", errors.New("cargoship-test-1784: the manifest is corrupt"),
			func(*manifestcache.Store) []string { return sync }, false},
		{"a manifest of the chain is refused (#1629)", fmt.Errorf("cargoship-test-1784: %w", manifest.ErrManifestDowngrade),
			func(*manifestcache.Store) []string { return sync }, false},
		{"a newer cargoship wrote the cache entry (#1582)", nil, func(store *manifestcache.Store) []string {
			entries, err := filepath.Glob(filepath.Join(store.Dir(), "*.json"))
			if err != nil || len(entries) != 1 {
				t.Fatalf("glob: %v %v", entries, err)
			}
			return []string{cacheEntryRemoval(entries[0]), "exclude_patterns", "new dataset"}
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}
			p := watchPathParams(t, store)
			read := s3Fails(c.read)
			if c.cache {
				m := cachedManifest("v2")
				m.Version, m.DatasetID, m.VersionOrdinal = "2.3", "ds", 2
				if err := store.Save(cacheKeyFor(p), m, "test"); err != nil {
					t.Fatalf("seed Save: %v", err)
				}
				rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion+1)
				read = accessDenied()
			}
			got := resolvePreviousManifest(p, read)
			if got.err == nil {
				t.Fatalf("no error (note %q): the cycle must be refused", got.note)
			}
			msg := got.err.Error()
			t.Log(msg)
			if strings.Contains(msg, bareForceSync) {
				t.Errorf("the refusal still names a bare sync --force, which ignores the watch path's excludes")
			}
			for _, w := range c.want(store) {
				if !strings.Contains(msg, w) {
					t.Errorf("the refusal doesn't say %q", w)
				}
			}
		})
	}
}

// TestFleetForceSyncCommand pins the command line #1784's refusals name: it
// writes to the prefix the cycle writes to, from the source the cycle backs
// up, with what the cycle stores it with, each value one word of the
// platform's shell (#2046): quoted only when it needs it.
func TestFleetForceSyncCommand(t *testing.T) {
	base := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/share/data", writerID: "w1"}
	for _, c := range []struct {
		name string
		set  func(p *syncRunParams)
		want string
	}{
		{"a config-url writer at the bucket root", func(*syncRunParams) {},
			"cargoship sync --force /share/data s3://b --writer-id w1"},
		{"a writer under a base", func(p *syncRunParams) { p.prefix = "fleet/nas/writers/w1" },
			"cargoship sync --force /share/data s3://b/fleet/nas --writer-id w1"},
		{"a prefix that isn't a writer's", func(p *syncRunParams) { p.prefix = "fleet/nas/w1" },
			"cargoship sync --force /share/data s3://b/fleet/nas/w1"},
		{"a quote in a path or pattern", func(p *syncRunParams) {
			p.sourcePath, p.excludePatterns = "/share/it's here", []string{"", "it's"}
		}, onPlatform(`cargoship sync --force '/share/it'\''s here' s3://b --writer-id w1 --exclude 'it'\''s'`,
			`cargoship sync --force '/share/it''s here' s3://b --writer-id w1 --exclude 'it''s'`)},
		// #2046: what each shell acts on is quoted for it.
		{"a value either shell acts on", func(p *syncRunParams) {
			p.sourcePath, p.excludePatterns, p.projectID = "/share/100% ^&", []string{"$HOME", "-x"}, "café"
		}, onPlatform(`cargoship sync --force '/share/100% ^&' s3://b --writer-id w1 --exclude '$HOME' --exclude -x `+
			`--project 'café'`, `cargoship sync --force '/share/100% ^&' s3://b --writer-id w1 --exclude '$HOME' `+
			`--exclude -x --project 'café'`)},
		{"a followed watch path link", func(p *syncRunParams) { p.sourcePath, p.sourceLink = "/share/run-43", "/share/latest" },
			"cargoship sync --force /share/latest s3://b --writer-id w1"},
		{"the cycle's other settings", func(p *syncRunParams) {
			p.tagChunks, p.trackDeletes, p.allowEmptySource, p.maxDeletePercent, p.projectID = true, true, true, 80, "w1"
		}, "cargoship sync --force /share/data s3://b --writer-id w1 --tag-chunks --track-deletes --allow-empty-source " +
			"--max-delete-percent 80 --project w1"},
		{"the default deletion cap", func(p *syncRunParams) { p.maxDeletePercent = manifest.DefaultMaxDeletePercent },
			"cargoship sync --force /share/data s3://b --writer-id w1"},
		// #1828 review: the chunk-shaping flags ghostship run was started
		// with, at its values, so the version is packed as the cycle's are.
		{"ghostship run's chunk-shaping flags", func(p *syncRunParams) {
			p.compressionLevel, p.shardCount, p.shardStrategy = 19, 4, "hash"
			p.chunkFlags = []string{"--compression-level", "--shard-count", "--shard-strategy"}
		}, "cargoship sync --force /share/data s3://b --writer-id w1 --compression-level 19 --shard-count 4 " +
			"--shard-strategy hash"},
		{"one set, at its default value", func(p *syncRunParams) {
			p.shardCount, p.shardStrategy, p.chunkFlags = 10, "round-robin", []string{"--shard-count"}
		}, "cargoship sync --force /share/data s3://b --writer-id w1 --shard-count 10"},
		{"none set: ghostship run's defaults are sync's", func(p *syncRunParams) {
			p.shardCount, p.shardStrategy = 10, "round-robin"
		}, "cargoship sync --force /share/data s3://b --writer-id w1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := base
			c.set(&p)
			if got := fleetForceSyncCommand(p); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// TestValidateExcludes pins `sync --exclude`'s check (#1784): a pattern
// filepath.Match can't parse matches nothing, so it is a usage error.
func TestValidateExcludes(t *testing.T) {
	if err := validateExcludes([]string{"*.tmp", "#recycle", "build/cache", "[a-c]?", ""}); err != nil {
		t.Errorf("valid patterns refused: %v", err)
	}
	err := validateExcludes([]string{"*.tmp", "[unclosed"})
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), `--exclude "[unclosed"`) {
		t.Errorf("got %v, want a usage error naming the pattern", err)
	}
}
