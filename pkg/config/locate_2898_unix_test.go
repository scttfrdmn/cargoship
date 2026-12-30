//go:build !windows

package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestModeReason_SaysToCheckTheFileFirst pins #2898: the skip warning said
// to run chmod o-w (or g-w) to have a ./.cargoship.yaml read, or to move its
// settings, without first saying to check them, though anyone who could
// write to the file may have changed its settings, as docs/start/upgrading.md
// says. Each reason now says to check them before what it says to run, and
// names those the commands read that choose where they send data, how they
// encrypt it, the program an upload runs and the budgets: the AWS profile and
// region, storage.default_storage_class, storage.kms_key_id,
// storage.sse_encryption, security.*, magika.binary_path and
// cost_control.*, as docs/guides/config/files.md lists them. It named the
// bucket and the endpoint, which no command reads, and none of the rest but
// the KMS key and security.* (#2898 review, after #2912).
func TestModeReason_SaysToCheckTheFileFirst(t *testing.T) {
	const uid, upg, staff = 1000, 1000, 20
	own := identity{uid: uid, gid: upg, privateGroup: func(u, g int) string {
		if u == uid && g == upg {
			return ""
		}
		return "it isn't private"
	}}
	for _, tc := range []struct {
		name  string
		perm  os.FileMode
		owner int
		group int
		then  string
	}{
		{"others can write to it", 0o666, uid, upg, "chmod o-w"},
		{"a mount that shows 0777", 0o777, uid, upg, "chmod o-w"},
		{"another group can write to it", 0o664, uid, staff, "chmod g-w"},
		{"someone else's", 0o600, 1001, upg, "move its settings to ~/.cargoship.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			why := modeReason(".cargoship.yaml", tc.perm, tc.owner, tc.group, own)
			check := strings.Index(why, "check")
			then := strings.Index(why, tc.then)
			assert.Contains(t, why, "AWS profile and region, storage.default_storage_class, storage.kms_key_id, "+
				"storage.sse_encryption, security.*, magika.binary_path and "+
				"cost_control.* settings", why)
			assert.True(t, check >= 0 && then > check, "the check comes before %q: %s", tc.then, why)
		})
	}
}
