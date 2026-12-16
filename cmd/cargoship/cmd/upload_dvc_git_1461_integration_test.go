//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_DVCStageThatDoesNotExistIsRefused pins #1461: `upload
// --dvc-stage <typo>` uploaded with no word when dvc.yaml was missing or had
// no such stage, and the manifest recorded the stage name with no data. It's
// a usage error now, raised before anything is uploaded.
func TestUpload_DVCStageThatDoesNotExistIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	tests := []struct {
		name  string
		files map[string]string
	}{
		{"no dvc.yaml", map[string]string{"a.txt": "cargoship-test dvc a\n"}},
		{"no such stage", map[string]string{
			"a.txt":    "cargoship-test dvc a\n",
			"dvc.yaml": "stages:\n  train:\n    cmd: python train.py\n",
		}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix := "dvc-1461-" + string(rune('a'+i))
			_, err := e.upload(t, writeSourceTree(t, tt.files), prefix, "--dvc-stage", "trian")
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), `--dvc-stage "trian": no such stage`)
			assert.Empty(t, e.keys(t, prefix), "nothing may be uploaded")
		})
	}

	t.Run("a stage that exists is recorded", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{
			"a.txt":    "cargoship-test dvc a\n",
			"dvc.yaml": "stages:\n  train:\n    cmd: python train.py\n",
		})
		_, err := e.upload(t, src, "dvc-1461-ok", "--dvc-stage", "train")
		require.NoError(t, err)
		ms := e.manifestsUnder(t, "dvc-1461-ok")
		require.Len(t, ms, 1)
		require.NotNil(t, ms[0].DVCPipeline)
		assert.Equal(t, "python train.py", ms[0].DVCPipeline.Command)
	})
}
