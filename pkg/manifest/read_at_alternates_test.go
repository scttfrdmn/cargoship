package manifest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadAtAlternates pins where a read looks for an object (#1637): at its
// key, then at each alternate when the key misses, a miss being a NotFound or
// an AccessDenied (S3's answer for a missing key without s3:ListBucket).
func TestReadAtAlternates(t *testing.T) {
	notFound := &types.NoSuchKey{}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	tests := []struct {
		name      string
		errs      map[string]error // key → its error; a key with none holds the object
		want      string           // the key it is found at; "" when none
		asked     []string
		wantErr   error // errors.Is the error
		same      bool  // the error is wantErr itself
		wantInErr string
	}{
		{"at its key", map[string]error{}, "k", []string{"k"}, nil, false, ""},
		{"at the second alternate", map[string]error{"k": notFound, "a1": notFound}, "a2", []string{"k", "a1", "a2"}, nil, false, ""},
		{"past an alternate's 403 after a 404", map[string]error{"k": notFound, "a1": denied}, "a2", []string{"k", "a1", "a2"}, nil, false, ""},
		{"past a 403 at its key", map[string]error{"k": denied, "a1": denied}, "a2", []string{"k", "a1", "a2"}, nil, false, ""},
		{"missing everywhere", map[string]error{"k": notFound, "a1": notFound, "a2": notFound}, "", []string{"k", "a1", "a2"},
			notFound, false, `(at "k", and not at "a1" or "a2" either)`},
		{"denied everywhere", map[string]error{"k": denied, "a1": denied, "a2": notFound}, "", []string{"k", "a1", "a2"}, denied, true, ""},
		{"an alternate fails otherwise", map[string]error{"k": denied, "a1": slowDown, "a2": notFound}, "", []string{"k", "a1", "a2"},
			slowDown, false, `"a1" (not at "k")`},
		// After a 404 at its key, a 403 at an alternate is a miss there too: the
		// object is missing, as cost counts it, rather than refused.
		{"an alternate is denied after a 404", map[string]error{"k": notFound, "a1": denied, "a2": notFound}, "", []string{"k", "a1", "a2"},
			notFound, false, `(at "k", and not at "a1" or "a2" either)`},
		{"its key fails otherwise", map[string]error{"k": slowDown}, "", []string{"k"}, slowDown, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			got, at, err := ReadAtAlternates("k", []string{"a1", "a2"}, func(key string) (string, error) {
				asked = append(asked, key)
				if err := tt.errs[key]; err != nil {
					return "", err
				}
				return "object at " + key, nil
			})
			assert.Equal(t, tt.asked, asked)
			if tt.want != "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, at)
				assert.Equal(t, "object at "+tt.want, got)
				return
			}
			require.Error(t, err)
			assert.Empty(t, at)
			assert.ErrorIs(t, err, tt.wantErr)
			if tt.same {
				assert.Equal(t, tt.wantErr, err, "the key's error, as it is")
			}
			assert.Contains(t, err.Error(), tt.wantInErr)
		})
	}

	_, _, err := ReadAtAlternates("k", nil, func(string) (int, error) { return 0, notFound })
	assert.Equal(t, error(notFound), err, "with no alternates, the key's error as it is")
}

// TestReadAtAlternates_KeepsTheKeysDenial pins #1691 item 2: when S3 refused
// the request at its key and an alternate then failed another way (a 503, an
// archived object), the alternate's error was returned and the real denial
// disappeared. The key's denial is the error now, with the alternate's
// failure as context; after a miss at its key, the alternate's failure is
// still the error.
func TestReadAtAlternates_KeepsTheKeysDenial(t *testing.T) {
	notFound := &types.NoSuchKey{}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	archived := &types.InvalidObjectState{Message: aws.String("The operation is not valid for the object's storage class")}
	read := func(errs map[string]error) error {
		_, _, err := ReadAtAlternates("k", []string{"a1", "a2"}, func(key string) (string, error) {
			if err := errs[key]; err != nil {
				return "", err
			}
			return "", notFound
		})
		return err
	}

	err := read(map[string]error{"k": denied, "a1": archived})
	require.Error(t, err)
	assert.ErrorIs(t, err, denied, "the key's denial is the error")
	assert.True(t, strings.HasPrefix(err.Error(), denied.Error()), "the denial comes first: %v", err)
	var state *types.InvalidObjectState
	assert.ErrorAs(t, err, &state, "with the alternate's failure as context")
	assert.Contains(t, err.Error(), `"a1"`)

	err = read(map[string]error{"k": notFound, "a1": archived})
	require.ErrorAs(t, err, &state, "after a miss at its key, the alternate's failure is the error")
	assert.NotErrorIs(t, err, notFound)
}

func TestUploadRootsOf(t *testing.T) {
	tests := []struct {
		key  string
		want []string
	}{
		{"uploads/u/shard-0/chunk-0.tar", []string{"uploads/u/"}},
		{"a/uploads/u/shard-0/chunk-0.tar", []string{"a/uploads/u/"}},
		{"/uploads/u/manifest.json", []string{"uploads/u/", "/uploads/u/"}},
		{"a//uploads/u/manifest.json", []string{"a/uploads/u/", "a//uploads/u/"}},
		{"/a/uploads/u/x", []string{"a/uploads/u/", "/a/uploads/u/"}},
		{"uploads/uploads/u/shard-0/chunk-0.tar", []string{"uploads/uploads/u/", "uploads/uploads/"}},
		{"p/u/shard-0/chunk-0.tar", nil},
		{"myuploads/u/chunk-0.tar", nil},
		{"uploads/u", nil},
		{"uploads//chunk-0.tar", nil},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, UploadRootsOf(tt.key), tt.key)
	}
}

// countingLister is listedKeys counting its requests' prefixes.
type countingLister struct {
	listedKeys
	prefixes []string
}

func (l *countingLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.prefixes = append(l.prefixes, aws.ToString(in.Prefix))
	return l.listedKeys.ListObjectsV2(ctx, in, opts...)
}

// TestStoredUploads_Holding: a key is in the root of a stored upload when that
// root has a manifest object of any kind directly in it. Each root is listed
// once. #3167: the root before #1012 isn't asked of.
func TestStoredUploads_Holding(t *testing.T) {
	l := &countingLister{listedKeys: listedKeys{keys: []string{
		"uploads/final/" + ManifestFileNameGZ,
		"/uploads/legacy/" + ManifestFileName,
		"uploads/partial/" + PartialEncryptedManifestFileNameGZ,
		"uploads/data-only/shard-0/chunk-0.tar",
		"uploads/nested/files/" + ManifestFileName, // a file, not the upload's manifest
	}}}
	s := NewStoredUploads(l, "b")
	for key, want := range map[string]string{
		"uploads/final/shard-0/chunk-0.tar":     "uploads/final/",
		"uploads/legacy/shard-0/chunk-0.tar":    "",
		"uploads/partial/shard-0/chunk-0.tar":   "uploads/partial/",
		"uploads/data-only/shard-0/chunk-0.tar": "",
		"uploads/nested/files/a.txt":            "",
		"p/u/shard-0/chunk-0.tar":               "",
	} {
		got, err := s.Holding(context.Background(), key)
		require.NoError(t, err)
		assert.Equal(t, want, got, key)
	}
	_, err := s.Holding(context.Background(), "uploads/final/shard-1/chunk-1.tar")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(strings.Join(l.prefixes, " "), "uploads/final/manifest."), "a root is listed once: %v", l.prefixes)

	_, err = NewStoredUploads(listedKeys{err: errors.New("AccessDenied")}, "b").Holding(context.Background(), "uploads/u/c")
	assert.ErrorContains(t, err, "AccessDenied")
}

// lockedLister is countingLister safe for concurrent use.
type lockedLister struct {
	mu sync.Mutex
	countingLister
}

func (l *lockedLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.countingLister.ListObjectsV2(ctx, in, opts...)
}

// TestStoredUploads_SharedByWorkers pins #1691 item 5: lifecycle's tagging
// workers share one StoredUploads, so it must be safe for concurrent use,
// and a root that several workers ask about at once is still listed once.
func TestStoredUploads_SharedByWorkers(t *testing.T) {
	l := &lockedLister{countingLister: countingLister{listedKeys: listedKeys{keys: []string{
		"uploads/held/" + ManifestFileNameGZ,
	}}}}
	s := NewStoredUploads(l, "b")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, tt := range []struct{ key, want string }{
				{fmt.Sprintf("uploads/held/shard-0/chunk-rebalance-%d.tar", i), "uploads/held/"},
				{fmt.Sprintf("uploads/free/shard-0/chunk-rebalance-%d.tar", i), ""},
			} {
				got, err := s.Holding(context.Background(), tt.key)
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got, tt.key)
			}
		}()
	}
	wg.Wait()
	slices.Sort(l.prefixes)
	assert.Equal(t, []string{
		"uploads/free/manifest.", "uploads/held/manifest.",
	}, l.prefixes, "each root is listed once, however many workers ask")
}

// TestStoredUploads_AFailedListingIsNotKept: a root whose LIST failed is
// listed again the next time, so a transient failure doesn't stick.
func TestStoredUploads_AFailedListingIsNotKept(t *testing.T) {
	l := &flakyLister{fail: 1, keys: listedKeys{keys: []string{"uploads/u/" + ManifestFileNameGZ}}}
	s := NewStoredUploads(l, "b")
	_, err := s.Holding(context.Background(), "uploads/u/shard-0/chunk-0.tar")
	require.Error(t, err)
	got, err := s.Holding(context.Background(), "uploads/u/shard-0/chunk-0.tar")
	require.NoError(t, err)
	assert.Equal(t, "uploads/u/", got)
}

// flakyLister fails its first fail requests, then lists keys.
type flakyLister struct {
	fail int
	keys listedKeys
}

func (l *flakyLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.fail > 0 {
		l.fail--
		return nil, errors.New("SlowDown")
	}
	return l.keys.ListObjectsV2(ctx, in, opts...)
}

// TestManifestNamePrefix: StoredUploads finds an upload's manifest by the
// prefix every manifest object's name starts with.
func TestManifestNamePrefix(t *testing.T) {
	for _, name := range []string{ManifestFileName, ManifestFileNameGZ, EncryptedManifestFileName, EncryptedManifestFileNameGZ,
		PartialManifestFileNameGZ, PartialEncryptedManifestFileNameGZ} {
		assert.True(t, strings.HasPrefix(name, manifestNamePrefix), name)
	}
}
