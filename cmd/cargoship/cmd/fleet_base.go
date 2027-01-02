package cmd

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// parseFleetURL parses s3://BUCKET[/BASE], a fleet base, as every ghostship
// and fleet command reads one (#1611): the base comes back as the prefixes
// built from it use it (fleet.CleanBase), and one with a "." or ".." segment
// is refused, so no command reads s3://B/a/.. as the bucket root while
// another reads it as typed. The bucket root itself is an empty base.
func parseFleetURL(raw string) (bucket, base string, err error) {
	bucket, base, err = parseS3URL(raw)
	if err != nil {
		return "", "", err
	}
	cleaned, err := fleet.CleanBase(base)
	if err != nil {
		// #3167: it names the canonical spelling, where the base has one
		// that isn't the bucket root, which --purge-data refuses.
		if c := path.Clean(base); c != "." && c != ".." && !strings.HasPrefix(c, "../") {
			err = fmt.Errorf("%w; its canonical spelling is %s", err, bucketURL(bucket, c))
		}
		return "", "", fleetBaseError{err}
	}
	return bucket, cleaned, nil
}

// parseFleetBase is parseFleetURL for a command that builds a writer's
// control or data prefix under the base, an agent's or the bundle, policy or
// signature for one. It also refuses a base fleet.ValidateBase refuses, whose
// prefixes would overlap another writer's, and, as every command that
// writes under a prefix does, one typed other than its canonical spelling
// (#3167): s3://b//base, s3://b/a//b and s3://b/base// were read as the
// cleaned base without a word.
func parseFleetBase(raw string) (bucket, base string, err error) {
	bucket, base, err = parseFleetURL(raw)
	if err != nil {
		return "", "", err
	}
	if err := fleet.ValidateBase(base); err != nil {
		return "", "", fleetBaseError{err}
	}
	if err := nonCanonicalPrefix("fleet base", raw, urlPrefixAsTyped(raw), func(c string) string {
		return bucketURL(bucket, c)
	}); err != nil {
		return "", "", fleetBaseError{err}
	}
	return bucket, base, nil
}

// fleetBaseError is a fleet URL that parses, but whose base the fleet layout
// refuses: one with a "." or ".." segment (#1611), or one fleet.ValidateBase
// refuses (#1424). Its error names the base ("fleet base %q has ...").
type fleetBaseError struct{ err error }

func (e fleetBaseError) Error() string { return e.err.Error() }
func (e fleetBaseError) Unwrap() error { return e.err }

// fleetURLUsage is the exit-2 error for a fleet URL that parseFleetURL or
// parseFleetBase refused. One that doesn't parse is an invalid what ("S3 URL",
// "--config-url"); one that parses, but whose base is refused, is reported as
// that, not as an invalid URL.
func fleetURLUsage(what string, err error) error {
	if errors.As(err, new(fleetBaseError)) {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return fmt.Errorf("%w: invalid %s: %w", ErrUsage, what, err)
}
