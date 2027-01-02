package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShowConfig_PrintsNoSecret pins #1042. config --show printed
// aws.secret_access_key and aws.session_token verbatim, into terminals, logs
// and support tickets, while the troubleshooting docs said they were redacted.
// #1042 redacted them. Since #2896 --show prints only the keys the commands
// read, and no command reads a credential from the file. Since #3171 --show
// refuses a file that sets a key nothing reads, exit 2, naming each key and
// printing no value.
func TestShowConfig_PrintsNoSecret(t *testing.T) {
	const (
		secret  = "cargoshipTestSecretAccessKey"
		session = "cargoshipTestSessionToken"
	)
	isolatedHome(t)
	path := filepath.Join(t.TempDir(), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored(
		"aws:\n  region: us-east-1\n  access_key_id: AKIACARGOSHIPTEST\n"+
			"  secret_access_key: "+secret+"\n  session_token: "+session+"\n")), 0o600))

	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			out, err := runRootAll(t, "config", "--show", "--file", path, "--format", format)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			all := out + err.Error()
			for _, key := range []string{"aws.access_key_id (line 3)", "aws.secret_access_key (line 4)",
				"aws.session_token (line 5)"} {
				assert.Contains(t, err.Error(), key)
			}
			for _, value := range []string{"AKIACARGOSHIPTEST", secret, session} {
				assert.NotContains(t, all, value, "a refusal printed a credential")
			}
		})
	}
}

// TestShownConfig_HoldsNoCredential pins #1042 for #2896's --show: it prints
// the keys the commands read, none of which is a credential, so it redacts
// nothing. A key added to it that looks like one fails here: redact it.
func TestShownConfig_HoldsNoCredential(t *testing.T) {
	words := []string{"secret", "token", "password", "passwd", "private_key", "api_key", "credential"}
	var walk func(prefix string, rt reflect.Type)
	walk = func(prefix string, rt reflect.Type) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if f.Type.Kind() == reflect.Struct {
				walk(prefix+name+".", f.Type)
				continue
			}
			key := strings.ToLower(prefix + name + " " + f.Name)
			for _, w := range words {
				assert.NotContains(t, key, w)
				assert.NotContains(t, key, strings.ReplaceAll(w, "_", ""))
			}
		}
	}
	walk("", reflect.TypeOf(shownConfig{}))
}
