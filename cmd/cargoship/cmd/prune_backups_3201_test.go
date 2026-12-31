package cmd

import (
	"strings"
	"testing"
)

// headETagCommand3201 is the command readCheck gives to read the ETag of
// the object at key: it prints the ETag alone, as S3 gives it.
func headETagCommand3201(bucket, key string) []string {
	return []string{"aws", "s3api", "head-object", "--bucket", bucket, "--key", key, "--query", "ETag", "--output",
		"text"}
}

// comparedETag3201 returns the value msg says to compare the ETag that
// readCheck's command prints to.
func comparedETag3201(t *testing.T, msg string) string {
	t.Helper()
	const lead, end = "compare it to ", " (or to "
	at := strings.Index(msg, lead)
	if at < 0 {
		t.Fatalf("%q isn't in %s", lead, msg)
	}
	rest := msg[at+len(lead):]
	stop := strings.Index(rest, end)
	if stop < 0 {
		t.Fatalf("%q doesn't follow %q in %s", end, lead, msg)
	}
	return rest[:stop]
}

// TestReadCheck_ComparesTheETagAsTheCommandPrintsIt_3201 pins the #3201
// review, round 2, finding 1. The check that a version's manifest is still
// the object prune read named the ETag as prune read it, and gave `aws
// s3api head-object`, which prints JSON, where S3's ETag "abc" is
// "\"abc\"", and a store's listing may give the ETag without the quotes
// its HEAD gives. The two never matched, and the user, told the manifest
// changed, ran prune again, which said the same. The command prints the
// ETag alone (--query ETag --output text), as S3 gives it, in quotes, and
// the value to compare it to is in that form, whatever form prune read it
// in; and bare, for a store that gives it so.
func TestReadCheck_ComparesTheETagAsTheCommandPrintsIt_3201(t *testing.T) {
	const bucket = "bk"
	key := "my data/it's 100%/uploads/u2/manifest.json.gz"
	for _, tc := range []struct {
		name, read string // the ETag as prune read it
		printed    string // what the command prints for the object on S3
	}{
		{"quoted, as S3 gives it", `"0123abcd"`, `"0123abcd"`},
		{"unquoted, as a store's listing may give it", "0123abcd", `"0123abcd"`},
		{"with space about it", ` "0123abcd" `, `"0123abcd"`},
		{"of a multipart write", `"0123abcd-2"`, `"0123abcd-2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := readCheck(bucket, key, tc.read)
			for _, s := range []string{"read its ETag (`", "`), and compare it to "} {
				if !strings.Contains(msg, s) {
					t.Fatalf("%q isn't in %s", s, msg)
				}
			}
			plainCommandsReadBack(t, msg, [][]string{headETagCommand3201(bucket, key)})
			if got := comparedETag3201(t, msg); got != tc.printed {
				t.Errorf("the check compares the ETag to %s, which the command prints as %s: %s", got, tc.printed, msg)
			}
			bare := strings.Trim(tc.printed, `"`)
			if want := " (or to " + bare + ", on a store that gives ETags without quotes)"; !strings.HasSuffix(msg, want) {
				t.Errorf("%q doesn't end %s", want, msg)
			}
		})
	}
	for _, none := range []string{"", `""`, " "} {
		if got := readCheck(bucket, key, none); got != "" {
			t.Errorf("readCheck(%q) = %q, though S3 gave no ETag", none, got)
		}
	}
}
