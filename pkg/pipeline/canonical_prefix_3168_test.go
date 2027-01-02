package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewPipeline_RefusesAPrefixThatIsntCanonical pins #3168. The manifest
// records the prefix as the pipeline is given it, and every reader refuses
// a manifest that records a prefix other than its canonical spelling
// (manifest.FromJSON), so a library caller's upload to "x//y" or "p/" was
// stored and never read back: the CLI refuses such a prefix as typed
// (#3167), and the pipeline didn't. An upload to S3 under one is refused
// now, naming the canonical spelling; one under a canonical prefix, or one
// that stores nothing to S3, isn't.
func TestNewPipeline_RefusesAPrefixThatIsntCanonical(t *testing.T) {
	for _, tc := range []struct {
		prefix, want string
	}{
		{"x//y", `"x/y"`},
		{"p/", `"p"`},
		{"/p", `"p"`},
		{"x/./y", `"x/y"`},
		{"x/../y", `"y"`},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			p, err := NewPipeline(&PipelineConfig{S3Bucket: "cargoship-test-3168", S3Prefix: tc.prefix, UseRealS3: true})
			require.Error(t, err, "an upload no reader reads back was allowed")
			assert.Nil(t, p)
			assert.ErrorContains(t, err, "isn't its canonical spelling "+tc.want)
			assert.ErrorContains(t, err, "#3168")
		})
	}
	for _, prefix := range []string{"", "p", "x/y", "nas/writers/w1"} {
		assert.NoError(t, refuseConfig(&PipelineConfig{S3Prefix: prefix, UseRealS3: true}), prefix)
	}
	assert.NoError(t, refuseConfig(&PipelineConfig{S3Prefix: "x//y"}), "nothing is stored to S3")
}
