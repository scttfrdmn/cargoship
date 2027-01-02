package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

func TestRequireEncryption(t *testing.T) {
	on := &config.FileSettings{Path: "/c.yaml", RequireEncryption: true}
	assert.NoError(t, requireEncryption(&config.FileSettings{}, "", "upload"), "off: nothing required")
	assert.NoError(t, requireEncryption(on, "alias/k", "upload"))
	err := requireEncryption(on, "", "upload")
	assert.ErrorIs(t, err, ErrUsage)
	assert.ErrorContains(t, err, "--kms-key-id")
	assert.ErrorContains(t, requireEncryption(on, "", "sync"), "storage.kms_key_id")
	sseOff := &config.FileSettings{Path: "/c.yaml", RequireEncryption: true, SSEDisabled: true}
	assert.ErrorContains(t, requireEncryption(sseOff, "alias/k", "upload"), "sse_encryption")
}
