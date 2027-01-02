package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestRecordPreFloorLook pins the #3167 review's heartbeat: a look S3
// denied a cycle in the trees where a release before v0.58.0 stored
// uploads is the source's warning, and its prefixes are kept as such, for
// a cycle that completed and for one that failed, since the writer's
// policy denies it whatever failed. The next cycle's look, answered,
// clears both.
func TestRecordPreFloorLook(t *testing.T) {
	const warning = "whether a release before v0.58.0 stored an upload in … couldn't be checked"
	denied := []string{"/writers/w1/uploads/", "/writers/w1//uploads/"}
	looked := &syncRunResult{PreFloorWarning: warning, PreFloorUnchecked: denied}

	ss := &fleet.SourceStatus{Path: "/data"}
	recordCycleResult(ss, looked, time.Now())
	assert.Equal(t, denied, ss.PreFloorUnchecked)
	assert.Contains(t, ss.Warning, warning)

	recordCycleResult(ss, &syncRunResult{}, time.Now())
	assert.Empty(t, ss.PreFloorUnchecked, "an answered look clears it")
	assert.Empty(t, ss.Warning)

	recordCycleFailure(ss, looked, errors.New("cycle failed"))
	assert.Equal(t, denied, ss.PreFloorUnchecked, "a failed cycle keeps it")
	assert.Contains(t, ss.Warning, warning)

	recordCycleFailure(ss, nil, errors.New("cycle failed"))
	assert.Empty(t, ss.PreFloorUnchecked, "a cycle that returned nothing looked nowhere")
	assert.Empty(t, ss.Warning)

	// into: the result of a cycle carries the look; a failed cycle that
	// returned none gets one, and one that neither failed nor returned
	// anything stays so.
	l := &writerLook{warning: warning, denied: denied}
	if res := l.into(nil, errors.New("x")); assert.NotNil(t, res) {
		assert.Equal(t, warning, res.PreFloorWarning)
		assert.Equal(t, denied, res.PreFloorUnchecked)
	}
	assert.Nil(t, l.into(nil, nil))
	assert.Empty(t, (&writerLook{}).into(&syncRunResult{}, nil).PreFloorWarning)
}
