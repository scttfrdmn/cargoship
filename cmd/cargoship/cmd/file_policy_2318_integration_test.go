//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSecurityPolicyKeys_WritersRefuseAndReadersRun pins #2318 on the
// emulator. With security.blocked_extensions in the config file, which
// nothing enforces, upload stored the .exe it named and exited 0. It now
// refuses, exit 2, and stores nothing, with --ignore-budget too; list, verify
// and restore of an upload stored before still run, since the key concerns
// writes.
func TestSecurityPolicyKeys_WritersRefuseAndReadersRun(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test policy 2318\n", "b/c.exe": "cargoship-test 2318\n"})
	stored := fmt.Sprintf("policy-2318-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, stored)
	require.NoError(t, os.WriteFile(path, []byte(floored("security:\n  blocked_extensions: [.exe]\n")), 0o600))

	for _, ignore := range []bool{false, true} {
		prefix := fmt.Sprintf("policy-2318-w-%d", time.Now().UnixNano())
		args := []string{"upload", src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}
		if ignore {
			args = append(args, "--ignore-budget")
		}
		out, err := runRootAll(t, args...)
		require.Error(t, err, "upload must refuse a policy it doesn't enforce (%v): %s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "security.blocked_extensions")
		assert.Contains(t, err.Error(), "CargoShip doesn't enforce it")
		assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
	}

	url := "s3://" + e.bucket + "/" + stored + "/uploads/" + id
	for _, args := range [][]string{
		{"list", url, "--region", testRegion},
		{"verify", url, "--region", testRegion},
		{"restore", url, t.TempDir(), "--all", "--region", testRegion},
	} {
		out, err := runRootAll(t, args...)
		require.NoError(t, err, "%v writes nothing, so it isn't refused: %s", args, out)
	}
}

// TestOldSetupDefaultStorageClasses_UploadRuns pins the #2318 review on the
// emulator: with a config file as an older setup saved it, whose
// security.allowed_storage_classes is the six-class default (here in an
// order of its own), upload stores its upload and exits 0, as it did before
// #2318. With one class less it is refused, exit 2, and stores nothing.
func TestOldSetupDefaultStorageClasses_UploadRuns(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test old setup 2318\n"})

	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile("INTELLIGENT_TIERING", "STANDARD", "DEEP_ARCHIVE",
		"STANDARD_IA", "GLACIER", "ONEZONE_IA"))), 0o600))
	prefix := fmt.Sprintf("old-setup-2318-%d", time.Now().UnixNano())
	out, err := runRootAll(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.NoError(t, err, "the default an older setup wrote isn't a policy: %s", out)
	assert.NotEmpty(t, e.keys(t, prefix), "the upload is stored")

	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(oldSetupClasses[:5]...))), 0o600))
	prefix = fmt.Sprintf("old-setup-less-2318-%d", time.Now().UnixNano())
	out, err = runRootAll(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.Error(t, err, "a list someone chose is refused: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
}

// TestOldSetupDefaultStorageClasses_RefreshRefusesGlacierIR pins the #2318
// review's round 3 for a running agent: with the six-class default an older
// setup wrote in its config file, a config pulled on refresh that stores in
// GLACIER_IR, which the list doesn't name, is refused, and the agent keeps
// running the config it had, which it doesn't replace in its baseline.
func TestOldSetupDefaultStorageClasses_RefreshRefusesGlacierIR(t *testing.T) {
	path := unparseableConfigHome(t, "")
	f := newFleetPull(t)
	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(oldSetupClasses...))), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test refresh 2318\n"})
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "300ms"))

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--min-interval", "100ms")
	waitFor(t, log, "backed up", func(s string) bool { return strings.Contains(s, "backup cycle complete") })
	saved := f.savedBaseline(t, "w1")

	f.publishSignedBeforeStrictKeys(t, "w1", strings.Replace(scanIntervalConfig(2, f.e.bucket, src, "300ms"),
		"s3_config:\n", "s3_config:\n  storage_class: GLACIER_IR\n", 1))
	waitFor(t, log, "refused v2", func(s string) bool {
		i := strings.Index(s, "config refresh refused; keeping last-good")
		return i >= 0 && strings.Contains(s[i:], "it stores in GLACIER_IR") && strings.Contains(s[i:], cycleLine)
	})
	stop()
	assert.NotContains(t, log.String(), "adopted new config", "v2 isn't adopted")
	assert.Equal(t, saved, f.savedBaseline(t, "w1"), "nor saved as the baseline")
}

// TestOldSetupDefaultStorageClasses_StartupFallsBackToLastGood pins the
// #2318 review's round 4. With the six-class default an older setup wrote in
// the config file, a --config-url start saved the pulled config as the
// writer's baseline before it checked its class, then exited 2. So after a
// refused v2 that stores in GLACIER_IR, every start exited 2, the baseline
// v2, with nothing to fall back to: the writer was wedged until someone
// acted. A start checks the class before it saves, as a refresh does, and
// runs the last-good config, with the refusal in its heartbeat; a --once
// run fails for it with exit 1. Only a writer with no baseline exits 2.
func TestOldSetupDefaultStorageClasses_StartupFallsBackToLastGood(t *testing.T) {
	path := unparseableConfigHome(t, "")
	f := newFleetPull(t)
	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(oldSetupClasses...))), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test startup 2318\n"})

	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, "run 1, on v1: %s", out)
	saved := f.savedBaseline(t, "w1")

	f.publish(t, "w1", "w1", strings.Replace(f.config("w1", 2, "", src), "s3_config:\n",
		"s3_config:\n  storage_class: GLACIER_IR\n", 1))
	for run := 2; run <= 3; run++ {
		out, err = f.runOnce(t, "w1")
		require.Error(t, err, "run %d: --once fails while the published config is refused: %s", run, out)
		assert.Equal(t, 1, ExitCode(err), "run %d ran the last-good config, so it isn't a usage error: %v\n%s", run, err, out)
		// Round 5: the refusal names the version, and doesn't say the run
		// is refused, since it goes ahead on the last-good config.
		assert.Contains(t, err.Error(), "refusing config version 2: it stores in GLACIER_IR", "run %d", run)
		assert.NotContains(t, err.Error(), "refusing to run", "run %d", run)
		assert.Contains(t, out, "warning: refusing config version 2: it stores in GLACIER_IR", "run %d: stderr", run)
		assert.Contains(t, err.Error(), "this cycle ran the last config this writer adopted (version 1)", "run %d", run)
		assert.Equal(t, saved, f.savedBaseline(t, "w1"), "run %d: v2 isn't saved as the baseline", run)
		st := f.status(t, "w1")
		assert.Equal(t, 1, st.ConfigVersion, "run %d", run)
		assert.Contains(t, st.ConfigError, "refusing config version 2: it stores in GLACIER_IR", "run %d", run)
		assert.NotContains(t, st.ConfigError, "refusing to run", "run %d", run)
	}

	// A writer with no baseline has nothing to fall back to: exit 2.
	f.baselineDir = t.TempDir()
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "it stores in GLACIER_IR")
}

// TestOldSetupDefaultStorageClasses_ResumeChecksTheClassItKeeps pins the
// #2318 review's round 4, items 2 and 3. A resume stores the rest of an
// upload in the class it started in. upload --resume and create upload
// --resume of an upload started in GLACIER_IR are refused beside the
// six-class default an older setup wrote, and store nothing. One started in
// STANDARD resumes, though the file's default is GLACIER_IR: it was refused
// for the class it wouldn't use.
func TestOldSetupDefaultStorageClasses_ResumeChecksTheClassItKeeps(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := smallTree(t)
	for i, tc := range []struct {
		name, started, fileDefault string
		refused                    bool
	}{
		{"started in GLACIER_IR", "GLACIER_IR", "", true},
		{"started in STANDARD, the file's default GLACIER_IR", "STANDARD", "GLACIER_IR", false},
		// Nothing to resume: --resume starts a new upload, in the run's class.
		{"nothing to resume, the file's default GLACIER_IR", "", "GLACIER_IR", true},
	} {
		for _, create := range []bool{false, true} {
			cmdName := "upload --resume"
			if create {
				cmdName = "create upload --resume"
			}
			t.Run(cmdName+", "+tc.name, func(t *testing.T) {
				text := oldSetupFile(oldSetupClasses...)
				if tc.fileDefault != "" {
					text += "storage:\n    default_storage_class: " + tc.fileDefault + "\n"
				}
				require.NoError(t, os.WriteFile(path, []byte(floored(text)), 0o600))
				prefix := fmt.Sprintf("kept-class-2318-%d-%t-%d", i, create, time.Now().UnixNano())
				id := fmt.Sprintf("20261214-kept%d%t", i, create)
				abs, err := filepath.Abs(src)
				require.NoError(t, err)
				if tc.started != "" {
					require.NoError(t, resume.SaveState(&resume.UploadState{
						UploadID: id, StartTime: time.Now(), LastSave: time.Now(),
						SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
						StorageClass: tc.started, TotalFiles: 3, CompletedFiles: 1,
						Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeChunked},
					}))
					t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })
				}

				var out string
				if create {
					out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--ignore-budget")
				} else {
					out, err = e.upload(t, src, prefix, "--resume")
				}
				if tc.refused {
					require.Error(t, err, "a resume that stores in GLACIER_IR must be refused: %s", out)
					assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
					assert.Contains(t, err.Error(), "it stores in GLACIER_IR")
					assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
					return
				}
				require.NoError(t, err, "a resume that keeps STANDARD isn't refused for the file's default: %s", out)
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1, out)
				assert.Equal(t, id, ms[0].UploadID, "the upload is resumed, not started again")
			})
		}
	}
}

// TestOldSetupDefaultStorageClasses_RefreshChecksAReloadedBaseline pins the
// #2318 review's round 4, items 3 and 4, for a baseline another process
// saved (#1614). With the six-class default an older setup wrote in the
// config file, a reloaded baseline that stores in GLACIER_IR isn't run when
// the pulled config is refused: the agent keeps the config it runs, and its
// heartbeat says why each of the two can't run. The baseline's reason was
// dropped, so the heartbeat named only the pulled config's.
func TestOldSetupDefaultStorageClasses_RefreshChecksAReloadedBaseline(t *testing.T) {
	path := unparseableConfigHome(t, "")
	f := newFleetPull(t)
	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(oldSetupClasses...))), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test reload 2318\n"})
	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
	f.waitForStatus(t, log, "w1")

	// Another process saves version 3, which stores in GLACIER_IR.
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	pubPEM, err := os.ReadFile(f.pub)
	require.NoError(t, err)
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	require.NoError(t, err)
	control := fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, "w1"))
	v3 := []byte(floored(strings.Replace(f.config("w1", 3, "", src), "s3_config:\n", "s3_config:\n  storage_class: GLACIER_IR\n", 1)))
	require.Contains(t, string(v3), "storage_class: GLACIER_IR")
	store, err := fleet.NewBaselineStore(f.baselineDir)
	require.NoError(t, err)
	require.NoError(t, store.Save(fleet.Baseline{Control: control, WriterID: "w1", Version: 3, Config: v3,
		Signature: fleet.SignBoundConfig(priv, v3, "w1", control)}, pub))

	// The control prefix holds version 2: its save finds the newer baseline,
	// and the next refresh reloads it and refuses version 2 as a rollback.
	f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
	deadline := time.Now().Add(30 * time.Second)
	var hb map[string]any
	for {
		hb, err = f.readRawStatus("w1")
		if e, _ := hb["config_error"].(string); err == nil && strings.Contains(e, "the reloaded baseline (version 3) can't run either") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no heartbeat that says why the reloaded baseline can't run (last: %v, %v):\n%s", hb, err, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()

	assert.NotContains(t, log.String(), "running the config in this writer's reloaded baseline", "version 3 isn't run")
	assert.EqualValues(t, 1, hb["config_version"], "the agent keeps the config it runs")
	assert.Contains(t, hb["config_error"], "rollback", "the pulled config's reason")
	assert.Contains(t, hb["config_error"], "the reloaded baseline (version 3) can't run either: it stores in GLACIER_IR",
		"and the baseline's")
}

// TestOldSetupDefaultStorageClasses_ANewUploadInsteadOfAResume pins the
// #2318 review's round 5, item 1: a run that finds an upload to resume, and
// so skips the class in its first check, but starts a new upload instead,
// checks the new upload's class. Beside the six-class default an older setup
// wrote, with a file default of GLACIER_IR, each is refused, exit 2, and
// stores nothing:
//   - upload, whose resume of an interrupted upload is declined (no
//     terminal, so the prompt starts a fresh upload);
//   - upload --resume of a completed upload whose source changed since;
//   - create upload --resume --upload-id of one.
func TestOldSetupDefaultStorageClasses_ANewUploadInsteadOfAResume(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	refuseAll := oldSetupFile(oldSetupClasses...) + "storage:\n    default_storage_class: GLACIER_IR\n"
	refused := func(t *testing.T, out string, err error, prefix string, before []string) {
		t.Helper()
		require.Error(t, err, "a new upload in GLACIER_IR must be refused: %s", out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "refusing to upload: it stores in GLACIER_IR")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing may be stored")
	}

	t.Run("upload, its resume declined", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte(floored(refuseAll)), 0o600))
		src := smallTree(t)
		abs, err := filepath.Abs(src)
		require.NoError(t, err)
		prefix := fmt.Sprintf("declined-2318-%d", time.Now().UnixNano())
		id := fmt.Sprintf("20261214-declined%d", time.Now().UnixNano())
		require.NoError(t, resume.SaveState(&resume.UploadState{
			UploadID: id, StartTime: time.Now(), LastSave: time.Now(),
			SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
			StorageClass: "STANDARD", TotalFiles: 3, CompletedFiles: 1,
			Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeChunked},
		}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })
		out, err := e.upload(t, src, prefix)
		refused(t, out, err, prefix, nil)
	})

	for i, create := range []bool{false, true} {
		name := "upload --resume of a completed upload, changed since"
		if create {
			name = "create upload --resume --upload-id of a completed upload, changed since"
		}
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			prefix := fmt.Sprintf("superseded-2318-%d-%d", i, time.Now().UnixNano())
			src, id := completedWithLeftState(t, e, prefix)
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })
			newTonight(t, src)
			before := e.keys(t, prefix)
			require.NoError(t, os.WriteFile(path, []byte(floored(refuseAll)), 0o600))

			var out string
			var err error
			if create {
				out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--ignore-budget")
			} else {
				out, err = e.upload(t, src, prefix, "--resume")
			}
			refused(t, out, err, prefix, before)
		})
	}
}

// TestOldSetupDefaultStorageClasses_StartupWithNoRunnableBaseline pins the
// #2318 review's round 5: a --config-url start whose pulled config is
// refused for its class, and whose baseline stores in GLACIER_IR too, has
// nothing to fall back to. It exits 2, giving both reasons, and saves
// nothing over the baseline.
func TestOldSetupDefaultStorageClasses_StartupWithNoRunnableBaseline(t *testing.T) {
	path := unparseableConfigHome(t, "")
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test baseline 2318\n"})
	glacierIR := func(version int) string {
		return strings.Replace(f.config("w1", version, "", src), "s3_config:\n", "s3_config:\n  storage_class: GLACIER_IR\n", 1)
	}

	// v1 is adopted while the file has no list.
	f.publish(t, "w1", "w1", glacierIR(1))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, "run 1, on v1: %s", out)
	saved := f.savedBaseline(t, "w1")

	require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(oldSetupClasses...))), 0o600))
	f.publish(t, "w1", "w1", glacierIR(2))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing config version 2: it stores in GLACIER_IR")
	assert.Contains(t, err.Error(), "the last config this writer adopted (version 1) can't run either: it stores in GLACIER_IR")
	assert.Equal(t, saved, f.savedBaseline(t, "w1"), "v2 isn't saved as the baseline")
}
