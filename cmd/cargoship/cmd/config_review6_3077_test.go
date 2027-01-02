package cmd

import (
	"testing"
)

// TestConfigValidate_RefusesAQuotedBooleanStray_3077 pins #3077's sixth
// review, 2, as #3171 left it: a quoted boolean stray at the value its
// section reads passed config --validate, exit 0, with a note that the
// quotes would be refused there, and one that differed was refused, exit 2.
// Since #3171 each is refused, exit 2, as every key CargoShip doesn't read
// is.
func TestConfigValidate_RefusesAQuotedBooleanStray_3077(t *testing.T) {
	const aws = "aws:\n  region: us-east-1\n"
	for _, tc := range []struct{ text, key string }{
		{aws + "  require_encryption: \"false\"\n", "aws.require_encryption"},
		{aws + "  sse_encryption: \"true\"\n", "aws.sse_encryption"},
		{aws + "  require_encryption: \"true\"\n", "aws.require_encryption"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			validateRefusesKey(t, tc.text, tc.key)
		})
	}
}
