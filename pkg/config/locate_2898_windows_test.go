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
	assert.Contains(t, why, "bucket, endpoint, KMS key and security.* settings")
	assert.True(t, check >= 0 && move > check, why)
}
