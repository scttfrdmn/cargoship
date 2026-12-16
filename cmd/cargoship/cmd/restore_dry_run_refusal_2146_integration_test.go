//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreCmd_DryRunSaysWhatTheRestoreWouldRefuse pins #2146 through
// restore's RunE. A dry run writes nothing at the destination (#2112), so
// it made none of the checks #2128 makes before any retrieval, and said
// only that it hadn't (dryRunUnchecked): a restore into a directory that
// holds one of its files, under the default policy, listed its chunks and
// costs, and the restore was refused. It now says what it can decide
// without writing there: a refusal made whatever the destination's probes
// answer, on stderr as "Would refuse" and in --json as would_refuse; and
// one made for some answers, on stderr as "May refuse", with the answers,
// and in --json as may_refuse (#2146 review, N1). A destination the
// restore can't create is refused for the restore's reason (I1): the dry
// run said nothing, and the restore was refused. One in a directory that
// can't be written to is one it may refuse, as access(2), which the dry
// run reads it with, can be stricter than mkdir (the #2448 review, round
// 2, R1). It still requests no retrieval, and writes nothing.
//
// Round 3: on Linux, where the check is mkdir's own (faccessat2), that is
// one it would refuse (N1b). Where it isn't, files that collide on any
// destination are the reason a refusal whatever gives (N1c), and names
// that differ only in case are one it may refuse too, if the restore can
// create the destination (N1a): may_refuse lists each, in order.
func TestRestoreCmd_DryRunSaysWhatTheRestoreWouldRefuse(t *testing.T) {
	const there = "a file already there"
	const unmakeable = "if no ACL or privilege lets the restore create the destination there: " +
		"create destination directory: mkdir {dest}: permission denied"
	const caseCollision = "if the destination ignores case: 1 output path collision(s), so a file would be silently lost"
	const flattenCollision = "1 output path collision(s), so a file would be silently lost (restore them to separate " +
		"directories or without --flatten): /src/a/x.txt and /src/b/x.txt both restore to x.txt"
	for _, tc := range []struct {
		name    string
		files   []string
		there   bool // /src/x.txt's file is at the destination
		missing bool // the destination isn't there
		locked  bool // nor may it be created: its parent can't be written to
		flags   []string
		would   string   // {dest} is the destination
		may     []string // each condition and reason, in order
	}{
		{name: "a file already there, under the default policy", files: []string{"/src/x.txt"}, there: true,
			would: "1 file(s) already exist at the destination and would be replaced (x.txt); re-run with --overwrite " +
				"to replace them or --skip-existing to keep them"},
		{name: "a file already there, under --overwrite", files: []string{"/src/x.txt"}, there: true,
			flags: []string{"--overwrite"}},
		{name: "a file already there, under --skip-existing", files: []string{"/src/x.txt"}, there: true,
			flags: []string{"--skip-existing"}},
		{name: "two files at one path under --flatten", files: []string{"/src/a/x.txt", "/src/b/x.txt"}, missing: true,
			flags: []string{"--flatten"}, would: flattenCollision},
		{name: "names that differ only in case", files: []string{"/src/x.txt", "/src/X.txt"},
			may: []string{caseCollision}},
		{name: "a destination that can't be created", files: []string{"/src/x.txt"}, missing: true, locked: true,
			may: []string{unmakeable}},
		{name: "names that differ only in case, in a destination that can't be created",
			files: []string{"/src/x.txt", "/src/X.txt"}, missing: true, locked: true,
			may: []string{unmakeable, caseCollision}},
		{name: "two files at one path under --flatten, in a destination that can't be created",
			files: []string{"/src/a/x.txt", "/src/b/x.txt"}, missing: true, locked: true, flags: []string{"--flatten"},
			would: flattenCollision},
		{name: "nothing to refuse", files: []string{"/src/x.txt", "/src/d/y.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.locked && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("a directory's mode keeps neither root nor Windows from creating one in it")
			}
			if tc.locked && mkdirCheckIsDefinite2146(t, t.TempDir()) {
				// N1b: mkdir's own check, which refuses the restore first.
				_, reason, _ := strings.Cut(unmakeable, ": ")
				tc.would, tc.may = reason, nil
			}
			s3URL := seedFrozenFilesIn(t, s3types.StorageClassGlacier, tc.files...)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
			top := t.TempDir()
			dest := filepath.Join(top, "out")
			if tc.locked {
				locked := filepath.Join(top, "locked")
				require.NoError(t, os.Mkdir(locked, 0o500))
				t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
				dest = filepath.Join(locked, "out")
			}
			would := strings.ReplaceAll(tc.would, "{dest}", dest)
			var may []string
			for _, m := range tc.may {
				may = append(may, strings.ReplaceAll(m, "{dest}", dest))
			}
			if !tc.missing {
				require.NoError(t, os.Mkdir(dest, 0o700))
			}
			if tc.there {
				require.NoError(t, os.WriteFile(filepath.Join(dest, "x.txt"), []byte(there), 0o600))
			}
			before := listing2146(t, top)
			args := append([]string{s3URL, dest, "--region", testRegion, "--all", "--dry-run"}, tc.flags...)

			out, err := runOut(t, NewRestoreCmd(), args...)
			require.NoError(t, err, out)
			assert.Contains(t, out, dryRunUnchecked, "what it didn't check")
			if tc.would != "" {
				assert.Contains(t, out, "⚠️  Would refuse: "+would+"\n")
			} else {
				assert.NotContains(t, out, "Would refuse")
			}
			lead := "⚠️  May refuse, "
			for _, m := range may {
				assert.Contains(t, out, lead+m)
				lead = "⚠️  Otherwise, may refuse, "
			}
			if len(may) == 0 {
				assert.NotContains(t, out, "May refuse")
			}
			assert.Equal(t, max(len(may)-1, 0), strings.Count(out, "Otherwise, may refuse"), out)

			out, err = runOut(t, NewRestoreCmd(), append(args, "--json")...)
			require.NoError(t, err, out)
			got := dryRunJSON2146(t, out)
			if tc.would != "" {
				assert.Equal(t, would, got["would_refuse"], out)
			} else {
				assert.NotContains(t, got, "would_refuse", "one it may refuse isn't one it would: %s", out)
			}
			if len(may) > 0 {
				entries, _ := got["may_refuse"].([]any)
				require.Len(t, entries, len(may), out)
				for i, m := range may {
					cond, reason, _ := strings.Cut(strings.TrimPrefix(m, "if "), ": ")
					entry, _ := entries[i].(map[string]any)
					assert.Equal(t, cond, entry["if"], out)
					assert.Contains(t, entry["reason"], reason, out)
				}
			} else {
				assert.NotContains(t, got, "may_refuse", out)
			}

			assert.Zero(t, proxy.restores.Load(), "a dry run requests no retrieval")
			assert.Equal(t, before, listing2146(t, top), "a dry run writes nothing at the destination, nor makes it")
		})
	}
}

// listing2146 is every path under dir, and each regular file's contents.
func listing2146(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		got[rel] = ""
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			got[rel] = string(b)
		}
		return nil
	}))
	return got
}

// dryRunJSON2146 is the --json dry run's object in out, the one line of it
// that is JSON.
func dryRunJSON2146(t *testing.T, out string) map[string]any {
	t.Helper()
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "{") {
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &got), line)
			require.Equal(t, true, got["dry_run"], line)
			return got
		}
	}
	require.Failf(t, "no JSON object", "%s", out)
	return nil
}
