package manifest

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestEncryptedManifestError pins #1937's marker: a failure to read an
// encrypted manifest object is ErrEncryptedManifest, keeps its text, and
// unwraps to its cause.
func TestEncryptedManifestError(t *testing.T) {
	cause := fmt.Errorf("encrypted manifest s3://b/k exists but could not be read: %w", io.ErrUnexpectedEOF)
	err := fmt.Errorf("read: %w", encryptedManifestError{cause})
	assert.ErrorIs(t, err, ErrEncryptedManifest)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.EqualError(t, err, "read: "+cause.Error())
	assert.NotErrorIs(t, cause, ErrEncryptedManifest)
}
