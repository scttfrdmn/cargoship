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
			&manifest.Manifest{UploadID: st.UploadID}, func(*resume.UploadState, string) (string, error) { return "", nil },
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
	old := &resume.UploadState{UploadID: "u"} // no settings, as create upload records one it finds by its partial manifest alone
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
// never a guess. #1957 review round 3 (I1): the listing shows the classes a
// lifecycle rule moved objects into, so a --storage-class from which
// lifecycle can have moved objects into every listed class is kept, with a
// warning, and a refusal of several classes names lifecycle as well as
// --auto-tier.
func TestPartialOnlyClass(t *testing.T) {
	started := &resume.UploadState{UploadID: "u", KMSKeyID: "alias/k"}
	denied := errors.New("AccessDenied")
	for _, tc := range []struct {
		name     string
		classes  []string
		listErr  error
		class    string // --storage-class
		classSet bool
		want     string // the state's class; "" keeps none
		refused  string
		exit     int
		warned   string
	}{
		{"one class", []string{"STANDARD"}, nil, "STANDARD", false, "STANDARD", "", 0, ""},
		{"one class lifecycle can move objects into", []string{"GLACIER"}, nil, "STANDARD", false, "GLACIER", "", 0,
			"its stored objects are all in GLACIER, so the rest is stored in GLACIER. A lifecycle rule may have moved them " +
				"there from the class the upload was started in; if so, pass --storage-class naming that class"},
		{"nothing stored", nil, nil, "STANDARD", false, "", "", 0, ""},
		{"one class, and its own --storage-class", []string{"GLACIER"}, nil, "GLACIER", true, "GLACIER", "", 0, ""},
		{"one class lifecycle moved --storage-class's objects to", []string{"GLACIER_IR"}, nil, "STANDARD", true, "STANDARD",
			"", 0, "its stored objects are all in GLACIER_IR, not --storage-class STANDARD: a lifecycle rule may have " +
				"moved them, or it was started with --auto-tier, which create upload doesn't take. The rest is stored in STANDARD"},
		// #1957 review round 4 (F1): S3 moves no ONEZONE_IA object to
		// GLACIER_IR, so keptOnResume refuses the flag, naming GLACIER_IR.
		{"one class no lifecycle rule moves ONEZONE_IA's objects to", []string{"GLACIER_IR"}, nil, "ONEZONE_IA", true,
			"GLACIER_IR", "", 0, ""},
		{"one class no lifecycle rule moves --storage-class's objects to", []string{"STANDARD"}, nil, "GLACIER", true,
			"STANDARD", "", 0, ""}, // keptOnResume refuses the flag
		{"two classes", []string{"GLACIER", "STANDARD"}, nil, "STANDARD", false, "",
			"stores its objects in GLACIER and STANDARD: it was started with --auto-tier, which picks each one's class, or " +
				"a lifecycle rule moved some of them. If a lifecycle rule moved them, resume it with --storage-class " +
				"STANDARD, or the class the upload was started in, if warmer (a lifecycle rule moves objects only to colder classes). An --auto-tier upload's", ExitUsage, ""},
		{"two cold classes", []string{"DEEP_ARCHIVE", "GLACIER_IR"}, nil, "STANDARD", false, "",
			"resume it with --storage-class GLACIER_IR, or the class the upload was started in, if warmer (a lifecycle rule moves objects only to colder classes)", ExitUsage, ""},
		// Round 4 (F1): neither moves to the other, so the class named is
		// unlisted: the coldest that moves to both.
		{"two classes neither moves to", []string{"GLACIER_IR", "ONEZONE_IA"}, nil, "STANDARD", false, "",
			"If a lifecycle rule moved them, resume it with --storage-class INTELLIGENT_TIERING or a warmer class, the " +
				"class it was started in: a lifecycle rule moves objects from INTELLIGENT_TIERING into each of them, and " +
				"from none of them into the other. An --auto-tier upload's", ExitUsage, ""},
		// #1957 nit (N1): GLACIER_IR and ONEZONE_IA each move into GLACIER,
		// so "from none of them into another" was false.
		{"three classes two of them don't move to", []string{"GLACIER", "GLACIER_IR", "ONEZONE_IA"}, nil, "STANDARD",
			false, "", "resume it with --storage-class INTELLIGENT_TIERING or a warmer class, the class it was started " +
				"in: a lifecycle rule moves objects from INTELLIGENT_TIERING into each of them, and from none of them " +
				"into all the others. An --auto-tier upload's", ExitUsage, ""},
		{"a class outside lifecycle's order, beside another", []string{"GLACIER", "REDUCED_REDUNDANCY"}, nil, "STANDARD",
			false, "", "or a lifecycle rule moved some of them. No lifecycle rule moves objects from one class into all " +
				"of them. An --auto-tier upload's", ExitUsage, ""},
		{"two classes, with the warmer as --storage-class", []string{"GLACIER_IR", "STANDARD"}, nil, "STANDARD", true,
			"STANDARD", "", 0, "some of its stored objects are in GLACIER_IR, not --storage-class STANDARD"},
		{"two classes, with the colder as --storage-class", []string{"GLACIER_IR", "STANDARD"}, nil, "GLACIER_IR", true, "",
			"stores its objects in GLACIER_IR and STANDARD, and a lifecycle rule moves no object stored in --storage-class " +
				"GLACIER_IR to all of them, so it wasn't started in GLACIER_IR: it was started in another class, or with " +
				"--auto-tier, which create upload doesn't take. If a lifecycle rule moved them, resume it with " +
				"--storage-class STANDARD, or the class the upload was started in, if warmer (a lifecycle rule moves objects only to colder classes). An --auto-tier upload's", ExitUsage, ""},
		{"a class outside lifecycle's order", []string{"GLACIER"}, nil, "REDUCED_REDUNDANCY", true, "GLACIER", "", 0, ""},
		{"a listing that fails, without --storage-class", nil, denied, "STANDARD", false, "",
			"couldn't be listed to find the storage class it was started in: AccessDenied. Pass --storage-class CLASS", ExitError, ""},
		{"a listing that fails, with --storage-class", nil, denied, "GLACIER", true, "", "", 0,
			"couldn't be checked (AccessDenied)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn bytes.Buffer
			got, err := partialOnlyClass(started, tc.classes, tc.listErr, tc.class, tc.classSet, &warn)
			if tc.refused != "" {
				require.Error(t, err)
				assert.Equal(t, tc.exit, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, tc.refused)
				assert.ErrorContains(t, err, "u")
				// #1957 review round 3: the --storage-class it names resumes it.
				if named, _ := lifecycleSource(tc.classes); tc.listErr == nil && named != "" {
					assert.Contains(t, err.Error(), "resume it with --storage-class "+named)
					warn.Reset()
					again, err := partialOnlyClass(started, tc.classes, nil, named, true, &warn)
					require.NoError(t, err, "a run again with --storage-class %s", named)
					assert.Equal(t, named, again.StorageClass)
				}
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

// TestLifecycleSource covers the --storage-class a refusal of several
// listed classes names (#1957 review round 3): one a lifecycle rule can have
// moved objects from into the others. Round 4 (F1): one of them when one is,
// and else the coldest unlisted one, as for GLACIER_IR and ONEZONE_IA, which
// S3 moves to neither.
func TestLifecycleSource(t *testing.T) {
	for _, tc := range []struct {
		classes  []string
		want     string
		unlisted bool
	}{
		{[]string{"GLACIER", "STANDARD"}, "STANDARD", false},
		{[]string{"DEEP_ARCHIVE", "GLACIER_IR", "STANDARD_IA"}, "STANDARD_IA", false},
		{[]string{"GLACIER_IR"}, "GLACIER_IR", false},
		{[]string{"REDUCED_REDUNDANCY"}, "REDUCED_REDUNDANCY", false},
		{[]string{"GLACIER", "REDUCED_REDUNDANCY"}, "", false},
		{[]string{"EXPRESS_ONEZONE", "REDUCED_REDUNDANCY"}, "", false},
		{[]string{"GLACIER_IR", "ONEZONE_IA"}, "INTELLIGENT_TIERING", true},
		{[]string{"DEEP_ARCHIVE", "GLACIER_IR", "ONEZONE_IA"}, "INTELLIGENT_TIERING", true},
		{[]string{"GLACIER_IR", "INTELLIGENT_TIERING", "ONEZONE_IA"}, "INTELLIGENT_TIERING", false},
		{[]string{"INTELLIGENT_TIERING", "STANDARD_IA"}, "STANDARD_IA", false},
		{[]string{"DEEP_ARCHIVE", "ONEZONE_IA"}, "ONEZONE_IA", false},
	} {
		got, unlisted := lifecycleSource(tc.classes)
		assert.Equal(t, tc.want, got, "%v", tc.classes)
		assert.Equal(t, tc.unlisted, unlisted, "%v", tc.classes)
	}
}

// TestLifecycleMovesAll covers S3's lifecycle transitions: a rule moves an
// object only to a colder class, and (#1957 review round 4, F1) not to every
// one: ONEZONE_IA and GLACIER_IR move to GLACIER and DEEP_ARCHIVE only.
func TestLifecycleMovesAll(t *testing.T) {
	for _, tc := range []struct {
		from    string
		classes []string
		want    bool
	}{
		{"STANDARD", []string{"STANDARD"}, true},
		{"STANDARD", []string{"STANDARD", "GLACIER_IR", "DEEP_ARCHIVE"}, true},
		{"STANDARD_IA", []string{"GLACIER"}, true},
		{"GLACIER", []string{"GLACIER_IR"}, false},
		{"GLACIER_IR", []string{"STANDARD"}, false},
		{"DEEP_ARCHIVE", []string{"DEEP_ARCHIVE"}, true},
		{"REDUCED_REDUNDANCY", []string{"REDUCED_REDUNDANCY"}, true},
		{"REDUCED_REDUNDANCY", []string{"GLACIER"}, false},
		{"ONEZONE_IA", []string{"GLACIER_IR"}, false},
		{"GLACIER_IR", []string{"ONEZONE_IA"}, false},
		{"ONEZONE_IA", []string{"GLACIER", "DEEP_ARCHIVE"}, true},
		{"INTELLIGENT_TIERING", []string{"ONEZONE_IA", "GLACIER_IR", "GLACIER", "DEEP_ARCHIVE"}, true},
		{"INTELLIGENT_TIERING", []string{"STANDARD_IA"}, false},
		{"STANDARD_IA", []string{"INTELLIGENT_TIERING", "ONEZONE_IA"}, true},
		{"STANDARD", []string{"STANDARD_IA", "INTELLIGENT_TIERING", "ONEZONE_IA", "GLACIER_IR"}, true},
		{"DEEP_ARCHIVE", []string{"GLACIER"}, false},
		{"STANDARD", []string{"EXPRESS_ONEZONE"}, false},
		// #1957 nits: each edge alone, or its absence.
		{"GLACIER_IR", []string{"GLACIER"}, true},
		{"GLACIER", []string{"DEEP_ARCHIVE"}, true},
		{"ONEZONE_IA", []string{"STANDARD_IA"}, false},
		{"ONEZONE_IA", []string{"INTELLIGENT_TIERING"}, false},
		{"GLACIER_IR", []string{"INTELLIGENT_TIERING"}, false},
		{"STANDARD_IA", []string{"STANDARD"}, false},
	} {
		assert.Equal(t, tc.want, lifecycleMovesAll(tc.from, tc.classes), "%s to %v", tc.from, tc.classes)
	}
}

// TestResumeTags pins #1957 review round 3's rule for the --tag values a
// resume records the upload's cost with: while the state records the project
// they label, the ones it records, which a --tag that names others can't
// change, as resumeProject keeps the project. A state that records no project
// takes the run's.
func TestResumeTags(t *testing.T) {
	x := map[string]string{"env": "x"}
	tagged := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{ProjectID: "p1", Tags: x}}
	untagged := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{ProjectID: "p1"}}
	unprojected := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{Tags: x}}
	old := &resume.UploadState{UploadID: "u"}
	const restart = "or use --force-restart to start a new upload"
	for _, tc := range []struct {
		name    string
		state   *resume.UploadState
		tags    map[string]string
		set     bool
		want    map[string]string
		refused string
	}{
		{"the state's, without --tag", tagged, nil, false, x, ""},
		{"its own --tag", tagged, map[string]string{"env": "x"}, true, x, ""},
		{"another --tag", tagged, map[string]string{"env": "y", "a": "b"}, true, nil,
			"was started with --tag env=x, and --tag is a=b, env=y; resume it without --tag, or with --tag env=x, " + restart},
		{"a --tag on an upload started with none", untagged, map[string]string{"env": "y"}, true, nil,
			"was started with no --tag, and --tag is env=y; resume it without --tag, " + restart},
		{"none, without --tag", untagged, nil, false, map[string]string{}, ""},
		{"a state that records no project", unprojected, map[string]string{"env": "y"}, true, map[string]string{"env": "y"}, ""},
		{"a state with no settings", old, map[string]string{"env": "y"}, true, map[string]string{"env": "y"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resumeTags(tc.state, tc.tags, tc.set, restart)
			if tc.refused == "" {
				require.NoError(t, err)
				assert.Equal(t, len(tc.want), len(got))
				for k, v := range tc.want {
					assert.Equal(t, v, got[k])
				}
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.refused)
		})
	}

	k, err := keptOnResume(tagged, resumeAsked{storageClass: "STANDARD", changed: func(string) bool { return false }})
	require.NoError(t, err)
	assert.Equal(t, x, k.tags, "keptOnResume keeps them")
	err = completedKept(&config.FileSettings{}, &resume.UploadState{UploadID: "u", StorageClass: "STANDARD",
		Settings: &resume.UploadSettings{ProjectID: "p1", Tags: x}}, resumeAsked{storageClass: "STANDARD",
		tags:    map[string]string{"env": "y"},
		tiers:   tierSettings{hotDays: 30, coldDays: 90, archiveDays: 180, strategy: "youngest-file"},
		changed: func(f string) bool { return f == "tag" }}, false)
	require.Error(t, err, "completedKept checks them too")
	assert.ErrorContains(t, err, "was started with --tag env=x, and --tag is env=y")
}
