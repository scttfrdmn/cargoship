package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jsonCommands returns the path, without the root's name, of every runnable
// command under root that takes --json, its own or a parent's persistent
// one.
func jsonCommands(root *cobra.Command) []string {
	var paths []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		if c.Runnable() && (c.Flags().Lookup("json") != nil || c.InheritedFlags().Lookup("json") != nil) {
			paths = append(paths, strings.TrimPrefix(c.CommandPath(), root.Name()+" "))
		}
	}
	walk(root)
	sort.Strings(paths)
	return paths
}

// oneJSONDocument returns an error unless s is exactly one JSON value, with
// nothing but white space around it.
func oneJSONDocument(s string) error {
	dec := json.NewDecoder(strings.NewReader(s))
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	if err := dec.Decode(&v); !errors.Is(err, io.EOF) {
		return errors.New("more than one JSON document, or text after it")
	}
	return nil
}

// runSplit runs the root command with args and returns what it wrote to
// stdout (os.Stdout and cobra's out writer) and to stderr, apart.
func runSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	var osOut string
	osErr := captureStderr(t, func() {
		osOut = captureStdout(t, func() {
			root := NewRootCmd(&out)
			root.SetArgs(args)
			root.SetOut(&out)
			root.SetErr(&errOut)
			err = root.Execute()
		})
	})
	return osOut + out.String(), osErr + errOut.String(), err
}

// TestJSONFlag_StdoutIsOneDocument pins #1649: under --json, stdout must be one
// JSON document a script can parse, or nothing when the command fails. It
// walks every command that takes --json, so a new one needs a case here.
// `cost budget set --json` printed "✅ Budget set for project", and `cost
// benchmark-compare --chart --json` printed its ASCII chart before the JSON.
// Commands that need S3 run against a fake that refuses every request, so
// they check the failure path; the rest succeed offline.
func TestJSONFlag_StdoutIsOneDocument(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1649\n"), 0o600))
	const url = "s3://b/p/uploads/20261206-a1b2c3d4"
	budget := []string{"budget", "set", "p1", "--cost", "5"}
	// No entry matches offline, so a change by hand checks the failure path.
	entry := []string{"p1", "--upload", "u", "--location", "s3://b/p", "--class", "STANDARD", "--at", "2026-01-31", "--note", "why"}
	reattribute := append([]string{"--to", "p2"}, entry...)
	type jsonCase struct {
		before []string // run first, without --json
		args   []string
		ok     bool // the command succeeds offline, so stdout holds its document
		usage  bool // --json is refused: exit 2, nothing on stdout
		help   bool // a group: it prints its help, as it does without --json
	}
	cases := map[string]jsonCase{
		"alerts config":                 {ok: true},
		"budget entry close":            {before: budget, args: entry},
		"budget entry reattribute":      {before: budget, args: reattribute},
		"cost budget entry":             {help: true},
		"cost budget entry close":       {before: budget, args: entry},
		"cost budget entry reattribute": {before: budget, args: reattribute},
		"budget list":                   {before: budget, ok: true},
		"budget reconcile":              {before: budget, ok: true},
		"budget status":                 {before: budget, args: []string{"p1"}, ok: true},
		"cost budget":                   {help: true},
		"cost benchmark-compare":        {args: []string{"--size-gb", "10", "--files", "100"}, ok: true},
		"cost budget list":              {before: budget, ok: true},
		"cost budget reconcile":         {before: budget, ok: true},
		"cost budget release":           {before: budget, args: []string{"up-1"}, usage: true},
		"cost budget remove":            {before: budget, args: []string{"p1"}, usage: true},
		"cost budget set":               {args: []string{"p1", "--cost", "5"}, usage: true},
		"cost budget status":            {before: budget, args: []string{"p1"}, ok: true},
		"cost burnrate":                 {},
		"cost estimate":                 {args: []string{"--size", "1GB"}, ok: true},
		"cost exhaustion":               {args: []string{"--budget", "100"}},
		"cost forecast":                 {},
		"cost history":                  {ok: true},
		"cost pricing":                  {ok: true},
		"cost project":                  {args: []string{"p1"}},
		"cost projects":                 {ok: true},
		"cost report":                   {ok: true},
		"cost summary":                  {args: []string{"--git-commit", "abc123"}},
		"cost upload":                   {args: []string{url}},
		"dataset diff":                  {args: []string{"s3://b/p", "--dataset-id", "d", "--from", "1", "--to", "2"}},
		"dataset list":                  {args: []string{"s3://b/p"}},
		"dataset versions":              {args: []string{"s3://b/p", "--dataset-id", "d"}},
		"dvc stages":                    {args: []string{url}},
		"dvc status":                    {args: []string{src, url}},
		"fleet lock-status":             {args: []string{"s3://b/p"}, ok: true}, // access denied is UNKNOWN, exit 0
		"fleet status":                  {args: []string{"s3://b/p"}},
		"info":                          {args: []string{url}},
		"lifecycle tag-existing":        {args: []string{"s3://b/p"}},
		"list":                          {args: []string{url}},
		"restore":                       {args: []string{url, t.TempDir(), "--all"}},
		"sync":                          {args: []string{src, "s3://b/p", "--ignore-budget"}},
		"upload":                        {args: []string{src, "s3://b/p", "--ignore-budget", "--tracing"}},
	}
	leaves := jsonCommands(NewRootCmd(&bytes.Buffer{}))
	for _, path := range leaves {
		tc, found := cases[path]
		if !found {
			t.Errorf("%q takes --json and has no case here", path)
			continue
		}
		t.Run(path, func(t *testing.T) {
			configHome(t, "")
			if tc.before != nil {
				_, stderr, err := runSplit(t, tc.before...)
				require.NoError(t, err, stderr)
			}
			args := append(strings.Fields(path), tc.args...)
			stdout, stderr, err := runSplit(t, append(args, "--json")...)
			switch {
			case tc.help:
				require.NoError(t, err, stderr)
				assert.Contains(t, stdout, "Available Commands:")
				return
			case tc.usage:
				require.Error(t, err, "--json was accepted:\n%s", stdout)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.Empty(t, strings.TrimSpace(stdout))
				return
			case tc.ok:
				require.NoError(t, err, "stderr:\n%s", stderr)
			}
			if err != nil && strings.TrimSpace(stdout) == "" {
				return // a failure with nothing on stdout; the error is on stderr
			}
			assert.NoError(t, oneJSONDocument(stdout), "stdout isn't one JSON document (err: %v):\n%s", err, stdout)
		})
	}
	for path := range cases {
		assert.Contains(t, leaves, path, "a case for a command that takes no --json")
	}
}

// TestJSONFlag_RefusedWhereItCantHold pins #1649's two refusals: `cost
// benchmark-compare --chart` draws text, so with --json it's a usage error
// rather than a chart before the document, and `cost budget set`, `remove`
// and `release`, which inherit cost's --json and print no document, refuse it
// as `budget set --json` does.
func TestJSONFlag_RefusedWhereItCantHold(t *testing.T) {
	for _, args := range [][]string{
		{"cost", "benchmark-compare", "--size-gb", "10", "--files", "100", "--chart", "--json"},
		{"cost", "budget", "set", "p1", "--cost", "5", "--json"},
		{"cost", "budget", "remove", "p1", "--json"},
		{"cost", "budget", "release", "up-1", "--json"},
		{"budget", "set", "p1", "--cost", "5", "--json"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			configHome(t, "")
			stdout, _, err := runSplit(t, args...)
			require.Error(t, err, "accepted:\n%s", stdout)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Empty(t, strings.TrimSpace(stdout))
		})
	}
}
