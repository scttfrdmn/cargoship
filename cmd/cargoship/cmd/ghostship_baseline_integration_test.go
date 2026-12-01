//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// fleetPull drives signed config-over-S3 against the emulator in-process: an
// operator signing key, and `ghostship run --config-url ... --once` as a
// restart of the agent each time.
type fleetPull struct {
	e         *uploadEmulator
	priv, pub string
	base      string
}

func newFleetPull(t *testing.T) *fleetPull {
	t.Helper()
	e := newUploadEmulator(t)
	dir := t.TempDir()
	out, err := runGhostship(t, "config-keygen", "--out", dir)
	require.NoError(t, err, out)
	return &fleetPull{e: e, priv: filepath.Join(dir, "config-signing-private.pem"),
		pub: filepath.Join(dir, "config-signing-public.pem"), base: "nas"}
}

// publish signs cfgYAML as the operator would for writer signedFor, and
// uploads it to the control prefix of writer publishedAs. The two differ only
// when a test replays one writer's config to another.
func (f *fleetPull) publish(t *testing.T, signedFor, publishedAs, cfgYAML string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfgYAML), 0o600))
	out, err := runGhostship(t, "sign-config", path, "--key", f.priv,
		"--config-url", "s3://"+f.e.bucket+"/"+f.base, "--writer-id", signedFor)
	require.NoError(t, err, out)
	cp := fleet.ControlPrefix(f.base, publishedAs)
	for key, file := range map[string]string{fleet.ConfigKey(cp): path, fleet.ConfigSigKey(cp): path + ".sig"} {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		_, err = f.e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(f.e.bucket),
			Key: aws.String(key), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
}

// publishUnbound uploads cfgYAML for writer with an old-format signature, over
// the bytes alone, as sign-config wrote before #1027.
func (f *fleetPull) publishUnbound(t *testing.T, writer, cfgYAML string) {
	t.Helper()
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	sig, err := fleet.SignConfigBytes(priv, []byte(cfgYAML)).Marshal()
	require.NoError(t, err)
	cp := fleet.ControlPrefix(f.base, writer)
	for key, data := range map[string][]byte{fleet.ConfigKey(cp): []byte(cfgYAML), fleet.ConfigSigKey(cp): sig} {
		_, err := f.e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(f.e.bucket),
			Key: aws.String(key), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
}

// runOnce starts the agent for one cycle, as cron or a container restart does.
func (f *fleetPull) runOnce(t *testing.T, writerID string) (string, error) {
	t.Helper()
	return runGhostship(t, "run", "--config-url", "s3://"+f.e.bucket+"/"+f.base, "--public-key", f.pub,
		"--writer-id", writerID, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir())
}

// status reads writer's heartbeat.
func (f *fleetPull) status(t *testing.T, writerID string) fleet.WriterStatus {
	t.Helper()
	obj, err := f.e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/" + writerID))})
	require.NoError(t, err)
	defer func() { _ = obj.Body.Close() }()
	data, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	var st fleet.WriterStatus
	require.NoError(t, json.Unmarshal(data, &st))
	return st
}

func boxConfig(writerID string, version int, extra string, paths ...string) string {
	s := fmt.Sprintf("id: box-%s\nwriter_id: %s\nversion: %d\n%ss3_config:\n  bucket: BUCKET\nwatch_paths:\n", writerID, writerID, version, extra)
	for _, p := range paths {
		s += "  - path: " + p + "\n"
	}
	return s
}

func (f *fleetPull) config(writerID string, version int, extra string, paths ...string) string {
	return string(bytes.ReplaceAll([]byte(boxConfig(writerID, version, extra, paths...)), []byte("BUCKET"), []byte(f.e.bucket)))
}

func sourcePaths(st fleet.WriterStatus) []string {
	var out []string
	for _, s := range st.Sources {
		out = append(out, s.Path)
	}
	return out
}

// TestGhostshipRun_RestartRefusesScopeWidening pins #1027: the scope-widening
// check compared against a baseline held in memory only, so --once (cron) and
// every container restart adopted a widening config without
// allow_scope_expansion.
func TestGhostshipRun_RestartRefusesScopeWidening(t *testing.T) {
	f := newFleetPull(t)
	src1 := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	src2 := writeSourceTree(t, map[string]string{"secret.txt": "cargoship-test secret\n"})

	f.publish(t, "w1", "w1", f.config("w1", 1, "", src1))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	require.Equal(t, 1, f.status(t, "w1").ConfigVersion)

	// v2 adds a watch path without allow_scope_expansion.
	f.publish(t, "w1", "w1", f.config("w1", 2, "", src1, src2))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a restart must not adopt a widening config:\n%s", out)
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion, "the agent must keep the config it trusted")
	assert.Contains(t, st.ConfigError, "scope")
	assert.Equal(t, []string{src1}, sourcePaths(st), "the new path must not be backed up")

	// With allow_scope_expansion it is adopted, across a restart too.
	f.publish(t, "w1", "w1", f.config("w1", 3, "allow_scope_expansion: true\n", src1, src2))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	st = f.status(t, "w1")
	assert.Equal(t, 3, st.ConfigVersion)
	assert.Empty(t, st.ConfigError)
	assert.ElementsMatch(t, []string{src1, src2}, sourcePaths(st))
}

// TestGhostshipRun_RefusesVersionRollback: an older signed config, replayed
// into the control prefix, is refused rather than adopted.
func TestGhostshipRun_RefusesVersionRollback(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})

	f.publish(t, "w1", "w1", f.config("w1", 5, "", src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	f.publish(t, "w1", "w1", f.config("w1", 3, "", src))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a rollback must be refused:\n%s", out)
	st := f.status(t, "w1")
	assert.Equal(t, 5, st.ConfigVersion)
	assert.Contains(t, st.ConfigError, "version 3")
}

// TestGhostshipRun_RefusesAnotherWritersConfig: the signature covered only the
// config bytes, so with one key per fleet anyone who could write a control
// prefix could hand writer w1 the config signed for w2.
func TestGhostshipRun_RefusesAnotherWritersConfig(t *testing.T) {
	f := newFleetPull(t)
	src1 := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	src2 := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test b\n"})

	f.publish(t, "w1", "w1", f.config("w1", 1, "", src1))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	// w2's config, a higher version that widens with allow_scope_expansion,
	// copied under w1's control prefix.
	f.publish(t, "w2", "w1", f.config("w2", 9, "allow_scope_expansion: true\n", src1, src2))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "w1 must not adopt w2's config:\n%s", out)
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion)
	assert.Equal(t, []string{src1}, sourcePaths(st))
	assert.Contains(t, st.ConfigError, "w2")
}

// TestGhostshipRun_FirstStartWithABadConfigStillFails: with no baseline there
// is nothing trusted to fall back to.
func TestGhostshipRun_FirstStartWithABadConfigStillFails(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	f.publish(t, "w2", "w1", f.config("w2", 1, "", src))
	out, err := f.runOnce(t, "w1")
	require.Error(t, err, out)
	_, herr := f.e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/w1"))})
	assert.Error(t, herr, "nothing may run: no heartbeat")
}

// TestGhostshipRun_OldFormatSignatureMigration: a config signed before #1027
// still runs, with a warning, until the writer adopts a bound one; after that
// an old-format config is refused, so the unbound replay is closed for good.
func TestGhostshipRun_OldFormatSignatureMigration(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})

	f.publishUnbound(t, "w1", f.config("w1", 1, "", src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Contains(t, out, "old format")
	assert.Equal(t, 1, f.status(t, "w1").ConfigVersion)

	f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "old format")
	assert.Equal(t, 2, f.status(t, "w1").ConfigVersion)

	f.publishUnbound(t, "w1", f.config("w1", 3, "", src))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	st := f.status(t, "w1")
	assert.Equal(t, 2, st.ConfigVersion)
	assert.Contains(t, st.ConfigError, "isn't bound")
}
