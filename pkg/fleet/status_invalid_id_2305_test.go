package fleet

import (
	"errors"
	"testing"
	"time"
)

// TestSilentWriter_AnInvalidIDIsNeverInItsFirstBackup pins #2305: a writer
// whose id no agent can have isn't a new writer in its first backup, however
// recent its objects, so fleet monitor counts it as stale.
func TestSilentWriter_AnInvalidIDIsNeverInItsFirstBackup(t *testing.T) {
	now := time.Now()
	s := SilentWriter{WriterID: "w1 x", LastActivity: now.Add(-time.Minute)}
	if !s.InFirstBackup(now, time.Hour) {
		t.Fatal("the control: a writer with a recent object and no backup is in its first backup")
	}
	s.InvalidID = errors.New("writer id may contain only A-Z, a-z, 0-9, '.', '_' and '-'")
	if s.InFirstBackup(now, time.Hour) {
		t.Error("a writer with an invalid id is in its first backup")
	}
}
