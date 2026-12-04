package cost

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNewStoreForSpec_UsesTheCommandsAWSConfig pins #1564: an s3:// store's
// client was loaded afresh with the default chain and profile "", ignoring the
// aws.Config the command passed in, with its profile's credentials. The store
// now signs with those credentials.
//
// AWS_ENDPOINT_URL points the default chain at the same fake, so the client
// built the old way reaches no real endpoint either; it has no credentials
// (the test binary's environment is isolated) and fails before sending.
func TestNewStoreForSpec_UsesTheCommandsAWSConfig(t *testing.T) {
	var (
		mu   sync.Mutex
		auth []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>budget-bkt</Name>` +
			`<KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	config.ClearGlobalCache()
	t.Cleanup(config.ClearGlobalCache)

	awsCfg := aws.Config{
		Region:       "ap-south-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDCOMMAND", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
	}
	store, err := newStoreForSpec(context.Background(), "s3://budget-bkt/team", awsCfg)
	require.NoError(t, err)
	_, _, err = store.Load()
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, auth, "the store sent no request")
	for _, a := range auth {
		assert.True(t, strings.Contains(a, "Credential=AKIDCOMMAND/"), "signed %q, want the command's credentials", a)
		assert.Contains(t, a, "/ap-south-1/s3/", "signed for the command's region")
	}
}
