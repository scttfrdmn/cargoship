package cmd

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// fakeRegionS3 is a stand-in S3 endpoint for the #986 tests. It records the
// region each request was signed for (the SigV4 credential scope) and answers
// the way real S3 does about regions: a request signed for a region other than
// the bucket's gets a 301 PermanentRedirect carrying x-amz-bucket-region. The
// Substrate emulator has no notion of a bucket's region (it never sends that
// header), so these tests need their own endpoint.
//
// A request in the right region gets 200 for HeadBucket and 403 AccessDenied
// for everything else, which ends each command quickly. The tests only look at
// which region the requests went to.
type fakeRegionS3 struct {
	bucketRegion string // "" = no region checks and no header

	mu      sync.Mutex
	regions []string // signing region of each S3 request, in arrival order
}

var credentialScope = regexp.MustCompile(`Credential=[^/]+/\d{8}/([^/]+)/([^/]+)/aws4_request`)

func (f *fakeRegionS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := credentialScope.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil || m[2] != "s3" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	region := m[1]
	f.mu.Lock()
	f.regions = append(f.regions, region)
	f.mu.Unlock()

	if f.bucketRegion != "" {
		w.Header().Set("x-amz-bucket-region", f.bucketRegion)
		if region != f.bucketRegion {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMovedPermanently)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PermanentRedirect</Code>` +
					`<Message>The bucket you are attempting to access must be addressed using the specified endpoint.</Message></Error>`))
			}
			return
		}
	}
	isHeadBucket := r.Method == http.MethodHead && strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0
	if isHeadBucket {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
	}
}

func (f *fakeRegionS3) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.regions...)
}

// regionEnv points the SDK at srv with static credentials and clears every
// region source, so each test sets exactly the one it is about. The test gets
// a data directory of its own (isolateDataHome).
func regionEnv(t *testing.T, srv *httptest.Server) {
	t.Helper()
	isolateDataHome(t)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDREGIONTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "")
	empty := filepath.Join(t.TempDir(), "aws-config")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", empty)
	// No CargoShip config file either: its aws.region and aws.profile are read
	// ahead of the SDK chain (#989).
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	// upload's S3 clients are cached per bucket and region for the process; a
	// cached one would still point at an earlier test's (closed) server.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// regionCommands are the data commands a user runs on the Quick Start path and
// around it. Each reaches S3 for the bucket "bkt" without a --region flag.
func regionCommands(t *testing.T) map[string][]string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("region test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const upload = "s3://bkt/archives/uploads/20261130-120000-abcd1234"
	return map[string][]string{
		"upload":   {"upload", src, "s3://bkt/archives", "--quiet"},
		"sync":     {"sync", src, "s3://bkt/archives", "--quiet"},
		"info":     {"info", upload},
		"verify":   {"verify", upload},
		"list":     {"list", "--bucket", "bkt", "--prefix", "archives", "--upload-id", "20261130-120000-abcd1234"},
		"download": {"download", upload, t.TempDir()},
		"restore":  {"restore", upload, t.TempDir(), "--all"},
		"delete":   {"delete", "--bucket", "bkt", "--prefix", "archives", "--upload-id", "20261130-120000-abcd1234", "--yes"},
	}
}

func runRegionCmd(t *testing.T, args []string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := NewRootCmd(&out)
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

// TestRegion_SDKChainIsHonoured is the #986 regression: with no --region flag,
// every data command must sign its S3 requests for the region the SDK chain
// gives (AWS_REGION, AWS_DEFAULT_REGION, the profile), not a baked-in default.
func TestRegion_SDKChainIsHonoured(t *testing.T) {
	sources := []struct {
		name   string
		region string
		set    func(t *testing.T, region string)
	}{
		{"AWS_REGION", "eu-central-1", func(t *testing.T, r string) { t.Setenv("AWS_REGION", r) }},
		{"AWS_DEFAULT_REGION", "ap-northeast-1", func(t *testing.T, r string) { t.Setenv("AWS_DEFAULT_REGION", r) }},
		{"profile region", "ap-southeast-2", func(t *testing.T, r string) {
			p := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(p, []byte("[default]\nregion = "+r+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AWS_CONFIG_FILE", p)
		}},
	}
	for _, src := range sources {
		for name, args := range regionCommands(t) {
			t.Run(src.name+"/"+name, func(t *testing.T) {
				fake := &fakeRegionS3{}
				srv := httptest.NewServer(fake)
				defer srv.Close()
				regionEnv(t, srv)
				src.set(t, src.region)

				out, _ := runRegionCmd(t, args)
				seen := fake.seen()
				if len(seen) == 0 {
					t.Fatalf("%s made no S3 request; output:\n%s", name, out)
				}
				for i, r := range seen {
					if r != src.region {
						t.Fatalf("request %d of %s was signed for %s, want %s from %s (all: %v)",
							i, name, r, src.region, src.name, seen)
					}
				}
			})
		}
	}
}

// TestRegion_BucketRegionWhenNothingConfigured: with no flag, env or profile
// region, the commands use the bucket's own region (S3's x-amz-bucket-region
// answer), not a guess.
func TestRegion_BucketRegionWhenNothingConfigured(t *testing.T) {
	for name, args := range regionCommands(t) {
		t.Run(name, func(t *testing.T) {
			fake := &fakeRegionS3{bucketRegion: "eu-west-3"}
			srv := httptest.NewServer(fake)
			defer srv.Close()
			regionEnv(t, srv)

			out, err := runRegionCmd(t, args)
			seen := fake.seen()
			if len(seen) < 2 {
				t.Fatalf("%s made %d S3 requests (%v), want the region lookup and then the command's own; output:\n%s",
					name, len(seen), seen, out)
			}
			for i, r := range seen[1:] {
				if r != "eu-west-3" {
					t.Fatalf("request %d of %s was signed for %s, want the bucket's eu-west-3 (all: %v)", i+1, name, r, seen)
				}
			}
			if isRegionRedirectErr(err) {
				t.Fatalf("%s failed on a region redirect: %v", name, err)
			}
		})
	}
}

// TestRegion_MismatchIsFollowed: when the configured region (flag or env) is not
// the bucket's, S3's 301 is followed once to the bucket's region, with a note,
// rather than failing the command.
func TestRegion_MismatchIsFollowed(t *testing.T) {
	for _, how := range []string{"flag", "env"} {
		for name, args := range regionCommands(t) {
			t.Run(how+"/"+name, func(t *testing.T) {
				fake := &fakeRegionS3{bucketRegion: "eu-west-1"}
				srv := httptest.NewServer(fake)
				defer srv.Close()
				regionEnv(t, srv)
				if how == "flag" {
					args = append(append([]string(nil), args...), "--region", "us-west-2")
				} else {
					t.Setenv("AWS_REGION", "us-west-2")
				}

				out, err := runRegionCmd(t, args)
				seen := fake.seen()
				if len(seen) < 2 || seen[0] != "us-west-2" {
					t.Fatalf("%s: want a first request in the configured us-west-2 and then the redirect; got %v; output:\n%s",
						name, seen, out)
				}
				if last := seen[len(seen)-1]; last != "eu-west-1" {
					t.Fatalf("%s: last request signed for %s, want the bucket's eu-west-1 (all: %v)", name, last, seen)
				}
				if isRegionRedirectErr(err) {
					t.Fatalf("%s failed on the region redirect instead of following it: %v", name, err)
				}
			})
		}
	}
}

// redirectStatusRe matches the SDK's rendering of an HTTP 301 response
// ("StatusCode: 301"), not a bare "301" anywhere in the text: an upload ID such
// as 20261203-643018be contains "301" and made the assertion flaky (#1404).
var redirectStatusRe = regexp.MustCompile(`\bStatusCode: 301\b`)

// isRegionRedirectErr reports whether err is S3's region redirect (an HTTP 301
// or a PermanentRedirect), as opposed to any error whose text happens to
// contain the digits 301.
func isRegionRedirectErr(err error) bool {
	if err == nil {
		return false
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusMovedPermanently {
		return true
	}
	msg := err.Error()
	return redirectStatusRe.MatchString(msg) || strings.Contains(msg, "PermanentRedirect")
}

// TestIsRegionRedirectErr pins #1404: an error that merely contains "301" (an
// upload ID, a byte count) is not a redirect.
func TestIsRegionRedirectErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"upload ID containing 301", errors.New("upload 20261203-643018be failed: no such bucket"), false},
		{"byte count containing 301", errors.New("wrote 13015 bytes, then: connection reset"), false},
		{"SDK 301 rendering", errors.New("operation error S3: HeadObject, https response error StatusCode: 301, RequestID: x"), true},
		{"PermanentRedirect code", errors.New("api error PermanentRedirect: The bucket you are attempting to access must be addressed using the specified endpoint"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRegionRedirectErr(tt.err); got != tt.want {
				t.Errorf("isRegionRedirectErr(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
