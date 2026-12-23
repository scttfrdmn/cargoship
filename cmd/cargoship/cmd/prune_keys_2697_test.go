package cmd

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestOperatorKeys pins the #2697 review, round 3, 3: --kms-key-id adds to
// storage.kms_key_id, and takes more than one key, each named once.
func TestOperatorKeys(t *testing.T) {
	const flag, config = "--kms-key-id", "storage.kms_key_id in the config file"
	for _, tc := range []struct {
		name   string
		flag   []string
		config string
		want   []givenKey
	}{
		{name: "none"},
		{name: "the config file's", config: "k1", want: []givenKey{{"k1", config}}},
		{name: "the flag's", flag: []string{"k2"}, want: []givenKey{{"k2", flag}}},
		{name: "the flag's, and the config file's", flag: []string{"k2", "k3"}, config: "k1",
			want: []givenKey{{"k2", flag}, {"k3", flag}, {"k1", config}}},
		{name: "each once, as the flag names it", flag: []string{"k1", " k1 ", ""}, config: "k1",
			want: []givenKey{{"k1", flag}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, operatorKeys(tc.flag, tc.config))
		})
	}
}

// TestTrustedUnder pins the #2697 review, round 5, 3: on a trusted run, what
// CompactionKey found shows a manifest's KMS key to be the data's, or why it
// can't. Nothing found to show it by, as for a sealed chain, showed nothing
// to dataUnder, and the manifest was under any key unchecked.
func TestTrustedUnder(t *testing.T) {
	const key, other = "arn:aws:kms:us-east-1:123456789012:key/k1", "arn:aws:kms:us-east-1:123456789012:key/k2"
	kms := func(k string) manifest.ObjectEncryption {
		return manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k}
	}
	storedOver := fmt.Errorf("data: %w", manifest.ErrDataStoredOver)
	for _, tc := range []struct {
		name    string
		enc     manifest.ObjectEncryption
		unkeyed bool
		err     error
		under   bool
		unshown error
	}{
		{name: "data under the key", enc: kms(key), under: true},
		{name: "data under another key", enc: kms(other)},
		{name: "data outside KMS, or none found", unkeyed: true},
		{name: "data under more than one key, the key one of them", err: &manifest.CompactionKeysError{
			Keys: []string{other, key}}, under: true},
		{name: "data under more than one key, none of them the key", err: &manifest.CompactionKeysError{
			Keys: []string{other}}},
		{name: "data stored over", err: storedOver, unshown: storedOver},
		{name: "a sealed chain, or none", unshown: errNoKeyShown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			under, unshown := trustedUnder(tc.enc, tc.unkeyed, tc.err, key)
			assert.Equal(t, tc.under, under)
			assert.Equal(t, tc.unshown, unshown)
		})
	}
}

// TestUnshownBy pins that a refusal says why the data's key can't be shown,
// and that another error is returned as it is.
func TestUnshownBy(t *testing.T) {
	w := &writersKeyError{what: "the backup of its manifest", key: "k"}
	err := unshownBy(w, errNoKeyShown)
	assert.ErrorContains(t, err, "nothing shows the data the compaction names to be under that key")
	assert.ErrorContains(t, err, errNoKeyShown.Error())
	wrapped := &writersKeyError{key: "k"}
	_ = unshownBy(fmt.Errorf("wrapped: %w", wrapped), errNoKeyShown)
	assert.ErrorIs(t, wrapped.unshown, errNoKeyShown, "wrapped too")

	other := errors.New("cargoship-test 2697: other")
	assert.Equal(t, other, unshownBy(other, errNoKeyShown))
	plain := &writersKeyError{key: "k"}
	assert.Equal(t, error(plain), unshownBy(plain, nil))
	assert.NoError(t, plain.unshown)
}

// defaultAnswers is a storedKeyAPI whose GetBucketEncryption answers each
// read with the next of errs, nil for the bucket's default encryption under
// key, and the default once errs run out. It counts the reads.
type defaultAnswers struct {
	storedKeyAPI
	key   string
	errs  []error
	reads int
}

func (d *defaultAnswers) GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput,
	...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error) {
	i := d.reads
	d.reads++
	if i < len(d.errs) && d.errs[i] != nil {
		return nil, d.errs[i]
	}
	return &s3.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
		Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{
			SSEAlgorithm: types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(d.key)}}}}}, nil
}

// TestPruneKeys_KeepsOnlyADefaultThatStands pins the #2697 review, round 5,
// 4: the bucket's default encryption is read once a run, and the answer
// kept for each compaction after only when it stands, the default or S3's
// refusal. A read that failed otherwise (a 503, past the SDK's retries) was
// kept, and refused every compaction with advice to pass --kms-key-id. Now it
// is the error, and the next compaction's check reads the default again.
func TestPruneKeys_KeepsOnlyADefaultThatStands(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/cargoship-test-2697"
	unavailable := &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "cargoship-test 2697: please retry"}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 2697: denied"}
	type answer struct {
		ok  bool
		err bool
	}
	for _, tc := range []struct {
		name  string
		errs  []error
		want  [2]answer // of the two compactions, one after the other
		reads int
	}{
		{name: "the default", want: [2]answer{{ok: true}, {ok: true}}, reads: 1},
		{name: "a 503, then the default", errs: []error{unavailable},
			want: [2]answer{{err: true}, {ok: true}}, reads: 2},
		{name: "S3's refusal, which stands", errs: []error{denied}, want: [2]answer{{}, {}}, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &defaultAnswers{key: key, errs: tc.errs}
			k := newPruneKeys(d, nil, "cargoship-test-bucket")
			for i, id := range []string{"20991231-0000000000026976", "20991231-0000000000026977"} {
				ok, why, err := k.vouches(context.Background(), key, id)
				assert.Equal(t, tc.want[i].ok, ok, "compaction %d: %s", i, why)
				if tc.want[i].err {
					require.Error(t, err, "compaction %d", i)
					assert.ErrorIs(t, err, unavailable)
					assert.ErrorContains(t, err, "Run prune again once S3 answers")
					assert.Empty(t, why)
					continue
				}
				require.NoError(t, err, "compaction %d", i)
				if !ok {
					assert.Contains(t, why, "can't be told", "compaction %d", i)
					assert.Contains(t, why, "denied", "compaction %d", i)
				}
			}
			assert.Equal(t, tc.reads, d.reads, "reads of the default")
		})
	}
}

// TestKMSAnswered pins the #2697 review, rounds 6 to 8: only KMS's answer
// about a key is kept for the run, by an allowlist both ways. A failure that
// may pass isn't, nor is an error that holds no answer of KMS's: round 6
// took any error that held no API error for KMS's answer, and any code it
// didn't list, as ValidationException, for one that may pass. Round 7 took
// an unlisted code answered with any 4xx but 429 for KMS's answer, a 408
// too; only a 400, 403 or 404 is.
func TestKMSAnswered(t *testing.T) {
	api := func(code string) error { return &smithy.GenericAPIError{Code: code, Message: "cargoship-test 2697"} }
	// of is code as the SDK returns it for a request of service's that got
	// status.
	of := func(service, code string, status int) error {
		return &smithy.OperationError{ServiceID: service, OperationName: "cargoship-test-2697",
			Err: &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: api(code)}}}
	}
	throttled := of("KMS", "ThrottlingException", http.StatusBadRequest)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "not found", err: api("NotFoundException"), want: true},
		{name: "access denied", err: fmt.Errorf("resolve: %w", api("AccessDeniedException")), want: true},
		{name: "disabled", err: api("DisabledException"), want: true},
		{name: "invalid state", err: api("KMSInvalidStateException"), want: true},
		{name: "a validation error", err: of("KMS", "ValidationException", http.StatusBadRequest), want: true},
		{name: "unsupported", err: api("UnsupportedOperationException"), want: true},
		{name: "incorrect key", err: api("IncorrectKeyException"), want: true},
		{name: "an invalid alias name", err: api("InvalidAliasNameException"), want: true},
		{name: "a custom key store's state", err: api("CustomKeyStoreInvalidStateException"), want: true},
		{name: "an external key not found", err: api("XksKeyNotFoundException"), want: true},
		{name: "an unlisted code KMS answered 403", err: of("KMS", "OptInRequired", http.StatusForbidden), want: true},
		{name: "an unlisted code KMS answered 400", err: of("KMS", "cargoship-test-2697", http.StatusBadRequest),
			want: true},
		{name: "an unlisted code KMS answered 404", err: of("KMS", "cargoship-test-2697", http.StatusNotFound),
			want: true},
		// Round 8: any other 4xx may pass, as may a code with no status.
		{name: "an unlisted code answered 408", err: of("KMS", "cargoship-test-2697", http.StatusRequestTimeout)},
		{name: "an unlisted code answered 409", err: of("KMS", "cargoship-test-2697", http.StatusConflict)},
		{name: "an unlisted code answered 410", err: of("KMS", "cargoship-test-2697", http.StatusGone)},
		{name: "an unlisted client fault, no status", err: &smithy.GenericAPIError{Code: "cargoship-test-2697",
			Fault: smithy.FaultClient}},
		{name: "ours, from KMS's answer", err: fmt.Errorf("resolve: %w", errNoKeyARN), want: true},
		{name: "throttled", err: api("ThrottlingException")},
		{name: "throttled, past the retry quota", err: errors.Join(throttled,
			errors.New("cargoship-test 2697: retry quota exceeded"))},
		{name: "429", err: of("KMS", "cargoship-test-2697", http.StatusTooManyRequests)},
		{name: "KMS's fault", err: api("KMSInternalException")},
		{name: "a dependency timed out", err: of("KMS", "DependencyTimeoutException", http.StatusInternalServerError)},
		{name: "an unlisted 5xx", err: of("KMS", "cargoship-test-2697", http.StatusBadGateway)},
		{name: "an unlisted code, no status", err: api("cargoship-test-2697")},
		{name: "an external key store's proxy", err: of("KMS", "XksProxyUriUnreachableException",
			http.StatusBadRequest)},
		{name: "KMS's expired token", err: of("KMS", "ExpiredTokenException", http.StatusBadRequest)},
		{name: "an expired login", err: &smithy.OperationError{ServiceID: "KMS", OperationName: "DescribeKey",
			Err: fmt.Errorf("failed to refresh cached credentials, %w",
				errors.New("cargoship-test 2697: the SSO session has expired or is invalid"))}},
		{name: "SSO's refusal of the login", err: &smithy.OperationError{ServiceID: "KMS",
			OperationName: "DescribeKey", Err: fmt.Errorf("failed to refresh cached credentials, %w",
				of("SSO", "UnauthorizedException", http.StatusUnauthorized))}},
		{name: "a TLS error", err: &smithy.OperationError{ServiceID: "KMS", OperationName: "DescribeKey",
			Err: fmt.Errorf("https response error: %w", x509.UnknownAuthorityError{})}},
		{name: "a response that isn't one", err: &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
			Err:      &smithy.DeserializationError{Err: errors.New("cargoship-test 2697: not JSON")}}}},
		{name: "cancelled", err: fmt.Errorf("resolve: %w", context.Canceled)},
		{name: "timed out", err: context.DeadlineExceeded},
		{name: "no answer", err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, kmsAnswered(tc.err))
		})
	}
}

// TestPruneKeys_ALoginThatFailsIsTheRunsError pins the #2697 review, round
// 7, 1: a resolve of an alias whose requests KMS never got, as the login
// expired, is the run's error, and is asked again on the next compaction's
// check. Round 6 took any error that held no API error for KMS's answer: the
// run refused the key, and every compaction under it, with advice to pass
// the --kms-key-id the operator had passed.
func TestPruneKeys_ALoginThatFailsIsTheRunsError(t *testing.T) {
	const (
		key   = "arn:aws:kms:us-east-1:123456789012:key/cargoship-test-2697"
		other = "arn:aws:kms:us-east-1:123456789012:key/cargoship-test-2697-default"
		alias = "alias/cargoship-test-2697"
	)
	for _, tc := range []struct {
		name  string
		login error
	}{
		{name: "an expired login", login: errors.New("cargoship-test 2697: the SSO session has expired or is invalid")},
		{name: "SSO's refusal of the login", login: &smithy.OperationError{ServiceID: "SSO",
			OperationName: "GetRoleCredentials", Err: &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusUnauthorized}},
				Err: &smithy.GenericAPIError{Code: "UnauthorizedException", Message: "cargoship-test 2697: expired",
					Fault: smithy.FaultClient}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins atomic.Int32
			// A client that fails to sign, so it sends nothing; the
			// endpoint is a closed local port all the same.
			client := kms.New(kms.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:1"),
				RetryMaxAttempts: 1, Credentials: aws.CredentialsProviderFunc(
					func(context.Context) (aws.Credentials, error) {
						logins.Add(1)
						return aws.Credentials{}, tc.login
					})})
			k := newPruneKeys(&defaultAnswers{key: other}, client, "cargoship-test-bucket",
				givenKey{name: alias, from: "--kms-key-id"})
			for i, id := range []string{"20991231-0000000000026976", "20991231-0000000000026977"} {
				ok, why, err := k.vouches(context.Background(), key, id)
				assert.False(t, ok, "compaction %d", i)
				assert.Empty(t, why, "compaction %d: no refusal of the key", i)
				require.Error(t, err, "compaction %d", i)
				assert.ErrorContains(t, err, "Run prune again once KMS answers", "compaction %d", i)
				assert.ErrorContains(t, err, "cargoship-test 2697", "compaction %d", i)
			}
			assert.GreaterOrEqual(t, logins.Load(), int32(4), "each check asks again, for both requests")
		})
	}
}

// keyUnnamed is a KMS that describes no key, and generates a data key
// without saying which key it is under.
type keyUnnamed struct{ keyResolverAPI }

func (keyUnnamed) DescribeKey(context.Context, *kms.DescribeKeyInput, ...func(*kms.Options)) (*kms.DescribeKeyOutput,
	error) {
	return &kms.DescribeKeyOutput{}, nil
}

func (keyUnnamed) GenerateDataKey(context.Context, *kms.GenerateDataKeyInput,
	...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
	return &kms.GenerateDataKeyOutput{Plaintext: make([]byte, 32)}, nil
}

// TestResolvePruneKey_AnUnnamedKeyIsKMSsAnswer pins the #2697 review, round
// 7: KMS's answers that name no key, to kms:DescribeKey and to
// kms:GenerateDataKey, are its answer, kept for the run, not a failure that
// may pass, which every run would fail on.
func TestResolvePruneKey_AnUnnamedKeyIsKMSsAnswer(t *testing.T) {
	arn, why, err := resolvePruneKey(context.Background(), keyUnnamed{}, "alias/cargoship-test-2697",
		"20991231-0000000000026976")
	require.NoError(t, err)
	assert.Empty(t, arn)
	require.Error(t, why)
	assert.ErrorIs(t, why, errNoKeyARN)
}

// TestPruneKeys_AnUnlistedCodeStandsOnlyAsKMSRejectsTheRequest pins the
// #2697 review, round 8: a code kmsStandingCodes doesn't list is KMS's
// answer about the key, kept for the run, only when KMS answered it 400,
// 403 or 404. Round 7 took any 4xx but 429 for one: a 408, or a proxy's 4xx
// with a code KMS doesn't use, refused every compaction under the
// operator's own alias for the run.
func TestPruneKeys_AnUnlistedCodeStandsOnlyAsKMSRejectsTheRequest(t *testing.T) {
	const (
		key   = "arn:aws:kms:us-east-1:123456789012:key/cargoship-test-2697"
		other = "arn:aws:kms:us-east-1:123456789012:key/cargoship-test-2697-default"
		alias = "alias/cargoship-test-2697"
	)
	for _, tc := range []struct {
		name   string
		status int
		stands bool
	}{
		{name: "408", status: http.StatusRequestTimeout},
		{name: "409", status: http.StatusConflict},
		{name: "400", status: http.StatusBadRequest, stands: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			kmsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, `{"__type":"CargoshipTest2697Exception","message":"cargoship-test 2697"}`)
			}))
			t.Cleanup(kmsServer.Close)
			client := kms.New(kms.Options{Region: "us-east-1", BaseEndpoint: aws.String(kmsServer.URL),
				RetryMaxAttempts: 1, Credentials: aws.CredentialsProviderFunc(
					func(context.Context) (aws.Credentials, error) {
						return aws.Credentials{AccessKeyID: "cargoship-test", SecretAccessKey: "cargoship-test"}, nil
					})})
			k := newPruneKeys(&defaultAnswers{key: other}, client, "cargoship-test-bucket",
				givenKey{name: alias, from: "--kms-key-id"})
			for i, id := range []string{"20991231-0000000000026976", "20991231-0000000000026977"} {
				ok, why, err := k.vouches(context.Background(), key, id)
				assert.False(t, ok, "compaction %d", i)
				if tc.stands {
					require.NoError(t, err, "compaction %d", i)
					assert.Contains(t, why, "the key --kms-key-id names, "+alias+", can't be resolved", "compaction %d", i)
					assert.Contains(t, why, "CargoshipTest2697Exception", "compaction %d", i)
					continue
				}
				assert.Empty(t, why, "compaction %d: no refusal of the key", i)
				require.Error(t, err, "compaction %d", i)
				assert.ErrorContains(t, err, "Run prune again once KMS answers", "compaction %d", i)
				assert.ErrorContains(t, err, "CargoshipTest2697Exception", "compaction %d", i)
			}
			// DescribeKey, then GenerateDataKey, once a check, and once a run
			// for KMS's answer.
			want := int32(4)
			if tc.stands {
				want = 2
			}
			assert.Equal(t, want, asked.Load(), "requests to KMS")
		})
	}
}
