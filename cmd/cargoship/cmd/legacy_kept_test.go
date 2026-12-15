package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestLegacyKept pins how a resume's summary and --json result give what it
// kept of a direct upload's copies from before v0.44.0 (#2312): nothing when
// it kept none, else the count, bytes by class, and the file the keys are in.
func TestLegacyKept(t *testing.T) {
	assert.Nil(t, legacyKeptOf(pipeline.LegacyKept{}))
	var none bytes.Buffer
	printLegacyKept(&none, pipeline.LegacyKept{})
	assert.Empty(t, none.String())

	k := pipeline.LegacyKept{Objects: 3, Bytes: 3072, KeysFile: "/h/.cargoship/legacy-copies/u.txt",
		ByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandard:  {Objects: 2, Bytes: 2048, Stored: 2048},
			types.StorageClassGlacierIr: {Objects: 1, Bytes: 1024, Stored: 1024},
		}}
	data, err := json.Marshal(uploadResult{LegacyKept: legacyKeptOf(k)})
	require.NoError(t, err)
	var got struct {
		LegacyKept map[string]any `json:"legacy_kept"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, map[string]any{"objects": 3.0, "bytes": 3072.0, "keys_file": "/h/.cargoship/legacy-copies/u.txt",
		"by_class": map[string]any{"STANDARD": map[string]any{"objects": 2.0, "bytes": 2048.0},
			"GLACIER_IR": map[string]any{"objects": 1.0, "bytes": 1024.0}}}, got.LegacyKept)

	var line bytes.Buffer
	printLegacyKept(&line, k)
	assert.Equal(t, "   Kept, pre-v0.44.0: 3 objects (GLACIER_IR 1.0 KiB, STANDARD 2.0 KiB) no manifest names, not "+
		"removed; keys in /h/.cargoship/legacy-copies/u.txt\n", line.String())

	k.KeysFile, k.Objects = "", 1
	line.Reset()
	printLegacyKept(&line, k)
	assert.Contains(t, line.String(), "   Kept, pre-v0.44.0: 1 object (")
	assert.Contains(t, line.String(), "; their keys couldn't be listed in a file\n")

	data, err = json.Marshal(uploadResult{})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "legacy_kept", "a run that kept none gives no field")
}
