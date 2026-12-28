package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestDroppedTuningNotice pins #2937's warning, which upload prints on
// stderr when the mode a dataset or a resumed upload keeps leaves a
// direct-mode tuning flag it was given unused (the command, in
// TestUpload_SaysWhichTuningFlagTheKeptModeDrops).
func TestDroppedTuningNotice(t *testing.T) {
	const chunked, direct = resume.TransferModeChunked, resume.TransferModeDirect
	both := []string{"--direct-upload-threshold-mb", "100", "--direct-upload-workers", "8"}
	const (
		bothOfDataset = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 and --direct-upload-workers 8 aren't used: " +
			"the dataset this version builds on packs its files into chunks, and an incremental keeps its dataset's transfer mode\n"
		thresholdOfDataset = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 isn't used: the dataset this version " +
			"builds on stores each file as its own object, and an incremental keeps its dataset's transfer mode\n"
		bothOfResume = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 and --direct-upload-workers 8 aren't used: " +
			"upload u1, which this run resumes, packs its files into chunks, and a resume keeps that\n"
		thresholdOfResume = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 isn't used: upload u1, which this run " +
			"resumes, stores each file as its own object, and a resume keeps that\n"
	)
	for _, tc := range []struct {
		name string
		args []string
		k    keptMode
		want string
	}{
		{"nothing keeps the mode", both, keptMode{}, ""},
		{"a chunked dataset", both, keptMode{dataset: chunked}, bothOfDataset},
		{"a direct dataset", both, keptMode{dataset: direct}, thresholdOfDataset},
		{"a mode flag chose the mode", both, keptMode{dataset: chunked, modeChosen: true}, ""},
		{"a chunked resume", both, keptMode{resumed: chunked, uploadID: "u1"}, bothOfResume},
		{"a direct resume, over the dataset's mode", both, keptMode{resumed: direct, dataset: chunked, uploadID: "u1"},
			thresholdOfResume},
		{"a resume whose objects show its mode", both, keptMode{listed: chunked, uploadID: "u1"}, bothOfResume},
		{"a resume, over a mode flag", both, keptMode{resumed: chunked, modeChosen: true, uploadID: "u1"}, bothOfResume},
		{"no flag given", nil, keptMode{dataset: chunked}, ""},
		{"flags at 0", []string{"--direct-upload-threshold-mb", "0", "--direct-upload-workers", "0"},
			keptMode{dataset: chunked}, ""},
		{"the workers in direct mode", []string{"--direct-upload-workers", "8"}, keptMode{dataset: direct}, ""},
		{"the workers alone", []string{"--direct-upload-workers", "8"}, keptMode{resumed: chunked, uploadID: "u1"},
			modeMixWarningPrefix + "--direct-upload-workers 8 isn't used: upload u1, which this run resumes, packs its " +
				"files into chunks, and a resume keeps that\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewUploadCmd()
			require.NoError(t, c.ParseFlags(tc.args))
			assert.Equal(t, tc.want, droppedTuningNotice(c, tc.k))
		})
	}
}
