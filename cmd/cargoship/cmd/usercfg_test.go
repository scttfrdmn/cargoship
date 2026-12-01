package cmd

import (
	"bytes"
	"strings"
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

func TestWarnUnreadConfigKeys(t *testing.T) {
	var none bytes.Buffer
	warnUnreadConfigKeys(&none, &config.FileSettings{Path: "/c.yaml"})
	assert.Empty(t, none.String(), "a file whose keys are all read gets no warning")

	keys := []string{"a.1", "a.2", "a.3", "a.4", "a.5", "a.6", "a.7", "a.8", "a.9", "a.10"}
	var out bytes.Buffer
	warnUnreadConfigKeys(&out, &config.FileSettings{Path: "/c.yaml", Unread: keys, CostControl: []string{"cost_control.budgets"}})
	assert.Contains(t, out.String(), "sets 10 key(s)")
	assert.Contains(t, out.String(), "and 2 more")
	assert.NotContains(t, out.String(), "a.9")
	assert.Contains(t, out.String(), "budget set")
	assert.Equal(t, 2, strings.Count(out.String(), "Warning:"))
}
