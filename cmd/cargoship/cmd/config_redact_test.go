package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// TestShowConfig_RedactsSecrets pins #1042. config --show printed
// aws.secret_access_key and aws.session_token verbatim, into terminals, logs
// and support tickets, while the troubleshooting docs said they were redacted.
func TestShowConfig_RedactsSecrets(t *testing.T) {
	const (
		secret  = "cargoshipTestSecretAccessKey"
		session = "cargoshipTestSessionToken"
	)
	path := filepath.Join(t.TempDir(), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"aws:\n  region: us-east-1\n  access_key_id: AKIACARGOSHIPTEST\n"+
			"  secret_access_key: "+secret+"\n  session_token: "+session+"\n"), 0o600))
	manager := config.NewManager()
	require.NoError(t, manager.LoadConfig(path))

	originalFormat := configFormat
	t.Cleanup(func() { configFormat = originalFormat })
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			configFormat = format
			var err error
			out := captureStdout(t, func() { err = showConfig(manager) })
			require.NoError(t, err)
			assert.NotContains(t, out, secret)
			assert.NotContains(t, out, session)
			assert.Contains(t, out, "[redacted]")
			assert.Contains(t, out, "AKIACARGOSHIPTEST", "the access key ID is not a secret")
			assert.Contains(t, out, "us-east-1")
		})
	}
	assert.Equal(t, secret, manager.GetConfig().AWS.SecretAccessKey, "printing must not change the loaded config")
}

// TestRedactedConfig_Fields pins which config keys config --show redacts
// (#1042): the credentials, and nothing a user needs to see to debug a setup.
func TestRedactedConfig_Fields(t *testing.T) {
	var secret []string
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			switch {
			case f.Type.Kind() == reflect.Struct:
				walk(f.Type)
			case f.Type.Kind() == reflect.String && isSecretKey(f):
				secret = append(secret, f.Name)
			}
		}
	}
	walk(reflect.TypeOf(config.Config{}))
	assert.ElementsMatch(t, []string{"SecretAccessKey", "SessionToken"}, secret)

	// An unset secret stays empty, so it isn't shown as set.
	got := redactedConfig(&config.Config{AWS: config.AWSConfig{Region: "r"}})
	assert.Empty(t, got.AWS.SecretAccessKey)
	assert.Empty(t, got.AWS.SessionToken)
	assert.Equal(t, "r", got.AWS.Region)
}
