package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonCanonicalPrefixes are destination prefixes, as typed after s3://b/,
// that aren't their canonical spelling, each with that spelling (#3167): an
// empty segment, a leading "/", a "." or ".." segment, and a trailing "/"
// beyond the one a URL of a directory takes.
var nonCanonicalPrefixes = []struct{ typed, canonical string }{
	{"x//y", "x/y"},
	{"/p", "p"},
	{"//p", "p"},
	{"/x/y/", "x/y"},
	{"x/./y", "x/y"},
	{"./p", "p"},
	{"p/.", "p"},
	{"x/../y", "y"},
	{"x/y/../z", "x/z"},
	{"p//", "p"},
	{"x//y/", "x/y"},
}

// canonicalWriteCommand is a command that writes to a prefix of bucket b,
// given the prefix as typed; spell is how its refusal names the canonical
// spelling c.
type canonicalWriteCommand struct {
	name      string
	args      func(typed string) []string
	ghostship bool
	spell     func(c string) string
}

// canonicalWriteCommands are the commands that write under a prefix: of an
// upload, a sync, a fleet base, a migration, a balance of an upload and a
// prune (and compaction) of a dataset.
func canonicalWriteCommands(t *testing.T) []canonicalWriteCommand {
	t.Helper()
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n")
	src := t.TempDir()
	url := func(p string) string { return "s3://b/" + p }
	urlSpell := func(c string) string { return url(c) }
	const id = "20270101-0123456789abcdef"
	return []canonicalWriteCommand{
		{name: "upload", args: func(p string) []string { return []string{"upload", src, url(p)} }, spell: urlSpell},
		{name: "upload --resume", args: func(p string) []string { return []string{"upload", src, url(p), "--resume"} },
			spell: urlSpell},
		{name: "upload --writer-id", args: func(p string) []string {
			return []string{"upload", src, url(p), "--writer-id", "w1"}
		}, spell: urlSpell},
		{name: "sync", args: func(p string) []string { return []string{"sync", src, url(p)} }, spell: urlSpell},
		{name: "sync --writer-id", args: func(p string) []string {
			return []string{"sync", src, url(p), "--writer-id", "w1"}
		}, spell: urlSpell},
		{name: "create upload", args: func(p string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--prefix", p}
		}, spell: func(c string) string { return "--prefix " + c }},
		{name: "create upload --resume", args: func(p string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--prefix", p, "--resume", "--upload-id", "20261208-u"}
		}, spell: func(c string) string { return "--prefix " + c }},
		{name: "migrate", args: func(p string) []string { return []string{"migrate", "s3://b/archive.tar.zst", url(p)} },
			spell: urlSpell},
		{name: "ghostship init", ghostship: true, args: func(p string) []string {
			return []string{"init", url(p), "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")}
		}, spell: urlSpell},
		{name: "ghostship sign-config", ghostship: true, args: func(p string) []string {
			return []string{"sign-config", cfg, "--key", priv, "--config-url", url(p)}
		}, spell: urlSpell},
		{name: "ghostship run --config-url", ghostship: true, args: func(p string) []string {
			return []string{"run", "--config-url", url(p), "--public-key", pub, "--writer-id", "lab1", "--once", "--ignore-budget"}
		}, spell: urlSpell},
		{name: "ghostship run SOURCE_DIR S3_URL", ghostship: true, args: func(p string) []string {
			return []string{"run", src, url(p), "--writer-id", "lab1", "--once", "--ignore-budget"}
		}, spell: urlSpell},
		{name: "balance", args: func(p string) []string {
			return []string{"balance", url(strings.TrimSuffix(p, "/") + "/uploads/" + id), "--execute"}
		}, spell: func(c string) string { return url(c + "/uploads/" + id) }},
		{name: "dataset prune", args: func(p string) []string {
			return []string{"dataset", "prune", url(p), "--dataset-id", id, "--keep-last", "1"}
		}, spell: urlSpell},
	}
}

// TestWrite_RefusesANonCanonicalPrefix pins #3167 item 3. A prefix had up
// to six spellings: x//y and x/./y and x/../y were stored as typed, and
// s3://b//p, s3://b/p// and --prefix /p were trimmed to p without a word.
// Every command that writes under a prefix now refuses each spelling but
// the canonical one, exit 2, before any AWS call, and names the canonical
// spelling. The message is checked with the prefix as typed taken out, so
// a spelling that the typed one contains, as s3://b/p// contains s3://b/p,
// is found only where the refusal names it.
func TestWrite_RefusesANonCanonicalPrefix(t *testing.T) {
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	for _, c := range canonicalWriteCommands(t) {
		for _, p := range nonCanonicalPrefixes {
			t.Run(c.name+" "+p.typed, func(t *testing.T) {
				args := c.args(p.typed)
				var out string
				var err error
				if c.ghostship {
					t.Setenv("AWS_REGION", "us-east-1")
					t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
					out, err = runGhostship(t, args...)
				} else {
					out, err = runPrefixCommand(t, args)
				}
				require.Error(t, err, "%v accepted the prefix %q:\n%s", args, p.typed, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				msg := err.Error()
				for _, a := range args {
					if strings.Contains(a, p.typed) {
						msg = strings.ReplaceAll(msg, a, "")
					}
				}
				assert.Contains(t, msg, c.spell(p.canonical), "the refusal doesn't name the canonical spelling: %v", err)
			})
		}
	}
}

// TestWrite_RefusesAnEmptySegmentAtTheBucketRoot pins #3167 item 3 for the
// bucket root: s3://b// spelled s3://b with a leading slash, trimmed without
// a word. It is refused, naming s3://b.
func TestWrite_RefusesAnEmptySegmentAtTheBucketRoot(t *testing.T) {
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	src := t.TempDir()
	for name, args := range map[string][]string{
		"upload":        {"upload", src, "s3://b//"},
		"sync":          {"sync", src, "s3://b//"},
		"create upload": {"create", "upload", src, "--bucket", "b", "--prefix", "/"},
		"migrate":       {"migrate", "s3://b/archive.tar.zst", "s3://b//"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runPrefixCommand(t, args)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "(#3167)")
		})
	}
}

// TestCanonicalPrefixRefusal: the refusal names the rule and the canonical
// spelling; the canonical spelling, and it with one trailing "/", the
// bucket root's included, pass.
func TestCanonicalPrefixRefusal(t *testing.T) {
	spell := func(c string) string { return "s3://b/" + c }
	for _, p := range nonCanonicalPrefixes {
		err := canonicalPrefix("DESTINATION", "s3://b/"+p.typed, p.typed, spell)
		require.Error(t, err, p.typed)
		assert.Equal(t, ExitUsage, ExitCode(err), p.typed)
		assert.ErrorContains(t, err, "its canonical spelling is s3://b/"+p.canonical+" (#3167)", p.typed)
	}
	for _, p := range []string{"", "p", "p/", "x/y", "x/y/", "...", ".x", "x.", "x/..y", "x/y../z"} {
		assert.NoError(t, canonicalPrefix("DESTINATION", "s3://b/"+p, p, spell), p)
	}
}
