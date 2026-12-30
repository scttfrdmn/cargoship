//go:build windows

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestOwnerAdvice_SaysToCheckTheFileFirst pins #2898 on Windows: the reason
// a ./.cargoship.yaml someone else owns is skipped says to check its
// settings before it says to move them to ~/.cargoship.yaml.
func TestOwnerAdvice_SaysToCheckTheFileFirst(t *testing.T) {
	why := ownerAdvice(`owned by BUILTIN\Users, not by you (DESKTOP\alice)`)
	check, move := strings.Index(why, "check"), strings.Index(why, "move its settings to ~/.cargoship.yaml")
	assert.Contains(t, why, "AWS profile and region, storage.default_storage_class, storage.kms_key_id, "+
		"storage.sse_encryption, security.*, magika.binary_path and cost_control.* settings")
	assert.True(t, check >= 0 && move > check, why)
}
