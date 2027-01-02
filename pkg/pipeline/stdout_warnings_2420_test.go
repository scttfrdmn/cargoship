package pipeline

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stdoutReportLines are the lines of pkg/pipeline that start like a warning
// but are a command's report, printed on stdout with the rest of it, by
// file and format string. Each says why.
var stdoutReportLines = map[string]string{
	// PrintShardBalance's status line, between its "Status:" label and the
	// per-shard table: the balance report's own output, not a warning about
	// the run.
	"rebalance.go: \"⚠️  IMBALANCED\\n\"": "the shard balance report's status",
}

// warningPrefixes are how a warning's format string starts.
var warningPrefixes = []string{"Warning", "⚠️", "Failed"}

// TestPipelineWarnings_AreNotOnStdout pins #2420: pkg/pipeline printed a run's
// warnings on stdout with fmt.Printf, among them a failed partial-manifest
// save, a failed cleanup and a listing a resume couldn't make. A script that
// reads a run's output read them as output (--json was safe, as the CLI
// points stdout at stderr for it). Each warning is on stderr now. This walks
// the package's source for a print to stdout (fmt.Print, Printf, Println,
// fmt.Fprint* on os.Stdout, or infof) whose format string starts as a warning
// does, so a new one is caught too; stdoutReportLines holds the report lines
// that start so. Since #2815 a print to stdout is termsafe.Print, Printf or
// Println, or a write to termsafe.Stdout(), and the walk knows them too.
func TestPipelineWarnings_AreNotOnStdout(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	used := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			format, ok := stdoutFormat(call)
			if !ok || !startsAsWarning(format) {
				return true
			}
			key := name + ": " + format
			if _, ok := stdoutReportLines[key]; ok {
				used[key] = true
				return true
			}
			t.Errorf("%s prints a warning on stdout, %s; print it on stderr (fmt.Fprintf(termsafe.Stderr(), ...)), or "+
				"add it to stdoutReportLines if it is report output", fset.Position(call.Pos()), format)
			return true
		})
	}
	for key := range stdoutReportLines {
		assert.True(t, used[key], "stdoutReportLines holds %s, which no longer prints", key)
	}
}

// stdoutFormat is the format string of call, quoted as in the source, when
// call prints on stdout: fmt.Print, Printf or Println, termsafe.Print, Printf
// or Println, fmt.Fprint* on os.Stdout or termsafe.Stdout(), or a pipeline's
// infof. A format joined with + is its first part.
func stdoutFormat(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	args := call.Args
	switch {
	case sel.Sel.Name == "infof":
	case (isIdent(sel.X, "fmt") || isIdent(sel.X, "termsafe")) &&
		(sel.Sel.Name == "Print" || sel.Sel.Name == "Printf" || sel.Sel.Name == "Println"):
	case isIdent(sel.X, "fmt") && strings.HasPrefix(sel.Sel.Name, "Fprint") && len(args) > 0 && isStdout(args[0]):
		args = args[1:]
	default:
		return "", false
	}
	if len(args) == 0 {
		return "", false
	}
	first := args[0]
	for {
		bin, ok := first.(*ast.BinaryExpr)
		if !ok || bin.Op != token.ADD {
			break
		}
		first = bin.X
	}
	lit, ok := first.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	return lit.Value, true
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// isStdout reports whether e is os.Stdout, or termsafe.Stdout() or a
// termsafe.Raw of it.
func isStdout(e ast.Expr) bool {
	if call, ok := e.(*ast.CallExpr); ok {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !isIdent(sel.X, "termsafe") {
			return false
		}
		switch {
		case sel.Sel.Name == "Stdout" && len(call.Args) == 0:
			return true
		case sel.Sel.Name == "Raw" && len(call.Args) == 1:
			return isStdout(call.Args[0])
		}
		return false
	}
	sel, ok := e.(*ast.SelectorExpr)
	return ok && isIdent(sel.X, "os") && sel.Sel.Name == "Stdout"
}

// startsAsWarning reports whether quoted, a string literal as in the source,
// starts, after any newlines or spaces, with one of warningPrefixes.
func startsAsWarning(quoted string) bool {
	s, err := strconv.Unquote(quoted)
	if err != nil {
		return false
	}
	s = strings.TrimLeft(s, "\n ")
	for _, p := range warningPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// TestPipelineWarnings_OnStderr pins #2420 for the warnings a test can
// reach cheaply: a partial manifest a failed run that keeps what it stored
// couldn't save, a periodic partial-manifest save that failed, a completed
// upload's local state that couldn't be deleted or marked completed, and a
// partial manifest a completed upload couldn't delete. Each was on stdout.
func TestPipelineWarnings_OnStderr(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// A directory, not empty, where the upload's state file goes, so its state
	// can't be deleted, read or saved. (A file in the state directory's place
	// isn't enough: on Windows a removal under it finds nothing to remove.)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".cargoship", "state", "20261215-u2420.json", "x"), 0o700))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	refusing := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1})

	for _, tc := range []struct {
		name  string
		warns []string
		run   func(p *Pipeline)
	}{
		{"a failed run's partial manifest", []string{"failed to save the partial manifest for resume"}, func(p *Pipeline) {
			p.config.EnablePartialManifest = true
			p.keepResumeState(context.Background(), false)
		}},
		{"a periodic partial-manifest save", []string{"Failed to save partial manifest"}, func(p *Pipeline) {
			p.periodicSave(context.Background())
		}},
		{"a completed upload's local state",
			[]string{"⚠️  Warning: the local resume state of upload 20261215-u2420 couldn't be removed: ",
				"⚠️  Warning: the local resume state of upload 20261215-u2420 couldn't be marked completed either: "},
			func(p *Pipeline) { p.deleteLocalState() }},
		{"a completed upload's partial manifest", []string{"Failed to delete partial manifest"}, func(p *Pipeline) {
			p.config.EnablePartialManifest, p.config.UseRealS3, p.config.S3Client = true, true, refusing
			p.config.S3Bucket, p.config.S3Prefix = "b", "p"
			p.manifestBuilder = struct{}{} // set, as once a partial manifest is written
			p.deletePartialManifest(context.Background())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{UploadID: "20261215-u2420", EnableLocalState: true}
			p := &Pipeline{config: cfg, uploadState: NewUploadState(cfg), progress: &ProgressTracker{}}
			stdout, stderr := captureStdio(t, tc.warns[len(tc.warns)-1], func(<-chan struct{}) { tc.run(p) })
			for _, w := range tc.warns {
				assert.NotContains(t, stdout, w, "the warning is on stdout")
				assert.Contains(t, stderr, w, "no warning on stderr")
			}
		})
	}
}
