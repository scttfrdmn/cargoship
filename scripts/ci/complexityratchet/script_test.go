package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// overThreshold is a function over nestif's threshold: one if chain of
// complexity 6, on the function's third line.
const overThreshold = `func deep(n int) int {
	total := 0
	if n > 0 {
		if n > 1 {
			if n > 2 {
				if n > 3 {
					total++
				}
			}
		}
	}
	return total
}
`

// TestScript runs complexity-ratchet.sh on a small repository: a root module
// that holds only the script and this program, and a nested module. Each
// case changes the repository after its first commit, then runs the script
// against that commit. It needs git, go and golangci-lint v2, so it is
// skipped with -short, and CI's Lint job runs it.
func TestScript(t *testing.T) {
	if testing.Short() {
		t.Skip("runs golangci-lint")
	}
	version, err := exec.Command("golangci-lint", "version", "--short").Output()
	if err != nil || !strings.HasPrefix(strings.TrimPrefix(string(version), "v"), "2.") {
		t.Skipf("no golangci-lint v2 on PATH (%q, %v)", version, err)
	}

	tests := []struct {
		name     string
		files    map[string]string // written after the first commit
		wantCode int
		want     []string // each in the output
	}{
		{
			// golangci-lint filters the nested module's new code from inside
			// it, with --path-prefix. If its diff filter dropped the finding,
			// only the baseline check would see the function.
			name:     "a new if chain in a nested module's function",
			files:    map[string]string{"nested/main.go": nestedMain(true)},
			wantCode: 1,
			want: []string{
				"FAIL: new or changed code is over a threshold: nested/main.go:9: `if n > 0` has complex nested blocks (complexity: 6) (nestif)",
				"FAIL: nested/main.go:work (line 7) is over the thresholds and isn't in the baseline: nestif total 6 (a chain >= 5)",
			},
		},
		{
			// Nothing builds testdata, so the script must not list its files
			// as ones no configuration builds.
			name:     "a testdata directory at the root",
			files:    map[string]string{"testdata/deep.go": "package deep\n\n" + overThreshold},
			wantCode: 0,
			want:     []string{"Complexity ratchet OK: 0 functions over the thresholds"},
		},
		{
			// git quotes a name that isn't plain ASCII unless asked not to.
			name:     "a file no configuration builds, with a name that isn't ASCII",
			files:    map[string]string{"café_plan9.go": "package trial\n"},
			wantCode: 2,
			want:     []string{"café_plan9.go: no configuration the ratchet measures builds it"},
		},
		{
			name:     "a nolint comment and new code in a file with a name that isn't ASCII",
			files:    map[string]string{"café.go": "package trial\n\n//nolint:gocognit // trial\n" + overThreshold},
			wantCode: 1,
			want: []string{
				"hides the function from the ratchet: café.go:3: //nolint:gocognit // trial",
				"FAIL: new or changed code is over a threshold: café.go:6: `if n > 0` has complex nested blocks (complexity: 6) (nestif)",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, base := trialRepo(t)
			for name, content := range tt.files {
				writeFile(t, repo, name, content)
			}
			cmd := exec.Command("bash", "scripts/ci/complexity-ratchet.sh", "--check", "--base", base)
			cmd.Dir = repo
			cmd.Env = withoutGit()
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			code := 0
			var exit *exec.ExitError
			if err := cmd.Run(); errors.As(err, &exit) {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tt.wantCode {
				t.Fatalf("the ratchet exits %d, want %d:\n%s", code, tt.wantCode, &out)
			}
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the output lacks %q:\n%s", want, &out)
				}
			}
		})
	}
}

// trialRepo makes the repository TestScript runs the script in, commits it,
// and returns its directory and the commit.
func trialRepo(t *testing.T) (repo, base string) {
	t.Helper()
	repo = t.TempDir()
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
	writeFile(t, repo, "nested/main.go", nestedMain(false))
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	return repo, strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
}

// nestedMain is the nested module's main.go, with an if chain of nestif
// complexity 6 added to work if chain is set.
func nestedMain(chain bool) string {
	body := ""
	if chain {
		body = "\tif n > 0 {\n\t\tif n > 1 {\n\t\t\tif n > 2 {\n\t\t\t\tif n > 3 {\n\t\t\t\t\ttotal++\n\t\t\t\t}\n\t\t\t}\n\t\t}\n\t}\n"
	}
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
// which would point git at the checkout running the test. It keeps the
// network block (#3235): the trial modules require nothing and the script
// sets GOTOOLCHAIN=local, so its go build and go list fetch nothing.
func withoutGit() []string {
	return testenv.Environ(func(name string) bool { return strings.HasPrefix(name, "GIT_") })
}
