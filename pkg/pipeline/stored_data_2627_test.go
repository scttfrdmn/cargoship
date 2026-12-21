package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestStoredData: a run has stored data once markFirstStored has run, for its
// first chunk or direct file (#2627), and not before.
func TestStoredData(t *testing.T) {
	assert.False(t, (&Pipeline{}).storedData(), "a pipeline without the channel stored nothing")

	p := &Pipeline{firstStored: make(chan struct{})}
	assert.False(t, p.storedData(), "nothing stored yet")
	p.markFirstStored()
	assert.True(t, p.storedData())
	p.markFirstStored() // once
	assert.True(t, p.storedData())
}
