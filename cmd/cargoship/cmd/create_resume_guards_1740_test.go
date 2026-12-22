package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCreateResumeFound_TransferMode pins #1844 item 5: `create upload
// --resume` takes the mode the upload resumes in from what findCreateResume
// read, and "" when neither tells. #1795 review round 4: in the pipeline's
// order (keepStoredTransferMode), so what the partial manifest shows stored
// wins over the local state, and the CLI's refusal of --shards and
// --chunk-size-mb judges the mode the upload then resumes in.
func TestCreateResumeFound_TransferMode(t *testing.T) {
	direct := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a", S3Key: "k"}}}
	chunked := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a"}}, Chunks: []manifest.ChunkEntry{{ID: 1}}, TotalChunks: 1}
	unstored := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a"}}} // a file, no object yet
	state := func(mode string) *resume.UploadState {
		return &resume.UploadState{Settings: &resume.UploadSettings{TransferMode: mode}}
	}
	for _, tc := range []struct {
		name  string
		found createResumeFound
		want  string
	}{
		{"stored direct files over a state saying chunked", createResumeFound{local: state(resume.TransferModeChunked), partial: direct},
			resume.TransferModeDirect},
		{"a stored chunk over a state saying direct", createResumeFound{local: state(resume.TransferModeDirect), partial: chunked},
			resume.TransferModeChunked},
		{"nothing stored: the local state's", createResumeFound{local: state(resume.TransferModeChunked), partial: unstored},
			resume.TransferModeChunked},
		{"no partial manifest: the local state's", createResumeFound{local: state(resume.TransferModeDirect)}, resume.TransferModeDirect},
		{"a state recording none: the partial manifest's", createResumeFound{local: state(""), partial: direct}, resume.TransferModeDirect},
		{"a state with no settings: the partial manifest's", createResumeFound{local: &resume.UploadState{}, partial: chunked},
			resume.TransferModeChunked},
		{"no state: the partial manifest's", createResumeFound{partial: direct}, resume.TransferModeDirect},
		{"neither tells", createResumeFound{local: state(""), partial: unstored}, ""},
		{"nothing found", createResumeFound{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.found.transferMode())
		})
	}
}

// TestIncrementalWay_NamesTheResumingCommand pins what the chain judgment's
// refusals say for each command that resumes an incremental upload (#1740).
// `cargoship resume` and `create upload --resume` take no --prev-manifest,
// --force-restart or --trust-plaintext-manifest, so a refusal that named them
// as the resume's own flags would lead nowhere.
func TestIncrementalWay_NamesTheResumingCommand(t *testing.T) {
	const key = "arn:aws:kms:us-west-2:111122223333:key/two"
	for _, tc := range []struct {
		name               string
		way                incrementalWay
		chain, full, trust string
		// trustKey is what the refusal of a manifest sealed under key adds
		// to its own "pass --trust-manifest-key" (#2363 review): nothing for
		// upload, which takes the flag.
		trustKey string
	}{
		{"upload --incremental", incrementalWay{}, "(--prev-manifest)", "upload without --incremental", "pass --trust-plaintext-manifest", ""},
		{"upload --resume", incrementalWay{resumed: "U"}, "(--prev-manifest)", "use --force-restart without --incremental",
			"pass --trust-plaintext-manifest", ""},
		// #2620: cargoship resume takes both trust flags.
		{"cargoship resume", incrementalWay{resumed: "U", by: resumeByCommand}, "the version upload U builds on",
			"`cargoship upload --force-restart`, without --incremental", "run `cargoship resume U --trust-plaintext-manifest`",
			"if " + key + " is a key of this dataset, run `cargoship resume U --trust-manifest-key " + key + "`"},
		{"create upload --resume", incrementalWay{resumed: "U", by: resumeByCreate}, "the version upload U builds on",
			// #2664: it takes neither, and names the `cargoship resume` that
			// takes both (#2620), which resumes the upload from the local
			// state it resumes from, with no --prev-manifest to find.
			"run the same command without --resume",
			"create upload --resume takes no --trust-plaintext-manifest: if you know the manifest is genuine (" + plaintextGenuineWhy +
				"), run `cargoship resume U --trust-plaintext-manifest`",
			"create upload --resume takes no --trust-manifest-key: if " + key + " is a key of this dataset, run `cargoship resume U --trust-manifest-key " + key + "`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, tc.way.chain().name, tc.chain)
			assert.True(t, tc.way.chain().skipUnread, "a role that can't read the chain goes on, told so")
			assert.Contains(t, tc.way.full(), tc.full)
			assert.Contains(t, tc.way.trust(), tc.trust)
			if tc.trustKey == "" {
				assert.Empty(t, tc.way.trustKey(key))
			} else {
				assert.Contains(t, tc.way.trustKey(key), tc.trustKey)
			}
			// #2363 review 2: none for a manifest whose key KMS didn't
			// report, which the flag can't name ("if  is a key …").
			assert.Empty(t, tc.way.trustKey(""))
			if tc.way.by != "" {
				assert.NotContains(t, tc.way.chain().name, "--prev-manifest")
				assert.NotContains(t, tc.way.full(), "use --force-restart")
				assert.NotContains(t, tc.way.trust(), "pass --trust-plaintext-manifest")
			}
		})
	}
}
