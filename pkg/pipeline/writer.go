package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/user"
	"path"
	"strings"
)

// Writer isolation (#520): a per-agent writer id that scopes an upload's S3 keys
// under a writers/<id>/ segment so a fleet sharing one bucket/prefix never
// collides. Everything here is opt-in — an empty writer id yields the exact
// pre-#520 layout.
const (
	writerSegment        = "writers"
	maxWriterIDLen       = 63
	autoWriterIDSentinel = "auto"
	writerIDEnvVar       = "CARGOSHIP_WRITER_ID"
)

// WriterPrefix folds a per-writer isolation segment into an S3 key prefix (#520).
// With an empty writerID it returns base unchanged (the pre-#520 layout, byte for
// byte). Otherwise it returns base/writers/<writerID>, so an upload's objects live
// under a writer-scoped subtree. writerID is assumed already validated (see
// SanitizeWriterID/ResolveWriterID). Callers must apply this exactly once per code
// path — it does not detect an already-folded prefix.
func WriterPrefix(base, writerID string) string {
	if writerID == "" {
		return base
	}
	seg := path.Join(writerSegment, writerID)
	if base == "" {
		return seg
	}
	return path.Join(base, seg)
}

// SanitizeWriterID validates an operator-supplied writer id for use in an S3 key
// segment (#520). It rejects — rather than silently rewrites — a bad id, so it
// fails loudly instead of writing to an unexpected location. The returned value
// is safe to embed via WriterPrefix, in an IAM policy resource, and in an IAM
// user name.
//
// #1028: an id is 1 to maxWriterIDLen characters from [A-Za-z0-9._-], not all
// dots, and without "..". It used to be a deny-list (separators, "..",
// whitespace, control characters), which let "." through: path.Join folded it
// to the writers/ prefix itself, so the writer's policy granted every writer's
// prefix and a scuttle purge targeted every writer. "*" and "?" are IAM
// wildcards in a policy resource, and "${…}" an IAM policy variable.
func SanitizeWriterID(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("writer id is empty")
	}
	if len(id) > maxWriterIDLen {
		return "", fmt.Errorf("writer id %q too long (max %d chars)", id, maxWriterIDLen)
	}
	for _, r := range id {
		if !isWriterIDChar(r) {
			return "", fmt.Errorf("writer id %q may contain only A-Z, a-z, 0-9, '.', '_' and '-' (found %q)", id, r)
		}
	}
	if strings.Trim(id, ".") == "" {
		return "", fmt.Errorf("writer id %q must not be only dots: it would name the writers/ prefix itself", id)
	}
	if strings.Contains(id, "..") {
		return "", fmt.Errorf("writer id %q must not contain '..'", id)
	}
	if reservedWriterIDs[id] {
		return "", fmt.Errorf("writer id %q is reserved: it names a segment of a fleet's layout (fleet/<id>/ for configs, "+
			"writers/<id>/ for data), so its data prefix could hold other writers' configs (#1424)", id)
	}
	return id, nil
}

// reservedWriterIDs are the segment names of a fleet's layout (#1424):
// writers/ holds every writer's data, and fleet/ (pkg/fleet's control
// segment) every writer's signed config. A writer named after one has a data
// prefix, writers/fleet/ or writers/writers/, that a fleet whose base ends in
// writers puts other writers' control prefixes or data under.
var reservedWriterIDs = map[string]bool{"fleet": true, writerSegment: true}

// isWriterIDChar reports whether r is allowed in a writer id: ASCII letters,
// digits, '.', '_' and '-'.
func isWriterIDChar(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return r == '.' || r == '_' || r == '-'
}

// DeriveWriterID returns a stable, opaque per-machine writer id of the form
// w-<first8hex(sha256(hostname \x00 osuser))> (#520). It keeps the raw hostname out
// of the S3 key while staying deterministic for a given host+user, so a box that
// re-runs `--writer-id auto` reuses the same id. The result always passes
// SanitizeWriterID.
func DeriveWriterID() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown-host"
	}
	osuser := "unknown-user"
	if u, err := user.Current(); err == nil && u.Username != "" {
		osuser = u.Username
	} else if e := os.Getenv("USER"); e != "" {
		osuser = e
	}
	sum := sha256.Sum256([]byte(hostname + "\x00" + osuser))
	return "w-" + hex.EncodeToString(sum[:])[:8]
}

// ResolveWriterID resolves the effective writer id for an upload (#520): the
// --writer-id flag's value, flagVal, when the command line gives the flag
// (set), else the CARGOSHIP_WRITER_ID environment variable, else "" (legacy
// single-writer, no isolation segment). The sentinel "auto" (from either source)
// derives a stable opaque id via DeriveWriterID. Any explicit id is validated with
// SanitizeWriterID and a bad value is an error, never silently rewritten.
//
// #2890: a flag given as "" while the variable is set is an error naming
// both: the variable filled it in, so `upload --writer-id ""`, whose help
// says "empty = single-writer layout", stored under writers/<id>/ with no
// word. Taking the flag instead would turn `ghostship iam-policy
// --writer-id "$WID"`, with WID empty, from a policy over writers/<id>/ into
// one over the whole base, as silently. With the variable unset, a flag
// given as "" is "", as before. A flagVal that isn't "" is used whether or
// not set says so.
func ResolveWriterID(flagVal string, set bool) (string, error) {
	v := flagVal
	if v == "" {
		env := os.Getenv(writerIDEnvVar)
		if set && env != "" {
			return "", fmt.Errorf(`--writer-id "" asks for no writer id, but %s is set to %q: unset %s for the `+
				`single-writer layout, or drop --writer-id to use %q`, writerIDEnvVar, env, writerIDEnvVar, env)
		}
		v = env
	}
	if v == "" {
		return "", nil
	}
	if v == autoWriterIDSentinel {
		return DeriveWriterID(), nil
	}
	return SanitizeWriterID(v)
}
