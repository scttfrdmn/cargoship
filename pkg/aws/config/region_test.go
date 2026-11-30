package config

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// regionServer is a fake S3 (and KMS) endpoint for the #986 tests. It answers
// the way S3 does about regions: a request signed for a region other than the
// bucket's gets the status in wrongStatus with x-amz-bucket-region set. The
// Substrate emulator never sends that header, so it can't stand in here.
type regionServer struct {
	bucketRegion string // "" = every region is right
	wrongStatus  int    // answer to a wrong-region request; 0 = 301
	wrongCode    string // its error code; "" = PermanentRedirect
	headStatus   int    // answer to a right-region HeadBucket; 0 = 200
	noHeader     bool   // never send x-amz-bucket-region

	mu       sync.Mutex
	requests []seenRequest
}

type seenRequest struct {
	service, region, method, path, body string
}

var scopeRE = regexp.MustCompile(`Credential=[^/]+/\d{8}/([^/]+)/([^/]+)/aws4_request`)

func (s *regionServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := scopeRE.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, seenRequest{service: m[2], region: m[1], method: r.Method, path: r.URL.Path, body: string(body)})
	s.mu.Unlock()

	if m[2] == "kms" {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = w.Write([]byte(`{"KeyId":"arn:aws:kms:` + m[1] + `:111122223333:key/k","Plaintext":"cGxhaW4="}`))
		return
	}
	if !s.noHeader && s.bucketRegion != "" {
		w.Header().Set("x-amz-bucket-region", s.bucketRegion)
	}
	if s.bucketRegion != "" && m[1] != s.bucketRegion {
		status, code := s.wrongStatus, s.wrongCode
		if status == 0 {
			status = http.StatusMovedPermanently
		}
		if code == "" {
			code = "PermanentRedirect"
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>wrong region</Message></Error>`))
		}
		return
	}
	if r.Method == http.MethodHead {
		if s.headStatus != 0 {
			w.WriteHeader(s.headStatus)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bkt</Name><KeyCount>0</KeyCount></ListBucketResult>`))
}

func (s *regionServer) seen(service string) []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []seenRequest
	for _, r := range s.requests {
		if r.service == service {
			out = append(out, r)
		}
	}
	return out
}

func regionsOf(rs []seenRequest) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.region
	}
	return out
}

// isolateRegion points the SDK at srv (if any) with static credentials and
// clears every region source; each test then sets the one it is about.
func isolateRegion(t *testing.T, srv *httptest.Server) {
	t.Helper()
	if srv != nil {
		t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	} else {
		t.Setenv("AWS_ENDPOINT_URL", "")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDREGIONTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	for _, v := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
		t.Setenv(v, "")
	}
	t.Setenv("AWS_CONFIG_FILE", writeAWSConfig(t, ""))
}

func writeAWSConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestLoadRegionalConfig_ResolutionOrder pins the #986 order: flag, then the
// SDK chain (AWS_REGION, AWS_DEFAULT_REGION, the profile), then the bucket's
// own region, then us-east-1.
func TestLoadRegionalConfig_ResolutionOrder(t *testing.T) {
	const profiles = "[default]\nregion = ap-southeast-2\n[profile other]\nregion = sa-east-1\n"
	tests := []struct {
		name        string
		flag        string
		fileRegion  string // the config file's aws.region (#989)
		profileOpt  string
		env         map[string]string
		config      string
		bucket      string
		bucketIn    string // the fake bucket's region; "" = no server
		wantRegion  string
		wantSource  RegionSource
		wantLookups int
	}{
		{name: "flag beats the config file", flag: "eu-north-1", fileRegion: "eu-south-1",
			env: map[string]string{"AWS_REGION": "eu-central-1"}, wantRegion: "eu-north-1", wantSource: RegionFromFlag},
		{name: "AWS_REGION beats the config file", fileRegion: "eu-south-1",
			env: map[string]string{"AWS_REGION": "eu-central-1"}, bucket: "bkt", bucketIn: "eu-west-3",
			wantRegion: "eu-central-1", wantSource: RegionFromSDK},
		{name: "the profile's region beats the config file", fileRegion: "eu-south-1", config: profiles,
			bucket: "bkt", bucketIn: "eu-west-3", wantRegion: "ap-southeast-2", wantSource: RegionFromSDK},
		{name: "the config file when the SDK chain has no region", fileRegion: "eu-south-1",
			bucket: "bkt", bucketIn: "eu-west-3", wantRegion: "eu-south-1", wantSource: RegionFromConfigFile},
		{name: "flag beats env and profile", flag: "eu-north-1",
			env: map[string]string{"AWS_REGION": "eu-central-1"}, config: profiles, bucket: "bkt", bucketIn: "eu-west-3",
			wantRegion: "eu-north-1", wantSource: RegionFromFlag},
		{name: "AWS_REGION beats AWS_DEFAULT_REGION and the profile",
			env: map[string]string{"AWS_REGION": "eu-central-1", "AWS_DEFAULT_REGION": "ap-northeast-1"}, config: profiles,
			bucket: "bkt", bucketIn: "eu-west-3", wantRegion: "eu-central-1", wantSource: RegionFromSDK},
		{name: "AWS_DEFAULT_REGION beats the profile",
			env: map[string]string{"AWS_DEFAULT_REGION": "ap-northeast-1"}, config: profiles,
			bucket: "bkt", bucketIn: "eu-west-3", wantRegion: "ap-northeast-1", wantSource: RegionFromSDK},
		{name: "default profile's region", config: profiles, bucket: "bkt", bucketIn: "eu-west-3",
			wantRegion: "ap-southeast-2", wantSource: RegionFromSDK},
		{name: "AWS_PROFILE selects the profile's region", env: map[string]string{"AWS_PROFILE": "other"}, config: profiles,
			wantRegion: "sa-east-1", wantSource: RegionFromSDK},
		{name: "the Profile option selects the profile's region", profileOpt: "other", config: profiles,
			wantRegion: "sa-east-1", wantSource: RegionFromSDK},
		{name: "nothing configured: the bucket's region", bucket: "bkt", bucketIn: "eu-west-3",
			wantRegion: "eu-west-3", wantSource: RegionFromBucket, wantLookups: 1},
		{name: "nothing configured, no bucket: us-east-1",
			wantRegion: "us-east-1", wantSource: RegionFromDefault},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var srv *httptest.Server
			fake := &regionServer{bucketRegion: tt.bucketIn}
			if tt.bucketIn != "" {
				srv = httptest.NewServer(fake)
				defer srv.Close()
			}
			isolateRegion(t, srv)
			if tt.config != "" {
				t.Setenv("AWS_CONFIG_FILE", writeAWSConfig(t, tt.config))
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cfg, source, err := LoadRegionalConfig(context.Background(), RegionalConfigOptions{
				Region: tt.flag, ConfigRegion: tt.fileRegion, Profile: tt.profileOpt, Bucket: tt.bucket,
			})
			if err != nil {
				t.Fatalf("LoadRegionalConfig: %v", err)
			}
			if cfg.Region != tt.wantRegion || source != tt.wantSource {
				t.Fatalf("region %q from %q, want %q from %q", cfg.Region, source, tt.wantRegion, tt.wantSource)
			}
			// A configured region costs no request (#986).
			if got := len(fake.seen("s3")); got != tt.wantLookups {
				t.Fatalf("%d S3 requests while resolving, want %d", got, tt.wantLookups)
			}
		})
	}
}

// TestLookupBucketRegion covers the answers S3 gives a region lookup sent to
// us-east-1: the header on a 200, a 301 and a 403, and none at all.
func TestLookupBucketRegion(t *testing.T) {
	tests := []struct {
		name    string
		srv     *regionServer
		want    string
		wantErr bool
	}{
		{name: "bucket in us-east-1 (200)", srv: &regionServer{bucketRegion: "us-east-1"}, want: "us-east-1"},
		{name: "bucket elsewhere (301)", srv: &regionServer{bucketRegion: "eu-west-1"}, want: "eu-west-1"},
		{name: "no ListBucket permission (403)", srv: &regionServer{bucketRegion: "ap-south-1", wrongStatus: http.StatusForbidden, wrongCode: "AccessDenied"}, want: "ap-south-1"},
		{name: "403 in the right region still names it", srv: &regionServer{bucketRegion: "us-east-1", headStatus: http.StatusForbidden}, want: "us-east-1"},
		{name: "no header (emulators, other providers)", srv: &regionServer{}, wantErr: true},
		{name: "no header on an error", srv: &regionServer{bucketRegion: "eu-west-1", noHeader: true}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.srv)
			defer srv.Close()
			isolateRegion(t, srv)
			cfg, _, err := LoadRegionalConfig(context.Background(), RegionalConfigOptions{Region: "us-west-2"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := LookupBucketRegion(context.Background(), cfg, "bkt")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want an error, got region %q", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
			// The lookup is region-agnostic: it goes to us-east-1 whatever the
			// config says.
			if rs := tt.srv.seen("s3"); len(rs) != 1 || rs[0].region != DefaultRegion {
				t.Fatalf("lookup requests %v, want one signed for us-east-1", regionsOf(rs))
			}
		})
	}
}

func redirectClient(t *testing.T, srv *httptest.Server, region string, note io.Writer) (*s3.Client, aws.Config) {
	t.Helper()
	isolateRegion(t, srv)
	cfg, _, err := LoadRegionalConfig(context.Background(), RegionalConfigOptions{Region: region})
	if err != nil {
		t.Fatal(err)
	}
	return s3.NewFromConfig(cfg, WithBucketRegionRedirect(note)), cfg
}

// TestBucketRegionRedirect_FollowsOnceThenGoesDirect: a wrong configured region
// costs one redirected request, with one note; later requests for the bucket
// go straight to its region.
func TestBucketRegionRedirect_FollowsOnceThenGoesDirect(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	var note bytes.Buffer
	client, _ := redirectClient(t, srv, "us-west-2", &note)
	ctx := context.Background()

	if _, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("bkt")}); err != nil {
		t.Fatalf("first request should follow the redirect, got %v", err)
	}
	if got := regionsOf(fake.seen("s3")); strings.Join(got, ",") != "us-west-2,eu-west-1" {
		t.Fatalf("first request went to %v, want us-west-2 then the retry in eu-west-1", got)
	}
	for i := 0; i < 2; i++ {
		if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("bkt")}); err != nil {
			t.Fatalf("later request: %v", err)
		}
	}
	if got := regionsOf(fake.seen("s3")); strings.Join(got, ",") != "us-west-2,eu-west-1,eu-west-1,eu-west-1" {
		t.Fatalf("later requests went to %v, want straight to eu-west-1", got)
	}
	if n := strings.Count(note.String(), "Note:"); n != 1 || !strings.Contains(note.String(), "bucket bkt is in eu-west-1, not us-west-2") {
		t.Fatalf("want one note naming the bucket's region, got %q", note.String())
	}
	if got := ClientBucketRegion(client, "bkt"); got != "eu-west-1" {
		t.Fatalf("ClientBucketRegion = %q, want eu-west-1", got)
	}
	if got := ClientBucketRegion(client, "other"); got != "us-west-2" {
		t.Fatalf("ClientBucketRegion for an unredirected bucket = %q, want the configured us-west-2", got)
	}
}

// TestBucketRegionRedirect_ResendsTheBody: a redirected PutObject is resent
// whole in the bucket's region.
func TestBucketRegionRedirect_ResendsTheBody(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	client, _ := redirectClient(t, srv, "us-west-2", nil)

	_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String("bkt"), Key: aws.String("k"), Body: strings.NewReader("the payload"),
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	rs := fake.seen("s3")
	if len(rs) != 2 || rs[1].region != "eu-west-1" || !strings.Contains(rs[1].body, "the payload") {
		t.Fatalf("want the retry in eu-west-1 to carry the body, got %+v", rs)
	}
}

// TestBucketRegionRedirect_UnrewindableBody: a body that can't be resent keeps
// the original error, but the bucket's next request goes to the right region.
func TestBucketRegionRedirect_UnrewindableBody(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	client, _ := redirectClient(t, srv, "us-west-2", nil)
	ctx := context.Background()

	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write([]byte("streamed")); _ = pw.Close() }()
	_, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("bkt"), Key: aws.String("k"), Body: pr, ContentLength: aws.Int64(8),
	}, func(o *s3.Options) { o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired })
	if err == nil {
		t.Fatal("an unrewindable body can't be resent, so the redirect error should stand")
	}
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("bkt")}); err != nil {
		t.Fatalf("next request: %v", err)
	}
	if rs := fake.seen("s3"); rs[len(rs)-1].region != "eu-west-1" || len(rs) != 2 {
		t.Fatalf("want the next request straight to eu-west-1, got %v", regionsOf(rs))
	}
}

// TestBucketRegionRedirect_OnlyRegionErrors: only S3's wrong-region answers
// are followed. A 400 AuthorizationHeaderMalformed (a request signed for the
// wrong region) is one; a 403 naming the region is not, so it is not retried.
func TestBucketRegionRedirect_OnlyRegionErrors(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		code      string
		wantRetry bool
	}{
		{"301 PermanentRedirect", http.StatusMovedPermanently, "PermanentRedirect", true},
		{"400 AuthorizationHeaderMalformed", http.StatusBadRequest, "AuthorizationHeaderMalformed", true},
		{"400 other", http.StatusBadRequest, "InvalidRequest", false},
		{"403 AccessDenied", http.StatusForbidden, "AccessDenied", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &regionServer{bucketRegion: "eu-west-1", wrongStatus: tt.status, wrongCode: tt.code}
			srv := httptest.NewServer(fake)
			defer srv.Close()
			client, _ := redirectClient(t, srv, "us-west-2", nil)
			_, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("bkt")})
			retried := len(fake.seen("s3")) == 2
			if retried != tt.wantRetry {
				t.Fatalf("retried = %v (requests %v), want %v", retried, regionsOf(fake.seen("s3")), tt.wantRetry)
			}
			if tt.wantRetry && err != nil {
				t.Fatalf("followed redirect still failed: %v", err)
			}
			if !tt.wantRetry && err == nil {
				t.Fatal("want the error returned unchanged")
			}
		})
	}
}

// TestBucketRegionRedirect_RightRegionCostsNothing: with the right region
// configured, no request is repeated and no note is printed.
func TestBucketRegionRedirect_RightRegionCostsNothing(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	var note bytes.Buffer
	client, _ := redirectClient(t, srv, "eu-west-1", &note)
	if _, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("bkt")}); err != nil {
		t.Fatal(err)
	}
	if rs := fake.seen("s3"); len(rs) != 1 || note.Len() != 0 {
		t.Fatalf("requests %v, note %q; want one request and no note", regionsOf(rs), note.String())
	}
}

// TestFollowBucketRegion_KMS: once S3 is redirected to the bucket's region, a
// KMS client made with FollowBucketRegion signs for that region too; before
// that it uses its configured region.
func TestFollowBucketRegion_KMS(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	client, cfg := redirectClient(t, srv, "us-west-2", nil)
	kmsClient := kms.NewFromConfig(cfg, FollowBucketRegion(client, "bkt"))
	ctx := context.Background()
	decrypt := func() {
		t.Helper()
		if _, err := kmsClient.Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: []byte("blob")}); err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
	}

	decrypt()
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("bkt")}); err != nil {
		t.Fatal(err)
	}
	decrypt()
	if got := strings.Join(regionsOf(fake.seen("kms")), ","); got != "us-west-2,eu-west-1" {
		t.Fatalf("KMS requests signed for %s, want us-west-2 then eu-west-1 after the S3 redirect", got)
	}

	// A client without the redirect option leaves KMS alone.
	plain := s3.NewFromConfig(cfg)
	if o := kms.NewFromConfig(cfg, FollowBucketRegion(plain, "bkt")).Options(); o.Region != "us-west-2" {
		t.Fatalf("region %q", o.Region)
	}
	if got := ClientBucketRegion(plain, "bkt"); got != "us-west-2" {
		t.Fatalf("ClientBucketRegion of a plain client = %q, want its configured region", got)
	}
}

// TestGetOrCreateS3Client_FollowsRedirects: the cached clients upload and
// resume use follow wrong-region answers too.
func TestGetOrCreateS3Client_FollowsRedirects(t *testing.T) {
	fake := &regionServer{bucketRegion: "eu-west-1"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	isolateRegion(t, srv)
	ClearGlobalCache()
	t.Cleanup(ClearGlobalCache)

	client, err := GetOrCreateS3Client(context.Background(), "bkt", "us-west-2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String("bkt")}); err != nil {
		t.Fatalf("HeadBucket should follow the redirect: %v", err)
	}
	if got := ClientBucketRegion(client, "bkt"); got != "eu-west-1" {
		t.Fatalf("ClientBucketRegion = %q, want eu-west-1", got)
	}
}
