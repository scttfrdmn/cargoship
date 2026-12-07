package manifest

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/aws/smithy-go"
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

// TestIsKMSAccessDenied pins what of KMS's answers is a missing permission
// (#1937 review): a denial only. A throttle, an internal error, and an
// InvalidCiphertextException, which the identity binding gives a manifest
// substituted from another upload, are not.
func TestIsKMSAccessDenied(t *testing.T) {
	for code, want := range map[string]bool{
		"AccessDeniedException": true, "ThrottlingException": false, "KMSInternalException": false,
		"InvalidCiphertextException": false, "KMSInvalidStateException": false,
	} {
		err := fmt.Errorf("decrypt: %w", &smithy.GenericAPIError{Code: code})
		assert.Equal(t, want, isKMSAccessDenied(err), code)
	}
	assert.False(t, isKMSAccessDenied(context.Canceled))
}
