package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConfigCmd(t *testing.T) {
	cmd := NewConfigCmd()
	require.NotNil(t, cmd)
	assert.Equal(t, "config", cmd.Use)
	assert.Equal(t, "Manage CargoShip configuration", cmd.Short)
	assert.NotEmpty(t, cmd.Long)
	assert.NotNil(t, cmd.RunE)

	// Test flags
	flags := cmd.Flags()
	assert.True(t, flags.HasFlags())

	fileFlag := flags.Lookup("file")
	require.NotNil(t, fileFlag)
	assert.Equal(t, "", fileFlag.DefValue)

	generateFlag := flags.Lookup("generate")
	require.NotNil(t, generateFlag)
	assert.Equal(t, "false", generateFlag.DefValue)

	editFlag := flags.Lookup("edit")
	require.NotNil(t, editFlag)
	assert.Equal(t, "false", editFlag.DefValue)

	validateFlag := flags.Lookup("validate")
	require.NotNil(t, validateFlag)
	assert.Equal(t, "false", validateFlag.DefValue)

	showFlag := flags.Lookup("show")
	require.NotNil(t, showFlag)
	assert.Equal(t, "false", showFlag.DefValue)

	formatFlag := flags.Lookup("format")
	require.NotNil(t, formatFlag)
	assert.Equal(t, "yaml", formatFlag.DefValue)
}

func TestGenerateConfig(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := generateConfig()

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	// Verify output contains expected content
	assert.Contains(t, output, "# CargoShip Configuration Example")
	// #998: the hint names a new file, never the live config.
	assert.Contains(t, output, "cargoship config --generate > cargoship-example.yaml")
	assert.NotContains(t, output, "> ~/.cargoship.yaml")
}

func TestShowConfigJSON(t *testing.T) {
	// Save original configFormat
	originalFormat := configFormat
	defer func() { configFormat = originalFormat }()

	// Set format to JSON
	configFormat = "json"

	// Create a temporary config file with valid YAML
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, ".cargoship.yaml")

	validConfig := `
aws:
  region: us-east-1
  profile: default
storage:
  default_bucket: test-bucket
  default_storage_class: STANDARD
upload:
  max_concurrency: 10
  chunk_size: 64MB
metrics:
  enabled: true
  namespace: CargoShip/Test
logging:
  level: info
`

	err := os.WriteFile(configPath, []byte(floored(validConfig)), 0644)
	require.NoError(t, err)

	// Test with file that doesn't exist (manager should use defaults)
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	// Create a new manager and call showConfig
	// #2896: --show shows the keys the commands read, defaults here.
	err = showConfig(newShownConfig(&config.FileSettings{}, config.DefaultConfig().Magika))

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read and verify JSON output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	// Should be valid JSON
	var jsonData map[string]interface{}
	err = json.Unmarshal([]byte(output), &jsonData)
	assert.NoError(t, err)
}

func TestShowConfigUnsupportedFormat(t *testing.T) {
	// Save original configFormat
	originalFormat := configFormat
	defer func() { configFormat = originalFormat }()

	// Set unsupported format
	configFormat = "xml"

	// #2896: --show shows the keys the commands read.
	err := showConfig(shownConfig{})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported format: xml")
}

// Tests for individual functions work better than testing the full RunE
// due to global variable flag binding complexities

func TestRunConfigShowHelp(t *testing.T) {
	// Save original flag values
	originalGenerate := configGenerate
	originalShow := configShow
	originalValidate := configValidate
	originalEdit := configEdit
	defer func() {
		configGenerate = originalGenerate
		configShow = originalShow
		configValidate = originalValidate
		configEdit = originalEdit
	}()

	// Reset all flags
	configGenerate = false
	configShow = false
	configValidate = false
	configEdit = false

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	err := cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify help output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "Manage CargoShip configuration")
}

func TestValidateConfig(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	manager := config.NewManager()
	err := validateConfig(manager, false)

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify validation output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	assert.Contains(t, output, "✅ Configuration is valid!")
	assert.Contains(t, output, "Configuration Validation")
	assert.Contains(t, output, "AWS Configuration:")
	assert.Contains(t, output, "Storage Configuration:")
	// #3171: the sections no command reads, shown "(not read)" until then,
	// are refused in a file, so not shown.
	for _, unread := range []string{"Upload Configuration:", "Metrics Configuration:", "Logging Configuration:"} {
		assert.NotContains(t, output, unread)
	}
}

// Tests use real config.Manager for integration testing

func TestEditConfigNoEditor(t *testing.T) {
	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	originalVisual := os.Getenv("VISUAL")
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
		_ = os.Setenv("VISUAL", originalVisual)
	}()

	// Clear editor environment variables
	_ = os.Unsetenv("EDITOR")
	_ = os.Unsetenv("VISUAL")

	// Save original PATH to restore later
	originalPath := os.Getenv("PATH")
	defer func() { _ = os.Setenv("PATH", originalPath) }()

	// A PATH of one empty directory, so no editor is found. An empty PATH
	// is no longer one: the editor is looked up in /usr/bin:/bin then
	// (#2892 review round 7).
	_ = os.Setenv("PATH", t.TempDir())

	// editConfig creates the example config before it looks for an editor; keep
	// that out of the HOME every other test in the package shares, where it
	// became "the config in use" once commands read the file (#989).
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	err := editConfig()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no editor found")
}

func TestConfigFlagHandling(t *testing.T) {
	// Test flag state management
	cmd := NewConfigCmd()

	// Test setting flags
	_ = cmd.Flags().Set("generate", "true")
	_ = cmd.Flags().Set("format", "json")
	_ = cmd.Flags().Set("file", "/tmp/test.yaml")

	// Flags should be accessible
	generateFlag, _ := cmd.Flags().GetBool("generate")
	assert.True(t, generateFlag)

	formatFlag, _ := cmd.Flags().GetString("format")
	assert.Equal(t, "json", formatFlag)

	fileFlag, _ := cmd.Flags().GetString("file")
	assert.Equal(t, "/tmp/test.yaml", fileFlag)
}

func TestShowConfigYAML(t *testing.T) {
	// Save original configFormat
	originalFormat := configFormat
	defer func() { configFormat = originalFormat }()

	// Set format to YAML
	configFormat = "yaml"

	// Save original home directory behavior
	// Create temporary directory to act as home
	tempDir := t.TempDir()

	// Create mock config manager with default values
	// #2896: --show shows the keys the commands read, defaults here.

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	// Temporarily change HOME for this test
	originalHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tempDir)
	defer func() { _ = os.Setenv("HOME", originalHome) }()

	err := showConfig(newShownConfig(&config.FileSettings{}, config.DefaultConfig().Magika))

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	// Should contain YAML content
	assert.Contains(t, output, "aws:")
	assert.Contains(t, output, "region:")
	assert.Contains(t, output, "storage:")
	assert.Contains(t, output, "cost_control:") // #2896: upload: is read by nothing
}

func TestShowConfigYMLFormat(t *testing.T) {
	// Save original configFormat
	originalFormat := configFormat
	defer func() { configFormat = originalFormat }()

	// Test yml alias for yaml
	configFormat = "yml"

	tempDir := t.TempDir()
	originalHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tempDir)
	defer func() { _ = os.Setenv("HOME", originalHome) }()

	// #2896: --show shows the keys the commands read, defaults here.

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := showConfig(newShownConfig(&config.FileSettings{}, config.DefaultConfig().Magika))

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	// Should contain YAML content
	assert.Contains(t, output, "aws:")
}

// appendingEditor returns an editor for EDITOR or VISUAL that appends a
// comment line to the file it is given: a script in t.TempDir(). An editor
// that returns at once with the file unchanged, as true does, gets the
// quick-return warning instead of the success line (#2712), as an editor
// that runs on after it returns does; this one saves a change.
func appendingEditor(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the editor is a POSIX shell script")
	}
	editor := filepath.Join(t.TempDir(), "append-comment.sh")
	// The temporary directory can have a space in its path.
	require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nprintf '# edited by the test\\n' >> \"$1\"\n"), 0o700))
	return editor
}

func TestEditConfigWithEditor(t *testing.T) {
	t.Setenv("VISUAL", "") // #2892: VISUAL comes before EDITOR
	if testing.Short() {
		t.Skip("Skipping editor integration test in short mode")
	}

	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	originalConfigFile := configFile
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
		configFile = originalConfigFile
	}()

	// Create temp directory and config file
	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "test-config.yaml")
	configFile = testConfig

	// Create initial config content
	initialConfig := `aws:
  region: us-west-2
storage:
  default_storage_class: STANDARD
`
	err := os.WriteFile(testConfig, []byte(floored(initialConfig)), 0644)
	require.NoError(t, err)

	editor := appendingEditor(t)
	_ = os.Setenv("EDITOR", editor)

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err = editConfig()

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	assert.Contains(t, output, "Opening")
	assert.Contains(t, output, "with "+editor)
	assert.Contains(t, output, "✅ Configuration saved and validated successfully!")
}

func TestEditConfigCreatesNewFile(t *testing.T) {
	t.Setenv("VISUAL", "") // #2892: VISUAL comes before EDITOR
	if testing.Short() {
		t.Skip("Skipping editor integration test in short mode")
	}

	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	originalConfigFile := configFile
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
		configFile = originalConfigFile
	}()

	// Create temp directory for new config file
	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "new-config.yaml")
	configFile = testConfig

	_ = os.Setenv("EDITOR", appendingEditor(t))

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := editConfig()

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify file was created
	_, err = os.Stat(testConfig)
	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	assert.Contains(t, output, "Creating new configuration file")
	assert.Contains(t, output, "✅ Configuration saved and validated successfully!")
}

func TestEditConfigWithVISUALEditor(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping editor integration test in short mode")
	}

	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	originalVisual := os.Getenv("VISUAL")
	originalConfigFile := configFile
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
		_ = os.Setenv("VISUAL", originalVisual)
		configFile = originalConfigFile
	}()

	// Clear EDITOR but set VISUAL
	_ = os.Unsetenv("EDITOR")
	editor := appendingEditor(t)
	_ = os.Setenv("VISUAL", editor)

	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "visual-config.yaml")
	configFile = testConfig

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := editConfig()

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Read captured output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	assert.Contains(t, output, "Opening")
	assert.Contains(t, output, "with "+editor)
	assert.Contains(t, output, "✅ Configuration saved and validated successfully!")
}

func TestEditConfigInvalidConfiguration(t *testing.T) {
	t.Setenv("VISUAL", "") // #2892: VISUAL comes before EDITOR
	if testing.Short() {
		t.Skip("Skipping editor integration test in short mode")
	}

	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	originalConfigFile := configFile
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
		configFile = originalConfigFile
	}()

	// Create temp directory and invalid config file
	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "invalid-config.yaml")
	configFile = testConfig

	// Create invalid config content that will fail validation
	invalidConfig := `aws:
  region: invalid-region-that-should-fail
  totally_invalid_key: invalid_value
invalid_yaml: [unclosed bracket
`
	err := os.WriteFile(testConfig, []byte(invalidConfig), 0644)
	require.NoError(t, err)

	// Use 'true' command as a no-op editor for testing
	_ = os.Setenv("EDITOR", "true")

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err = editConfig()

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	// #1045: a config that fails validation after the edit is an error (it
	// used to print a warning and return nil, so the command exited 0).
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not valid")
	assert.Contains(t, err.Error(), testConfig)
	_, _ = io.Copy(io.Discard, r)
}

// Additional tests for runConfig function coverage improvement

func TestRunConfigWithGenerate(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// Set flag through command
	err := cmd.Flags().Set("generate", "true")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify generate output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "# CargoShip Configuration Example")
}

func TestRunConfigWithValidate(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// Set flag through command
	err := cmd.Flags().Set("validate", "true")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify validation output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "✅ Configuration is valid!")
}

func TestRunConfigWithShow(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// Set flags through command
	err := cmd.Flags().Set("show", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("format", "yaml")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify show output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "aws:")
}

func TestRunConfigWithEdit(t *testing.T) {
	t.Setenv("VISUAL", "") // #2892: VISUAL comes before EDITOR
	if testing.Short() {
		t.Skip("Skipping editor integration test in short mode")
	}

	// Save original environment
	originalEditor := os.Getenv("EDITOR")
	defer func() {
		_ = os.Setenv("EDITOR", originalEditor)
	}()

	// Set editor
	_ = os.Setenv("EDITOR", appendingEditor(t))

	// Create temp config file with initial content
	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "edit-test.yaml")
	initialConfig := `aws:
  region: us-west-2
storage:
  default_storage_class: STANDARD
`
	err := os.WriteFile(testConfig, []byte(floored(initialConfig)), 0644)
	require.NoError(t, err)

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// Set flags through command
	err = cmd.Flags().Set("edit", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("file", testConfig)
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify edit output
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "Opening")
	assert.Contains(t, output, "✅ Configuration saved and validated successfully!")
}

func TestRunConfigLoadConfigError(t *testing.T) {
	cmd := NewConfigCmd()
	// Set flags through command
	err := cmd.Flags().Set("validate", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("file", "/nonexistent/path/config.yaml")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Should return error when config loading fails, as the commands refuse
	// a file they can't read, exit 2 (#2616)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "the config file can't be read")
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
}

func TestRunConfigShowWithInvalidFile(t *testing.T) {
	cmd := NewConfigCmd()
	// Set flags through command
	err := cmd.Flags().Set("show", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("file", "/nonexistent/directory/config.yaml")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Should return error when config loading fails for show, as --validate
	// refuses it, exit 2 (#2616 review)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "the config file can't be read")
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
}

func TestRunConfigWithValidFileLoad(t *testing.T) {
	// Create a valid config file
	tempDir := t.TempDir()
	testConfig := filepath.Join(tempDir, "valid-config.yaml")
	validConfig := `aws:
  region: us-east-1
  profile: default
storage:
  default_storage_class: GLACIER_IR
`
	err := os.WriteFile(testConfig, []byte(floored(validConfig)), 0644)
	require.NoError(t, err)

	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// Set flags through command
	err = cmd.Flags().Set("show", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("file", testConfig)
	require.NoError(t, err)
	err = cmd.Flags().Set("format", "yaml")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	assert.NoError(t, err)

	// Verify output contains configuration (even if merged with defaults)
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.Contains(t, output, "aws:")
	// The configuration system merges with defaults, so just verify structure
	assert.Contains(t, output, "region:")
	assert.Contains(t, output, "storage:")
}

func TestRunConfigFlagPrecedence(t *testing.T) {
	// Capture stdout
	originalStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := NewConfigCmd()
	// #1651: --generate used to take precedence and drop --show and
	// --validate without a word. It is now a usage error that runs neither.
	err := cmd.Flags().Set("generate", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("show", "true")
	require.NoError(t, err)
	err = cmd.Flags().Set("validate", "true")
	require.NoError(t, err)

	err = cmd.RunE(cmd, []string{})

	// Restore stdout
	_ = w.Close()
	os.Stdout = originalStdout

	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.Contains(t, err.Error(), "--validate, --show")

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	assert.NotContains(t, output, "# CargoShip Configuration Example")
	assert.NotContains(t, output, "✅ Configuration is valid!")
}

// TestShowConfigYAMLIsReadOnly pins #891: `config --show` must print the config,
// never write it. It used to call SaveConfig, which re-marshalled the struct
// over ~/.cargoship.yaml and silently deleted comments and every key the struct
// doesn't model — including the documented cost_control budget block. That
// block is refused since #3171; cost_control's keys the commands read stand
// in for it here, and a file --show refuses is left as it was too.
func TestShowConfigYAMLIsReadOnly(t *testing.T) {
	originalFormat := configFormat
	defer func() { configFormat = originalFormat }()
	configFormat = "yaml"

	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".cargoship.yaml")
	original := "# my comment\naws:\n  region: eu-west-1 # keep\ncost_control:\n  require_live_pricing: true\n" +
		"  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n"
	require.NoError(t, os.WriteFile(path, []byte(floored(original)), 0o600))

	originalFile := configFile
	t.Cleanup(func() { configFile = originalFile })
	configFile = path
	shown, err := readShownConfig(config.NewManager())
	require.NoError(t, err)

	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	showErr := showConfig(shown)
	_ = w.Close()
	os.Stdout = stdout
	require.NoError(t, showErr)
	var out bytes.Buffer
	_, _ = out.ReadFrom(r)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, floored(original), string(after), "config --show must not modify the config file")
	assert.Contains(t, out.String(), "region: eu-west-1", "the effective config must still be printed")

	refused := "# my comment\naws:\n  region: eu-west-1 # keep\ncost_control:\n  enabled: true\n  max_budget: 10000.0\n"
	require.NoError(t, os.WriteFile(path, []byte(floored(refused)), 0o600))
	_, err = readShownConfig(config.NewManager())
	require.ErrorIs(t, err, config.ErrUnreadKeys)
	after, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, floored(refused), string(after), "a refused config --show must not modify the config file")

	// And it must not create one where none existed.
	require.NoError(t, os.Remove(path))
	os.Stdout = w // closed pipe: output is irrelevant here
	configFile = ""
	if shown, err := readShownConfig(config.NewManager()); err == nil {
		_ = showConfig(shown)
	}
	os.Stdout = stdout
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "config --show must not create ~/.cargoship.yaml")
}
