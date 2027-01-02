package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// v057Config is a config file as v0.57.0 wrote it: keys, and no format
// floor line. Its default_bucket, which v0.57.0's setup wrote and no release
// read, is refused since #3171, but the floor is checked first: a file
// without the line is refused for that alone.
const v057Config = "aws:\n  region: us-west-2\nstorage:\n  default_bucket: lab-archive\n"

// v057ReadConfig is v057Config with only the keys CargoShip reads.
const v057ReadConfig = "aws:\n  region: us-west-2\n"

// v057Home isolates the test as unparseableConfigHome does, and writes text
// to ~/.cargoship.yaml as it is, with no format floor line. It returns the
// file's path.
func v057Home(t *testing.T, text string) string {
	t.Helper()
	path := unparseableConfigHome(t, "")
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

// TestConfigFloor_AV057FileRefusesTheRun pins #3166 for the user config: a
// file v0.57.0 wrote sets keys and no format floor, and every command that
// reads it refuses to run, exit 1, with the floor's one message naming the
// file. It is no usage error: the file is one an older release wrote, not a
// mistake in it.
func TestConfigFloor_AV057FileRefusesTheRun(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3166\n"), 0o600))
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"upload", []string{"upload", src, "s3://b/p", "--quiet"}},
		{"sync", []string{"sync", src, "s3://b/p", "--quiet"}},
		{"ghostship run", []string{"ghostship", "run", src, "s3://b/p", "--writer-id", "w1", "--once"}},
		{"budget list", []string{"budget", "list"}},
		{"restore", []string{"restore", "s3://b/p/uploads/u1", t.TempDir(), "--all"}},
		{"estimate", []string{"estimate", src}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := v057Home(t, v057Config)
			out, err := runRoot(t, tc.args...)
			require.Error(t, err, "%s ran under a config file v0.57.0 wrote: %s", tc.name, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.False(t, errors.Is(err, ErrUsage), "a file an older release wrote is no usage error: %v", err)
			assert.True(t, errors.Is(err, floor.ErrBelow), "%v", err)
			assert.Contains(t, err.Error(), "refusing to run: ")
			assert.Contains(t, err.Error(), path+": "+floor.Message, "the refusal names the file")
		})
	}
}

// TestConfigFloor_ValidateReportsIt: `config --validate` and `config
// --show`, which are never refused, report a file v0.57.0 wrote with the
// floor's message, exit 1 as every other command's refusal of it, not as
// the usage error a mistake in the file is. Once the file carries the floor
// line, its unread key is refused (#3171), exit 2, and without it the file
// passes.
func TestConfigFloor_ValidateReportsIt(t *testing.T) {
	path := v057Home(t, v057Config)
	for _, args := range [][]string{{"config", "--validate"}, {"config", "--show"}} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v passed a file v0.57.0 wrote:\n%s", args, out)
		assert.NotContains(t, err.Error(), "refusing to run", "%v is how the file is found; it must not be refused", args)
		assert.Contains(t, err.Error()+out, path+": "+floor.Message)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.False(t, errors.Is(err, ErrUsage), "%v: a file an older release wrote is no usage error: %v", args, err)
	}

	require.NoError(t, os.WriteFile(path, []byte(floored(v057Config)), 0o600))
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, "the file with its floor line sets a key nothing reads:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "storage.default_bucket (line 4)")
	assert.NotContains(t, err.Error()+out, floor.Message)

	require.NoError(t, os.WriteFile(path, []byte(floored(v057ReadConfig)), 0o600))
	out, err = runRootAll(t, "config", "--validate")
	require.NoError(t, err, "the file with its floor line must validate:\n%s", out)
	assert.NotContains(t, out, floor.Message)
}

// TestConfigFloor_TheLineOrNoKeyRuns: a file with the floor line runs, and so
// does one that sets no key, which sets nothing an older release could have
// meant, so needs no floor (#3166).
func TestConfigFloor_TheLineOrNoKeyRuns(t *testing.T) {
	for name, text := range map[string]string{
		"the floor line":        floored(v057ReadConfig),
		"the floor line, first": config.FloorLine + "\n" + v057ReadConfig,
		"comments only":         "# my CargoShip settings\n",
		"empty":                 "",
	} {
		t.Run(name, func(t *testing.T) {
			v057Home(t, text)
			out, err := runRoot(t, "budget", "list")
			require.NoError(t, err, out)
		})
	}
}

// TestConfigFloor_ALaterFloorIsRefused: a file with a floor other than this
// release's is a later release's, which this one doesn't read: refused, exit
// 1, saying to upgrade.
func TestConfigFloor_ALaterFloorIsRefused(t *testing.T) {
	path := v057Home(t, v057Config+floor.Key+": v0.99\n")
	out, err := runRoot(t, "budget", "list")
	require.Error(t, err, "a later release's config file ran: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.True(t, errors.Is(err, floor.ErrNewer), "%v", err)
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "upgrade cargoship")
}

// v057Box is a fleet config as v0.57.0 wrote it: valid, and no format floor.
const v057Box = "id: box-1\nversion: 7\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n"

// TestFleetConfigFloor_AV057ConfigIsRefused pins #3166 for the fleet config:
// one without the format floor is refused with "fleet config: " and the
// floor's message, exit 1, wherever it is read: validate-config,
// sign-config (which signs nothing), run --config, and a pulled config.
func TestFleetConfigFloor_AV057ConfigIsRefused(t *testing.T) {
	want := "fleet config: " + floor.Message
	dir := t.TempDir()
	box := filepath.Join(dir, "box.yaml")
	require.NoError(t, os.WriteFile(box, []byte(v057Box), 0o600))

	out, err := runGhostship(t, "validate-config", box)
	require.Error(t, err, "validate-config passed a fleet config v0.57.0 wrote:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.True(t, errors.Is(err, floor.ErrBelow), "%v", err)
	assert.Contains(t, err.Error(), want)
	assert.Contains(t, err.Error(), box, "the refusal names the file")

	_, err = runGhostship(t, "config-keygen", "--out", dir)
	require.NoError(t, err)
	out, err = runGhostship(t, "sign-config", box, "--key", filepath.Join(dir, "config-signing-private.pem"),
		"--config-url", "s3://my-bucket/nas")
	require.Error(t, err, "sign-config signed a fleet config v0.57.0 wrote:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), want)
	assert.NoFileExists(t, box+".sig", "nothing is signed")

	unparseableConfigHome(t, "") // an endpoint nothing listens on: a run past the check can't reach AWS
	out, err = runGhostship(t, "run", "--config", box, "--once", "--ignore-budget")
	require.Error(t, err, "run --config ran a fleet config v0.57.0 wrote:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), want)

	p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
	_, err = p.plan([]byte(v057Box), fleet.ConfigSignature{})
	require.Error(t, err, "a pulled fleet config v0.57.0 wrote was adopted")
	assert.Contains(t, err.Error(), want)

	// The same config with the line is valid.
	require.NoError(t, os.WriteFile(box, []byte(floored(v057Box)), 0o600))
	out, err = runGhostship(t, "validate-config", box, "--strict")
	require.NoError(t, err, out)
	assert.Contains(t, out, "OK: config is valid")
}

// TestFleetConfigFloor_ALaterFloorIsRefused: a fleet config with another
// release's floor is refused, exit 1, saying to upgrade.
func TestFleetConfigFloor_ALaterFloorIsRefused(t *testing.T) {
	box := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(box, []byte(v057Box+floor.Key+": v0.99\n"), 0o600))
	out, err := runGhostship(t, "validate-config", box)
	require.Error(t, err, "validate-config passed a later release's fleet config:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.True(t, errors.Is(err, floor.ErrNewer), "%v", err)
	assert.Contains(t, err.Error(), "fleet config: ")
}

// TestGhostshipInit_ConfigCarriesTheFloor: the config `ghostship init`
// writes carries the format floor line, so it validates, under --strict, and
// signs as it is (#3166).
func TestGhostshipInit_ConfigCarriesTheFloor(t *testing.T) {
	keyDir := t.TempDir()
	_, err := runGhostship(t, "config-keygen", "--out", keyDir)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "bundle")
	text, err := runGhostship(t, "init", "s3://backups/nas", "--writer-id", "lab-nas-1",
		"--public-key", filepath.Join(keyDir, "config-signing-public.pem"), "--out", out)
	require.NoError(t, err, text)

	cfg := filepath.Join(out, "config.yaml")
	data, err := os.ReadFile(cfg)
	require.NoError(t, err)
	var floorLine bool
	for _, line := range strings.Split(string(data), "\n") {
		floorLine = floorLine || line == config.FloorLine || strings.HasPrefix(line, config.FloorLine+" ")
	}
	assert.True(t, floorLine, "the config carries the floor line, at the top level:\n%s", data)
	parsed, unknown, err := unmarshalGhostshipConfig(data)
	require.NoError(t, err)
	assert.Empty(t, unknown)
	assert.Equal(t, floor.Mark, parsed.FormatFloor)

	text, err = runGhostship(t, "validate-config", cfg, "--strict")
	require.NoError(t, err, text)
	assert.Contains(t, text, "OK: config is valid")
	text, err = runGhostship(t, "sign-config", cfg, "--key", filepath.Join(keyDir, "config-signing-private.pem"),
		"--config-url", "s3://backups/nas")
	require.NoError(t, err, text)
	assert.FileExists(t, cfg+".sig")
}

// TestConfigPuller_AV057BaselineIsRefusedByTheFloor pins #3166 review round
// 2: after an upgrade, the config a writer last adopted, saved in its
// baseline, is v0.57.0's, with no format floor. The baseline is local state,
// which the floor refuses as the rest: refused, so the agent exits 1,
// naming the baseline file and saying what to do, remove it, after which
// the next pull adopts the signed config as a first adoption does, with no
// check for a rollback against the removed one. It was refused as a
// baseline that records nothing trustworthy, saying every pulled config
// "can't be checked".
func TestConfigPuller_AV057BaselineIsRefusedByTheFloor(t *testing.T) {
	f := newBaselineFixture(t)
	f.save(t, 5, strings.TrimSuffix(baselineV5, config.FloorLine+"\n"), f.priv, "w1")
	ref, fallback, _, err := f.p.baseline()
	require.Error(t, err, "a baseline v0.57.0 saved was taken")
	assert.Nil(t, ref)
	assert.Nil(t, fallback)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), "the last config this writer adopted (version 5, saved in "+f.path()+"): fleet config: "+
		floor.Message, "the floor's refusal, naming the baseline file")
	assert.Contains(t, err.Error(), "remove "+f.path()+": the next pull then adopts the signed config as a first adoption "+
		"does, with no check for a rollback against the removed one")
	assert.NotContains(t, err.Error(), "can't be checked for a rollback", "not the refusal of a damaged baseline")
	assert.NotContains(t, strings.ToLower(err.Error()), "untrusted")
	assert.NotContains(t, err.Error(), "trustworthy")
}

// TestValidateConfig_AV057BaselineSaysToAddTheFloorLine pins #3166 review
// round 2: `validate-config --baseline FILE` of a FILE v0.57.0 wrote, a
// local copy of the deployed config, refuses it, exit 1, as every fleet
// config without the floor, naming the file and saying to add the floor
// line to that copy before comparing; with the line, it compares.
func TestValidateConfig_AV057BaselineSaysToAddTheFloorLine(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "deployed.yaml")
	next := filepath.Join(dir, "next.yaml")
	require.NoError(t, os.WriteFile(base, []byte(v057Box), 0o600))
	require.NoError(t, os.WriteFile(next, []byte(floored(strings.Replace(v057Box, "version: 7", "version: 8", 1))), 0o600))

	out, err := runGhostship(t, "validate-config", next, "--baseline", base)
	require.Error(t, err, "validate-config compared with a baseline v0.57.0 wrote:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), "baseline: fleet config: "+floor.Message+" ("+base+")")
	assert.Contains(t, err.Error(), "; to compare "+next+" with it, add the top-level line `format_floor: v0.58` to "+
		"that local copy, "+base+", first") // #3166 review round 9: through floor.WithWay

	require.NoError(t, os.WriteFile(base, []byte(floored(v057Box)), 0o600))
	out, err = runGhostship(t, "validate-config", next, "--baseline", base)
	require.NoError(t, err, out)
	assert.Contains(t, out, "OK: config is valid")
}
