package cmd

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

func init() { testutil.ServeShellWords() }

// trickyDir is a new directory whose name holds what a shell acts on:
// spaces, an apostrophe, a typographic one, %, ^, &, brackets and
// non-ASCII. Windows allows each of them in a file name.
func trickyDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "it's 100% ^&’ [1] café")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// readsBack checks that each `cargoship …` command msg names, pasted into
// each shell a user of this platform runs, gets the arguments want gives
// for it, in order.
func readsBack(t *testing.T, msg string, want [][]string) {
	t.Helper()
	cmds := testutil.Backticked(msg, "cargoship ")
	if len(cmds) != len(want) {
		t.Fatalf("%d commands, not %d, in %s", len(cmds), len(want), msg)
	}
	for _, sh := range testutil.Shells(t) {
		for i, c := range cmds {
			if got := testutil.ShellWords(t, sh, strings.TrimPrefix(c, "cargoship ")); !slices.Equal(got, want[i]) {
				t.Errorf("%s reads `%s` as %q, not %q", filepath.Base(sh), c, got, want[i])
			}
		}
	}
}

// TestRemedies_ReadBackThroughTheShell_2046 pins #2046: each command a
// refusal or an interrupted run names, pasted into each shell a user of
// this platform runs (sh, bash and zsh on Unix, PowerShell on Windows),
// gets the values it names as one argument each, as they are. Before, the
// ghostship remedies (#1784, #1854) quoted for a POSIX shell alone, which
// PowerShell, Windows' default shell, reads as other words for a value with
// an apostrophe in it, and the others quoted nothing, so any shell split a
// path, a prefix or an upload ID with a space in it.
func TestRemedies_ReadBackThroughTheShell_2046(t *testing.T) {
	const id = "it's 100% ^&"
	interrupted := &InterruptedError{Signal: os.Interrupt, UploadID: id}
	src := trickyDir(t)
	tests := []struct {
		name string
		msg  func() string
		want [][]string
	}{
		{"an interrupted resume (#1628)", (&resumeInterruptedError{InterruptedError: interrupted}).Error, [][]string{{"resume", id}}},
		{"an interrupted resume given trust (#2620 review)", (&resumeInterruptedError{InterruptedError: interrupted,
			flags: resumeTrustFlags("p", true, []string{"arn:aws:kms:us-east-1:1:key/it's"})}).Error,
			[][]string{{"resume", id, "--trust-plaintext-manifest", "--trust-manifest-key", "arn:aws:kms:us-east-1:1:key/it's"}}},
		{"an interrupted sync", (&syncInterruptedError{InterruptedError: interrupted, saved: true, partial: true,
			started: true}).Error, [][]string{{"resume", id}, {"delete"}}},
		// #2627: one that stored nothing names the resume and the state's removal.
		{"an interrupted sync that stored nothing", (&syncInterruptedError{InterruptedError: interrupted, saved: true,
			partial: true}).Error, [][]string{{"resume", id}, {"resume", "clean", id}}},
		{"a create upload of an --encrypt-manifest upload", func() string {
			was := &resume.UploadState{UploadID: id, Bucket: "b", Prefix: "my data/it’s", KMSKeyID: "alias/it's",
				EncryptManifest: true}
			return supersedeEncryption(was, was.KMSKeyID, encryptionFlags{}, resumeByCreate, src, false).Error()
		}, [][]string{{"upload", src, "s3://b/my data/it’s", "--kms-key-id", "alias/it's", "--encrypt-manifest"}}},
		{"a ghostship cycle's sync --force (#1784)", func() string {
			p := syncRunParams{bucket: "fleet-bucket", prefix: pipeline.WriterPrefix("base/my data", "lab-nas-1"),
				sourcePath: src, writerID: "lab-nas-1", excludePatterns: []string{"it's *.tmp", "100%/^&’"},
				enc: syncEncryption{kmsKeyID: "alias/it's", encryptManifest: true}, region: "us-west-2",
				storageClass: "GLACIER_IR", projectID: "it's mine"}
			return "`" + fleetForceSyncCommand(p) + "`"
		}, [][]string{{"sync", "--force", src, "s3://fleet-bucket/base/my data", "--writer-id", "lab-nas-1",
			"--exclude", "it's *.tmp", "--exclude", "100%/^&’", "--kms-key-id", "alias/it's", "--encrypt-manifest",
			"--region", "us-west-2", "--storage-class", "GLACIER_IR", "--project", "it's mine"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			readsBack(t, tt.msg(), tt.want)
		})
	}
}

// TestRemoveCacheEntry_RemovesTheEntryThroughTheShell_2046 pins #2046 for
// the removal of a write-only writer's manifest cache entry (#2027, #1784,
// #1854): the command for a host that runs the agent without compose,
// pasted into each shell a user of this platform runs, removes the entry,
// in a cache directory whose path holds what a shell acts on. On Windows it
// is PowerShell's Remove-Item -LiteralPath. Before, it was rm with POSIX
// quoting on every platform, which PowerShell, whose rm is Remove-Item
// -Path, read as other words, or as a wildcard for a path with brackets.
func TestRemoveCacheEntry_RemovesTheEntryThroughTheShell_2046(t *testing.T) {
	removal := "rm "
	if runtime.GOOS == "windows" {
		removal = "Remove-Item "
	}
	store, err := manifestcache.NewStore(trickyDir(t))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	p := cacheTestParams(t, store)
	entry := store.EntryPath(cacheKeyFor(p))
	for name, way := range map[string]func() string{
		"removeCacheEntry":   func() string { return removeCacheEntry(p) },
		"fleetChunkFlagsWay": func() string { return fleetChunkFlagsWay(p, deltaSourceCache) },
	} {
		t.Run(name, func(t *testing.T) {
			msg := way()
			cmds := testutil.Backticked(msg, removal)
			if len(cmds) != 1 {
				t.Fatalf("%d commands that start %q, not 1, in %s", len(cmds), removal, msg)
			}
			for _, sh := range testutil.Shells(t) {
				if err := os.WriteFile(entry, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				testutil.RunShell(t, sh, cmds[0])
				if _, err := os.Stat(entry); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s ran `%s`, and the entry is still there (%v)", filepath.Base(sh), cmds[0], err)
				}
			}
		})
	}
}
