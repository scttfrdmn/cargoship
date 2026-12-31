package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestScriptNestedModule runs complexity-ratchet.sh on a small repository
// with a nested module. A new if chain changed into one of the nested
// module's existing functions must be in that module's new-code report:
// golangci-lint filters the module's new code from inside it, with
// --path-prefix, and if its diff filter dropped the finding, only the
// baseline check would see the function, and not the if chain. It needs
// git, go and golangci-lint v2, so it is skipped with -short, and CI's Lint
// job runs it.
func TestScriptNestedModule(t *testing.T) {
	if testing.Short() {
		t.Skip("runs golangci-lint")
	}
	version, err := exec.Command("golangci-lint", "version", "--short").Output()
	if err != nil || !strings.HasPrefix(strings.TrimPrefix(string(version), "v"), "2.") {
		t.Skipf("no golangci-lint v2 on PATH (%q, %v)", version, err)
	}

	repo := t.TempDir()
	copyFile(t, filepath.Join("..", "complexity-ratchet.sh"), filepath.Join(repo, "scripts", "ci", "complexity-ratchet.sh"))
	copyFile(t, filepath.Join("..", "..", "..", ".golangci.yml"), filepath.Join(repo, ".golangci.yml"))
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sources {
		if !strings.HasSuffix(name, "_test.go") {
			copyFile(t, name, filepath.Join(repo, "scripts", "ci", "complexityratchet", name))
		}
	}
	writeFile(t, repo, "go.mod", "module example.com/trial\n\ngo 1.27\n")
	writeFile(t, repo, ".complexity-baseline", "# empty\n")
	writeFile(t, repo, "nested/go.mod", "module example.com/trial/nested\n\ngo 1.27\n")
	main := writeFile(t, repo, "nested/main.go", nestedMain(""))
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))

	if err := os.WriteFile(main, []byte(nestedMain(`	if n > 0 {
		if n > 1 {
			if n > 2 {
				if n > 3 {
					total++
				}
			}
		}
	}
`)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "scripts/ci/complexity-ratchet.sh", "--check", "--base", base)
	cmd.Dir = repo
	cmd.Env = withoutGit()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the ratchet: %v, want exit 1\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
	}
	for _, want := range []string{
		"FAIL: new or changed code is over a threshold: nested/main.go:9: `if n > 0` has complex nested blocks (complexity: 6) (nestif)",
		"FAIL: nested/main.go:work (line 7) is over the thresholds and isn't in the baseline: nestif complexity 6 (>= 5)",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, &stderr)
		}
	}
}

// nestedMain is the nested module's main.go, with body added to work.
func nestedMain(body string) string {
	return "package main\n\nfunc main() {\n\twork(3)\n}\n\n" +
		"func work(n int) int {\n\ttotal := 0\n" + body + "\treturn total\n}\n"
}

// copyFile copies a file, making its directory.
func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// git runs git in dir, with no hook and no signing, and returns its output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=trial", "-c", "user.email=trial@example.com",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = withoutGit()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// withoutGit is the environment without the GIT_ variables a hook sets,
// which would point git at the checkout running the test.
func withoutGit() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return env
}
