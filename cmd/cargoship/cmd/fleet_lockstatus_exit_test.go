package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// postureXML is what a fake S3 answers for one bucket's posture calls.
type postureXML struct {
	versioning string // GetBucketVersioning body
	lockStatus int    // GetObjectLockConfiguration status
	lock       string // ... and body
	lifeStatus int    // GetBucketLifecycleConfiguration status
	lifecycle  string // ... and body
}

func s3Error(code string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>` + code + `</Message></Error>`
}

const s3NS = ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`

var (
	// unprotected is a bucket with neither versioning nor Object Lock: CRITICAL.
	unprotected = postureXML{
		versioning: `<VersioningConfiguration` + s3NS + `/>`,
		lockStatus: http.StatusNotFound, lock: s3Error("ObjectLockConfigurationNotFoundError"),
		lifeStatus: http.StatusNotFound, lifecycle: s3Error("NoSuchLifecycleConfiguration"),
	}
	lockedWithRetention = `<ObjectLockConfiguration` + s3NS + `><ObjectLockEnabled>Enabled</ObjectLockEnabled>` +
		`<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>30</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
	abortMPURule = `<LifecycleConfiguration` + s3NS + `><Rule><ID>abort-mpu</ID><Filter><Prefix></Prefix></Filter>` +
		`<Status>Enabled</Status><AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation>` +
		`</AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>`
	versioned = `<VersioningConfiguration` + s3NS + `><Status>Enabled</Status></VersioningConfiguration>`
	// protected passes every check.
	protected = postureXML{versioning: versioned, lockStatus: http.StatusOK, lock: lockedWithRetention,
		lifeStatus: http.StatusOK, lifecycle: abortMPURule}
	// warnOnly is protected but has no abort-MPU rule: WARN.
	warnOnly = postureXML{versioning: versioned, lockStatus: http.StatusOK, lock: lockedWithRetention,
		lifeStatus: http.StatusNotFound, lifecycle: s3Error("NoSuchLifecycleConfiguration")}
	// unknownOnly can't read the Object Lock configuration: UNKNOWN.
	unknownOnly = postureXML{versioning: versioned, lockStatus: http.StatusForbidden, lock: s3Error("AccessDenied"),
		lifeStatus: http.StatusOK, lifecycle: abortMPURule}
)

// fakePostureS3 points the CLI at an S3 that answers the three read-only
// posture calls lock-status makes from p.
func fakePostureS3(t *testing.T, p postureXML) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		status, body := http.StatusOK, ""
		switch {
		case q.Has("versioning"):
			body = p.versioning
		case q.Has("object-lock"):
			status, body = p.lockStatus, p.lock
		case q.Has("lifecycle"):
			status, body = p.lifeStatus, p.lifecycle
		default:
			status, body = http.StatusNotImplemented, s3Error("NotImplemented")
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
}

func runLockStatus(t *testing.T, args ...string) (stdout string, err error) {
	t.Helper()
	c := NewFleetCmd()
	var out, errOut bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	c.SetArgs(append([]string{"lock-status", "s3://fleet-bucket/nas", "--region", "us-east-1"}, args...))
	err = c.Execute()
	return out.String(), err
}

// TestFleetLockStatus_ExitCodes pins #1308: lock-status exited 0 when it
// reported CRITICAL, so a cron or CI job checking the exit code never saw an
// unprotected fleet bucket.
func TestFleetLockStatus_ExitCodes(t *testing.T) {
	tests := []struct {
		name    string
		posture postureXML
		args    []string
		want    int
		names   []string // checks the error must name
	}{
		{name: "no versioning, no Object Lock", posture: unprotected, want: ExitError, names: []string{"versioning", "object-lock"}},
		{name: "no versioning, no Object Lock, --json", posture: unprotected, args: []string{"--json"}, want: ExitError,
			names: []string{"versioning", "object-lock"}},
		{name: "protected", posture: protected, want: ExitOK},
		{name: "WARN passes by default", posture: warnOnly, want: ExitOK},
		{name: "WARN fails with --fail-on warn", posture: warnOnly, args: []string{"--fail-on", "warn"}, want: ExitError,
			names: []string{"lifecycle-mpu"}},
		{name: "UNKNOWN passes by default", posture: unknownOnly, want: ExitOK},
		{name: "UNKNOWN fails with --fail-on unknown", posture: unknownOnly, args: []string{"--fail-on", "unknown"}, want: ExitError,
			names: []string{"object-lock"}},
		{name: "--fail-on warn takes UNKNOWN too", posture: unknownOnly, args: []string{"--fail-on", "warn"}, want: ExitError,
			names: []string{"object-lock"}},
		{name: "--fail-on unknown passes a WARN", posture: warnOnly, args: []string{"--fail-on", "unknown"}, want: ExitOK},
		{name: "protected with --fail-on warn", posture: protected, args: []string{"--fail-on", "warn"}, want: ExitOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakePostureS3(t, tc.posture)
			out, err := runLockStatus(t, tc.args...)
			if got := ExitCode(err); got != tc.want {
				t.Fatalf("exit code %d, want %d (err: %v)\n%s", got, tc.want, err, out)
			}
			for _, check := range tc.names {
				if !strings.Contains(err.Error(), check) {
					t.Errorf("error %q does not name the failing check %s", err, check)
				}
			}
			// The report is printed whatever the verdict; with --json stdout is
			// still the document alone.
			if strings.Contains(strings.Join(tc.args, " "), "--json") {
				var r fleet.ImmutabilityReport
				if jerr := json.Unmarshal([]byte(out), &r); jerr != nil || len(r.Findings) != 3 {
					t.Errorf("--json stdout is not the report (%v):\n%s", jerr, out)
				}
			} else if !strings.Contains(out, "Overall:") {
				t.Errorf("the table was not printed:\n%s", out)
			}
		})
	}
}

// TestFleetLockStatus_BadFailOn: an unknown --fail-on level is a usage error.
func TestFleetLockStatus_BadFailOn(t *testing.T) {
	fakePostureS3(t, protected)
	_, err := runLockStatus(t, "--fail-on", "sometimes")
	if !strings.Contains(errString(err), "--fail-on") {
		t.Fatalf("err = %v, want a --fail-on usage error", err)
	}
	if got := ExitCode(err); got != ExitUsage {
		t.Errorf("exit code %d, want %d", got, ExitUsage)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
