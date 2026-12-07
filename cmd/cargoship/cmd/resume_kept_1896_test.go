package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCompletedResumes_KeepTheProject pins the #1951/#1957 design call: a
// resume that finds its upload completed, with its source unchanged, holds a
// --project to the project the upload's state records, as a resume of an
// unfinished upload does (resumeProject). That covers `upload --resume`
// (completedKept) and `create upload --resume` (createCompletedKept). A
// --project that names another exits 2, in the same words, and a state that
// records none takes the flag's.
func TestCompletedResumes_KeepTheProject(t *testing.T) {
	recorded := &resume.UploadState{UploadID: "u-1896", StorageClass: "STANDARD",
		Settings: &resume.UploadSettings{ProjectID: "p1"}}
	none := &resume.UploadState{UploadID: "u-1896", StorageClass: "STANDARD", Settings: &resume.UploadSettings{}}
	upload := func(st *resume.UploadState, project string, set bool) error {
		return completedKept(&config.FileSettings{}, st, resumeAsked{storageClass: "STANDARD", project: project,
			tiers:   tierSettings{hotDays: 30, coldDays: 90, archiveDays: 180, strategy: "youngest-file"},
			changed: func(flag string) bool { return set && flag == "project" }}, false)
	}
	create := func(st *resume.UploadState, project string, set bool) error {
		found := &createResumeFound{id: st.UploadID, local: st, partial: &manifest.Manifest{UploadID: st.UploadID}}
		return createCompletedKept(context.Background(), found, &pipeline.CompletedUploadError{UploadID: st.UploadID},
			&manifest.Manifest{UploadID: st.UploadID}, func(*resume.UploadState) (string, error) { return "", nil },
			"STANDARD", false, project, set, nil, "b", "p")
	}
	for _, by := range []struct {
		name    string
		check   func(*resume.UploadState, string, bool) error
		restart string
	}{
		{"upload --resume", upload, "or use --force-restart to start a new upload"},
		{"create upload --resume", create, "or run it without --resume to start a new upload"},
	} {
		for _, tc := range []struct {
			name    string
			state   *resume.UploadState
			project string
			set     bool
			refused string
		}{
			{"no --project", recorded, "", false, ""},
			{"its own --project", recorded, "p1", true, ""},
			{"another --project", recorded, "p2", true, "was started with --project p1, and --project is p2; resume it " +
				"without --project, or with p1, "},
			{"a state that records none", none, "p2", true, ""},
		} {
			t.Run(by.name+", "+tc.name, func(t *testing.T) {
				err := by.check(tc.state, tc.project, tc.set)
				if tc.refused == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
				assert.ErrorContains(t, err, tc.refused+by.restart)
			})
		}
	}
}

// TestResumeProject pins #1896's rule for the project a resume records the
// upload's cost under: the one its state records, which a --project that
// names another can't change. A state that records none takes the flag's.
func TestResumeProject(t *testing.T) {
	started := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{ProjectID: "p1"}}
	none := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{}}
	old := &resume.UploadState{UploadID: "u"} // saved before #1011's settings
	const restart = "or use --force-restart to start a new upload"
	for _, tc := range []struct {
		name    string
		state   *resume.UploadState
		project string
		set     bool
		want    string
		refused string
	}{
		{"the state's, without --project", started, "", false, "p1", ""},
		{"its own --project", started, "p1", true, "p1", ""},
		{"another --project", started, "p2", true, "", "was started with --project p1, and --project is p2; resume it without --project, or with p1, " + restart},
		{"--project \"\"", started, "", true, "", "was started with --project p1, and --project is empty"},
		{"a state that records none", none, "p2", true, "p2", ""},
		{"a state with no settings", old, "p2", true, "p2", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resumeProject(tc.state, tc.project, tc.set, restart)
			if tc.refused == "" {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.refused)
		})
	}

	k, err := keptOnResume(started, resumeAsked{storageClass: "STANDARD", changed: func(string) bool { return false }})
	require.NoError(t, err)
	assert.Equal(t, "p1", k.project, "keptOnResume keeps it")
	_, err = keptOnResume(started, resumeAsked{by: resumeByCreate, storageClass: "STANDARD", project: "p2",
		changed: func(f string) bool { return f == "project" }})
	require.Error(t, err)
	assert.ErrorContains(t, err, "--project p1")
	assert.ErrorContains(t, err, "or run it without --resume to start a new upload")
}

// TestPartialOnlyClass pins #1896's rule for the storage class of a `create
// upload --resume` that finds the upload by its partial manifest alone: the
// class its stored objects are listed in, the flag's when none is stored, and
// never a guess.
func TestPartialOnlyClass(t *testing.T) {
	started := &resume.UploadState{UploadID: "u", KMSKeyID: "alias/k"}
	denied := errors.New("AccessDenied")
	for _, tc := range []struct {
		name     string
		classes  []string
		listErr  error
		classSet bool
		want     string // the state's class; "" keeps none
		refused  string
		exit     int
		warned   string
	}{
		{"one class", []string{"GLACIER"}, nil, false, "GLACIER", "", 0, ""},
		{"nothing stored", nil, nil, false, "", "", 0, ""},
		{"two classes", []string{"GLACIER", "STANDARD"}, nil, false, "",
			"stores its objects in GLACIER and STANDARD, so it was started with --auto-tier", ExitUsage, ""},
		{"a listing that fails, without --storage-class", nil, denied, false, "",
			"couldn't be listed to find the storage class it was started in: AccessDenied. Pass --storage-class CLASS", ExitError, ""},
		{"a listing that fails, with --storage-class", nil, denied, true, "", "", 0,
			"couldn't be checked (AccessDenied)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn bytes.Buffer
			got, err := partialOnlyClass(started, tc.classes, tc.listErr, tc.classSet, &warn)
			if tc.refused != "" {
				require.Error(t, err)
				assert.Equal(t, tc.exit, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, tc.refused)
				assert.ErrorContains(t, err, "u")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.StorageClass)
			assert.Equal(t, "alias/k", got.KMSKeyID, "the encryption it was found with")
			if tc.warned == "" {
				assert.Empty(t, warn.String())
			} else {
				assert.Contains(t, warn.String(), tc.warned)
			}
		})
	}
}
