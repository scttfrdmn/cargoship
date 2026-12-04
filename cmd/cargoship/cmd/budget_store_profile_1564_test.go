package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// signingKey is the access key ID and service a SigV4 Authorization header
// signs with.
var signingKey = regexp.MustCompile(`Credential=([^/]+)/\d{8}/[^/]+/([^/]+)/aws4_request`)

// keyRecordingS3 is a stand-in S3 endpoint that records the access key ID each
// S3 request was signed with. It answers a ListObjectsV2 with an empty listing
// and anything else 404 NoSuchKey: an empty budget store.
type keyRecordingS3 struct {
	mu   sync.Mutex
	reqs []signedReq
}

type signedReq struct{ method, path, key string }

func (f *keyRecordingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	if m := signingKey.FindStringSubmatch(r.Header.Get("Authorization")); m != nil && m[2] == "s3" {
		f.mu.Lock()
		f.reqs = append(f.reqs, signedReq{method: r.Method, path: r.URL.Path, key: m[1]})
		f.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/xml")
	if r.URL.Query().Get("list-type") == "2" {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>budget-bkt</Name>` +
			`<Prefix>team/</Prefix><KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`))
		return
	}
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
	}
}

func (f *keyRecordingS3) seen() []signedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]signedReq(nil), f.reqs...)
}

// TestBudgetStore_SignedWithTheConfiguredProfile pins #1564: an s3:// budget
// store's client was built afresh with profile "", so it read and wrote the
// store with the default credential chain (here the environment's
// AKIDCONFIGTEST), whatever aws.profile the config file set, while the
// command's other clients used that profile. Every command that loads the cost
// manager reads the store with the credentials its other clients use: the
// research profile's AKIDRESEARCH.
func TestBudgetStore_SignedWithTheConfiguredProfile(t *testing.T) {
	for _, args := range [][]string{
		{"budget", "status", "p1564"}, // loadCostManagerAt
		{"alerts", "config"},          // loadCostManager, as the upload and sync gates
		{"cost", "projects"},          // newSpendManager
		{"cost", "burnrate"},          // loadCostManagerWithRegion
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			configHome(t, "aws:\n  profile: research\n")
			fake := &keyRecordingS3{}
			srv := httptest.NewServer(fake)
			t.Cleanup(srv.Close)
			t.Setenv("AWS_ENDPOINT_URL", srv.URL)
			profiles := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(profiles, []byte("[profile research]\nregion = ap-south-1\n"+
				"aws_access_key_id = AKIDRESEARCH\naws_secret_access_key = secret\n"), 0o600))
			t.Setenv("AWS_CONFIG_FILE", profiles)
			t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://budget-bkt/team")

			out, err := runWithConfig(t, args...)
			reqs := fake.seen()
			require.NotEmpty(t, reqs, "no budget store request; err %v, output:\n%s", err, out)
			for _, r := range reqs {
				assert.Equal(t, "AKIDRESEARCH", r.key, "%s %s: signed with another key than aws.profile's", r.method, r.path)
			}
		})
	}
}
