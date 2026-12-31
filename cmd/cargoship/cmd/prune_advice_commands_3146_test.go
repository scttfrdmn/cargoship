package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// shellLogic is what a command a prune message prints mustn't hold: each is
// a POSIX construct that PowerShell reads otherwise, or not at all, and a
// command made of one runs more than it names.
var shellLogic = []string{"$", "`", "&&", "||", "|", ";", "[ ", " ]", ">", "<"}

// plainCommandsReadBack checks that msg's backticked commands are want,
// each one plain command, a program and its arguments, with no shell logic,
// and that each, pasted into each shell a user of this platform runs (sh,
// bash and zsh on Unix, PowerShell on Windows), gets the arguments want
// gives for it, as they are.
func plainCommandsReadBack(t *testing.T, msg string, want [][]string) {
	t.Helper()
	cmds := testutil.Backticked(msg, "")
	if len(cmds) != len(want) {
		t.Fatalf("%d commands, not %d, in %s", len(cmds), len(want), msg)
	}
	rests := make([]string, len(cmds))
	for i, c := range cmds {
		// Checked before any shell reads it: a command substitution would
		// run the program it names.
		for _, l := range shellLogic {
			if strings.Contains(c, l) {
				t.Fatalf("`%s` holds %q, shell logic, in %s", c, l, msg)
			}
		}
		prog, rest, _ := strings.Cut(c, " ")
		if prog != want[i][0] {
			t.Fatalf("`%s` runs %q, not %q", c, prog, want[i][0])
		}
		rests[i] = rest
	}
	for _, sh := range testutil.Shells(t) {
		for i, got := range testutil.ShellWordsEach(t, sh, rests) {
			if !slices.Equal(got, want[i][1:]) {
				t.Errorf("%s reads `%s` as %q, not %q", filepath.Base(sh), cmds[i], got, want[i][1:])
			}
		}
	}
}

// TestPruneAdvice_CommandsArePlainAndReadBack_3146 pins the #3146 review,
// round 4. The command a prune's error gave to delete its own backup, which
// a lost attempt of its copy may store after the error, was a POSIX test,
// `[ "$(aws s3api head-object … --query 'Metadata."cargoship-compaction-run"'
// …)" = RUN ] && …`, quoted for PowerShell on Windows (#2046). And --query is
// case-sensitive, so against a store that sends the metadata as
// X-Amz-Meta-Cargoship-Compaction-Run, as stores that answer 501 do, it
// printed None and deleted nothing. compactionCheck printed the bucket and
// key unquoted, and a pipe to shasum, which isn't on Windows. Each command
// is now one plain one, quoted for the platform's shell, and the comparison
// is said in words.
func TestPruneAdvice_CommandsArePlainAndReadBack_3146(t *testing.T) {
	const bucket, run = "bk", "RUN0123456789"
	key := "my data/it's 100%/uploads/u2/manifest.json.gz"
	bakKey := key + preCompactBackupSuffix
	body := []byte("cargoship-test 3146 compaction")
	etagged := &manifest.SentObject{Bucket: bucket, Key: key, Body: body, ETag: `"0123abcd"`}
	plain := &manifest.SentObject{Bucket: bucket, Key: key, Body: body}
	hash := []string{"shasum", "-a", "256", compactionCheckFile("u2", run)}
	if runtime.GOOS == "windows" {
		hash = []string{"Get-FileHash", "-Algorithm", "SHA256", compactionCheckFile("u2", run)}
	}
	backupCopy := unsupportedBackupCopy(bucket, bakKey, run, errors.New("cargoship-test 3146: 501")).Error()
	tests := []struct {
		name  string
		msg   string
		want  [][]string
		words []string // what the message says, as the commands no longer do
	}{
		{"a backup copy the store answered 501", backupCopy, [][]string{
			{"aws", "s3api", "head-object", "--bucket", bucket, "--key", bakKey},
			{"aws", "s3", "rm", "s3://" + bucket + "/" + bakKey},
		}, []string{compactionRunMetaKey + "=" + run, "in any letter case", "Otherwise leave it alone"}},
		{"a compaction's check by its ETag", compactionCheck(bucket, key, "u2", run, etagged), [][]string{
			{"aws", "s3api", "head-object", "--bucket", bucket, "--key", key},
		}, []string{`its ETag is "0123abcd"`}},
		{"a compaction's check by its SHA-256", compactionCheck(bucket, key, "u2", run, plain), [][]string{
			{"aws", "s3", "cp", "s3://" + bucket + "/" + key, compactionCheckFile("u2", run)},
			hash,
		}, []string{fmt.Sprintf("%x", sha256.Sum256(body)), "in any letter case"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, w := range tt.words {
				if !strings.Contains(tt.msg, w) {
					t.Errorf("%q isn't in %s", w, tt.msg)
				}
			}
			plainCommandsReadBack(t, tt.msg, tt.want)
		})
	}
}

// TestFileSHA256Command_ForEachPlatform_3146 pins the hash step of
// compactionCheck on both platforms: shasum on Unix, PowerShell's
// Get-FileHash on Windows, which has no shasum.
func TestFileSHA256Command_ForEachPlatform_3146(t *testing.T) {
	for goos, want := range map[string]string{
		"linux":   "shasum -a 256 'it'\\''s.gz'",
		"darwin":  "shasum -a 256 'it'\\''s.gz'",
		"windows": "Get-FileHash -Algorithm SHA256 'it''s.gz'",
	} {
		if got := fileSHA256CommandFor(goos, "it's.gz"); got != want {
			t.Errorf("%s: %s, not %s", goos, got, want)
		}
	}
}

// TestCompactionCheck_ADeniedDownloadHashesNoStaleFile_3146 pins the #3146
// review, round 5. compactionCheck's SHA-256 check downloaded the manifest
// to compaction-check.json.gz, one name for every check, and hashed that
// file. A download that failed (S3 refuses the GET, the key is gone, or the
// object is SSE-C) left in place a file an earlier check wrote, and a match
// with it had the user store the backup over another command's manifest.
// The file is now named per message, by the upload and this prune's run,
// and the advice says to stop when the download fails, and to compare only
// a file this download wrote.
//
// Here a file of that name is already there, holding the compaction's
// bytes, and the download is denied. The advice, followed as it is written,
// a step at a time, ends before the hash, so nothing matches.
func TestCompactionCheck_ADeniedDownloadHashesNoStaleFile_3146(t *testing.T) {
	const bucket, id, run = "bk", "20261231-0123456789abcdef", "RUN0123456789"
	key := "p/uploads/" + id + "/manifest.json.gz"
	body := []byte("cargoship-test 3146 compaction")
	sent := &manifest.SentObject{Bucket: bucket, Key: key, Body: body}
	fileOf := func(msg string) (file, download, hash string) {
		t.Helper()
		cmds := testutil.Backticked(msg, "")
		if len(cmds) != 2 {
			t.Fatalf("%d commands, not a download and a hash, in %s", len(cmds), msg)
		}
		words := strings.Fields(cmds[0])
		return words[len(words)-1], cmds[0], cmds[1]
	}
	msg := compactionCheck(bucket, key, id, run, sent)
	file, download, hash := fileOf(msg)
	if !strings.Contains(file, id) || !strings.Contains(file, run) {
		t.Errorf("the download writes %s, which names neither the upload %s nor the run %s", file, id, run)
	}
	if earlier, _, _ := fileOf(compactionCheck(bucket, key, id, "RUNEARLIER", sent)); earlier == file {
		t.Errorf("a check of another run downloads to the same file, %s", file)
	}

	// A file of that name, from an earlier check, holds the compaction.
	stale := filepath.Join(t.TempDir(), file)
	if err := os.WriteFile(stale, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// The download is denied. Whether the hash runs then is what the advice
	// says between the two.
	between := msg[strings.Index(msg, download)+len(download) : strings.Index(msg, hash)]
	if !strings.Contains(between, "If the download fails, stop") {
		b, err := os.ReadFile(stale)
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(b); strings.Contains(msg, hex.EncodeToString(sum[:])) {
			t.Errorf("the download was denied, and the advice still hashes %s, a file it didn't write, whose "+
				"SHA-256 matches the compaction's: %s", file, msg)
		}
	}
	if !strings.Contains(msg, "compare only a file this download wrote") {
		t.Errorf("the advice doesn't say to compare only a file this download wrote: %s", msg)
	}
}
