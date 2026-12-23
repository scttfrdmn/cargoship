package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
)

// TestBackupUnusable pins which errors of a read of the backups a delete
// warns of and goes on past, and which are its own (the #2839 review,
// finding 1): S3 denying the read, a backup in an archive storage class, and
// one that isn't a manifest, which no undo can use either, are warned of.
// Any other, as S3 throttling or failing, a timeout or a cancelled context,
// fails the delete.
func TestBackupUnusable(t *testing.T) {
	read := func(err error) error { return fmt.Errorf("read s3://b/p/uploads/x/manifest.json.gz.bak: %w", err) }
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"S3 denying a GET", read(&smithy.GenericAPIError{Code: "AccessDenied"}), true},
		{"S3 denying a HEAD", read(&smithy.GenericAPIError{Code: "Forbidden"}), true},
		{"an archived backup", archivedBackupError("b", "k", "m", "the GLACIER storage class",
			&smithy.GenericAPIError{Code: "InvalidObjectState"}), true},
		{"a backup that isn't a manifest", unreadableBackupError("b", "k", "m", errors.New("invalid character")), true},
		{"S3 throttling", read(&smithy.GenericAPIError{Code: "SlowDown"}), false},
		{"S3 failing", read(&smithy.GenericAPIError{Code: "InternalError"}), false},
		{"a timeout", read(context.DeadlineExceeded), false},
		{"a cancelled context", read(context.Canceled), false},
		{"any other", errors.New("connection reset by peer"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, backupUnusable(c.err))
		})
	}
	assert.Equal(t, unreadableBackupError("b", "k", "m", errors.New("x")).Error(),
		fmt.Errorf("s3://b/k, which a prune leaves beside a version it compacts, isn't a manifest prune can read (%w), "+
			"so which versions it builds on can't be told. %s. Then run prune again", errors.New("x"),
			backupRule("b", "m", "k", seenCompaction, "")).Error(), "the error says what it said")
}

// TestBackupPinnedIsTerminalSafe pins the #2839 review's nit: the backup's
// key and the version it is the backup of are what a listing returned, so
// what the delete says of them can't act on the terminal.
func TestBackupPinnedIsTerminalSafe(t *testing.T) {
	pin := backupPin{of: "20261223-0000\x1b[2J0000", key: "p/uploads/20261223-0000\x1b]0;x\x07/manifest.json.gz.bak",
		manifestKey: "p/uploads/m/manifest.json.gz", stored: time.Unix(0, 0)}
	got := backupPinned("b", "20261223-1111\r1111", pin)
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\x07")
	assert.NotContains(t, got, "\r")
	assert.Contains(t, got, `20261223-0000\x1b[2J0000`)
	err := (&deleteGuard{pin: &pin, bucket: "b"}).refusal("20261223-1111", guardOverrides{})
	assert.Error(t, err)
	assert.False(t, strings.ContainsAny(err.Error(), "\x1b\x07"), "nor what the refusal says")
}
