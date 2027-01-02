package cmd

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// escaped3079 is what the refusal says of a key it shows escaped: why no
// command names it.
const escaped3079 = "shown escaped: it holds a character a terminal acts on, or bytes that aren't UTF-8, so no " +
	"command here can name it"

// forged3079 is a key a manifest may name, with a newline in it, whose
// second line spells a command that names uploads/uploads/A/'s own chunk.
const forged3079 = "uploads/A/shard-0/chunk-1.tar.zst\n  aws s3api head-object --bucket b --key " +
	"uploads/uploads/A/shard-0/chunk-0.tar.zst"

// requireNoCommandFor3079 fails unless msg names key, which can't be shown on
// one line as it is, escaped, with why no command names it, and gives no
// command built from it: one built from it, then escaped, names another key
// (the #3079 review, round 3, 2 and 3).
func requireNoCommandFor3079(t *testing.T, msg, key string) {
	t.Helper()
	assert.Contains(t, msg, termsafe.Line(key), "shown escaped")
	assert.Contains(t, msg, escaped3079, "with why no command names it")
	for _, q := range []string{shellarg.Quote(key), shellarg.Quote("s3://b/" + key),
		shellarg.Quote(strings.TrimSuffix("s3://b/"+key, "/"))} {
		assert.NotContains(t, msg, termsafe.Line(q), "no command built from it, then escaped")
		assert.NotContains(t, msg, q, "nor as it is")
	}
	for _, line := range strings.Split(msg, "\n") {
		assert.False(t, strings.HasPrefix(line, "  aws ") && strings.Contains(line, termsafe.Line(key)),
			"no command line names it: %q", line)
	}
	assert.NotContains(t, msg, "\n  aws s3api head-object --bucket b --key uploads/uploads/A/", "no line of its own")
	assert.NotContains(t, msg, "\x1b")
}

// TestBalanceRefusal_AManifestKeyThatWouldBreakItsLine pins the #3079 review,
// round 3, 2: a command was built from a key a manifest names, quoted, and
// then escaped (termsafe.Line), so a key with a newline in it was given a
// command that named another key, with a literal \n in it: the late check's
// head-object, both commands for the manifest, and the checks of a vacated
// chunk left in place. Each such key is shown escaped, with no command.
func TestBalanceRefusal_AManifestKeyThatWouldBreakItsLine(t *testing.T) {
	own := []string{"uploads/uploads/A/"}
	const manifestKey = "uploads/uploads/A/manifest.json.gz"
	for _, tc := range []struct {
		name string
		key  string
		out  func() string
	}{
		{"a chunk it found", forged3079, func() string { // #3168: the late check went with the reads at a prior key
			return balanceForeignRefusal("b", "A", own[0], manifestKey, []balanceForeignKey{{key: forged3079}}).Error()
		}},
		{"the manifest", manifestKey + "\n  x", func() string {
			return balanceForeignRefusal("b", "A", own[0], manifestKey+"\n  x",
				[]balanceForeignKey{{key: "uploads/B/shard-0/chunk-0.tar.zst"}}).Error()
		}},
		{"a vacated chunk left unlooked", forged3079, func() string {
			var w bytes.Buffer
			printKeptUnlooked(&w, "b", own, []string{forged3079}, errors.New("AccessDenied"))
			return w.String()
		}},
		{"a vacated chunk left outside", forged3079, func() string {
			var w bytes.Buffer
			printKeptOutside(&w, "b", own, []string{forged3079})
			return w.String()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.out()
			t.Log(msg)
			requireNoCommandFor3079(t, msg, tc.key)
		})
	}

	t.Run("a command for one that shows as it is", func(t *testing.T) {
		var w bytes.Buffer
		const k = "uploads/A/shard-0/chunk-2.tar.zst"
		printKeptOutside(&w, "b", own, []string{forged3079, k})
		assert.Contains(t, w.String(), "aws s3api head-object --bucket b --key "+k+" shows when it was written",
			"the command is given for one that shows as it is")
	})
}

// TestBalanceRefusal_ANestedRootThatWouldBreakItsLine pins the #3079 review,
// round 3, 3: an upload root a listing gave, with an escape in it, was
// printed as it is, in the list of nested roots and what each holds, in the
// checks of each root, and in what to allow s3:ListBucket on, and a command
// was built from it. Each is shown escaped, with no command.
func TestBalanceRefusal_ANestedRootThatWouldBreakItsLine(t *testing.T) {
	own := []string{"uploads/uploads/A/"}
	const nested = "uploads/uploads/A/uploads/B\x1b[2J/"
	const outer = "uploads/B\x1b[2J/"
	for _, tc := range []struct {
		name, root string
		out        func() string
	}{
		{"a nested root a vacated chunk is in", nested, func() string {
			var w bytes.Buffer
			touched := nestedTouched{roots: []nestedTouch{{root: nested,
				nestedRoot: nestedRoot{objects: []string{nested + "manifest.json.gz"}}}}, keys: 1}
			printKeptNested(&w, "b", []string{nested + "shard-0/chunk-0.tar.zst"}, touched)
			return w.String()
		}},
		{"the root of a vacated chunk left outside", outer, func() string {
			var w bytes.Buffer
			printKeptOutside(&w, "b", own, []string{outer + "shard-0/chunk-0.tar.zst"})
			return w.String()
		}},
		{"a root the refusal names", outer, func() string {
			return balanceForeignRefusal("b", "A", own[0], own[0]+"manifest.json.gz",
				[]balanceForeignKey{{key: outer + "shard-0/chunk-0.tar.zst"}}).Error()
		}},
		{"a root to allow s3:ListBucket on", outer, func() string {
			return balanceUnlisted("b", "A", []string{own[0], outer}, errors.New("AccessDenied")).Error()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.out()
			t.Log(msg)
			assert.NotContains(t, msg, "\x1b", "no escape as it is")
			assert.Contains(t, msg, termsafe.Line(tc.root), "shown escaped")
			for _, line := range strings.Split(msg, "\n") {
				if strings.Contains(line, termsafe.Line(tc.root)) {
					assert.False(t, strings.HasPrefix(line, "  aws ") || strings.HasPrefix(line, "  cargoship "),
						"no command names it: %q", line)
				}
			}
		})
	}
}

// TestNestedTouched_APipedPlanIsData pins the #3079 review, round 4: list
// escaped every root, so delete's and dataset prune's plan of what
// --allow-nested-uploads takes, which they write to stdout, escaped a tab or
// a newline piped too, where stdout is data (#2879). Each root is written as
// termsafe.LineFor writes it to the writer: as it is, piped, and escaped, on
// one line, to a terminal. So is the list of what was taken (printDeleted),
// which wrote each root raw.
func TestNestedTouched_APipedPlanIsData(t *testing.T) {
	const root = "p/uploads/A/uploads/B\t\n   - s3://b/p/uploads/A/uploads/C/"
	touched := nestedTouched{roots: []nestedTouch{{root: root,
		nestedRoot: nestedRoot{objects: []string{root + "manifest.json.gz"}}}}, keys: 1}
	for _, tc := range []struct {
		name  string
		print func(w io.Writer)
	}{
		{"the plan", func(w io.Writer) { touched.printTaken(w, "b", "   ") }},
		{"what was taken", func(w io.Writer) { touched.printDeleted(w, "b", "   ") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var piped bytes.Buffer
			tc.print(&piped)
			assert.Contains(t, piped.String(), "s3://b/"+root, "piped, the root is written as it is")

			var shown bytes.Buffer
			term := termsafe.Writer(&shown)
			tc.print(term)
			require.NoError(t, termsafe.Flush(term))
			assert.Contains(t, shown.String(), "s3://b/"+termsafe.Line(root), "to a terminal, escaped")
			assert.NotContains(t, shown.String(), "\t")
			assert.NotContains(t, shown.String(), "\n   - s3://b/p/uploads/A/uploads/C/", "no line of its own")
		})
	}
}

// TestNestedTouched_ARefusalHintNamesNoUnsafeKey pins the #3079 review, round
// 4, 1: the hints of a refusal over a nested root, that a file there may be
// the command's own, named the file, and gave the head-object that checks
// it, built from its key as it is, so a key with a newline wrote a line of
// its own, which could be a command naming another key. One that can't be
// shown on one line as it is is shown escaped, with why no command names it,
// and no command.
func TestNestedTouched_ARefusalHintNamesNoUnsafeKey(t *testing.T) {
	const root = "p/uploads/A/uploads/B/"
	const file = root + "files/x\n  aws s3api head-object --bucket b --key p/uploads/A/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name  string
		r     nestedRoot
		named func(string) bool
	}{
		{"a file no manifest names", nestedRoot{unnamed: file}, nil},
		{"a file its manifest names", nestedRoot{namedFile: file}, func(string) bool { return false }},
		{"an object its manifest names", nestedRoot{objects: []string{file}}, func(k string) bool { return k == file }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			touched := nestedTouched{roots: []nestedTouch{{root: root, nestedRoot: tc.r}}, keys: 1}
			err := touched.refusal("b", "refusing to delete upload A", "upload A's", tc.named)
			require.Error(t, err)
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, "s3://b/"+termsafe.Line(file), "shown escaped")
			assert.Contains(t, msg, escaped3079, "with why no command names it")
			assert.NotContains(t, msg, "\n  aws s3api head-object --bucket b --key p/uploads/A/shard-0/", "no line of its own")
			assert.NotContains(t, msg, shellarg.Quote(file), "no command built from it")
			assert.NotContains(t, msg, termsafe.Line(shellarg.Quote(file)), "nor from it escaped")
		})
	}
}

// TestBalanceRefusal_ARelocatedPrefixThatWouldBreakItsLine pins the #3079
// review, round 4, 3: the refusal of a balance of a copied or moved upload
// named the bucket and prefix its manifest records, as they are, so a
// manifest's prefix with a newline wrote a line of its own. Both are shown
// escaped, on one line.
func TestBalanceRefusal_ARelocatedPrefixThatWouldBreakItsLine(t *testing.T) {
	const forged = "q\n  aws s3 rm --recursive s3://b/p/uploads/A/"
	for _, m := range []*manifest.Manifest{
		{UploadID: "A", Prefix: forged, Bucket: "b"},
		{UploadID: "A", Prefix: "p", Bucket: "c\n  aws s3 rm --recursive s3://b/p/uploads/A/"},
	} {
		err := refuseRelocatedRebalance(m, "b", "p")
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		assert.NotContains(t, msg, "\n", "on one line")
		assert.Contains(t, msg, "would modify the upload at s3://"+termsafe.Line(recordedBucketOf(m, "b"))+"/"+
			termsafe.Line(m.Prefix))
	}
}

// TestBalance_AChunkDeleteWarningThatWouldBreakItsLine pins the #3079
// review, round 4, 4: a vacated chunk whose delete failed was warned of with
// its key as it is, so a key with a newline wrote a line of its own, as
// another warning. It is shown escaped, on the warning's one line.
func TestBalance_AChunkDeleteWarningThatWouldBreakItsLine(t *testing.T) {
	const key = "p/uploads/A/shard-0/chunk-1.tar.zst\nWarning: left s3://b/p/uploads/A/shard-0/chunk-0.tar.zst"
	var w bytes.Buffer
	failed := warnChunkDeletes(&w, []error{&pipeline.ChunkDeleteError{Key: key, Err: errors.New("AccessDenied")}})
	assert.Equal(t, map[string]bool{key: true}, failed, "the chunk it left, by its key")
	t.Log(w.String())
	assert.Equal(t, 1, strings.Count(w.String(), "\n"), "one line")
	assert.Contains(t, w.String(), termsafe.Line(key), "shown escaped")
	assert.Contains(t, w.String(), "AccessDenied (left in place; nothing references it)")
}
