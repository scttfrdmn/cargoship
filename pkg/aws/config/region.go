package config

// Region resolution and wrong-region recovery (#986).
//
// Every command resolves its region the same way:
//
//  1. an explicit --region flag;
//  2. the SDK chain: AWS_REGION, AWS_DEFAULT_REGION, then the profile's region;
//  3. the config file's aws.region (#989): the environment beats the file;
//  4. the bucket's own region, from S3's x-amz-bucket-region answer;
//  5. us-east-1.
//
// A configured region (1 to 3) is used as-is, with no lookup, so a correct one
// costs nothing. When it is not the bucket's region, S3 answers the first request
// with a 301 PermanentRedirect that names the right region; the client made by
// WithBucketRegionRedirect retries that request once in the bucket's region,
// prints a note, and sends the bucket's later requests straight there.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyauth "github.com/aws/smithy-go/auth"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// DefaultRegion is the region of last resort, used when nothing is configured
// and the bucket's region can't be learned.
const DefaultRegion = "us-east-1"

// regionName is the shape of an AWS Region's name, in every partition (#2708):
// two to four letters, one or two words, and a number. That is us-east-1,
// ap-southeast-7 and il-central-1 in aws; us-gov-west-1 in aws-us-gov;
// cn-northwest-1 in aws-cn; us-iso-east-1, us-isob-east-1, us-isof-south-1 and
// eu-isoe-west-1 in the ISO partitions; and eusc-de-east-1 in the European
// Sovereign Cloud. The SDK's FIPS pseudo-regions (fips-us-gov-west-1,
// us-gov-west-1-fips) and its global ones (aws-global, aws-us-gov-global,
// aws-iso-b-global) fit too. It is a shape, not a list, so a Region AWS opens
// later fits it.
var regionName = regexp.MustCompile(`^(fips-)?[a-z]{2,4}(-[a-z]+){1,2}-[0-9]+(-fips)?$|^aws(-[a-z]+)*-global$`)

// IsRegionName reports whether name has the shape of an AWS Region's name
// (regionName, #2708). "12", "us-east" and "US-EAST-1" don't: the SDK sent
// each on, and a command failed at its first request, against
// s3.12.amazonaws.com, with a DNS error that never named the region.
func IsRegionName(name string) bool {
	return regionName.MatchString(name)
}

// bucketRegionHeader is the header S3 puts on HeadBucket answers and on its
// wrong-region errors (301, and 400/403 too), naming the bucket's region.
const bucketRegionHeader = "X-Amz-Bucket-Region"

// bucketRegionLookupTimeout bounds the one HeadBucket that learns a bucket's
// region when none is configured.
const bucketRegionLookupTimeout = 15 * time.Second

// RegionSource says which step of the resolution order chose the region.
type RegionSource string

// The region sources, in resolution order.
const (
	RegionFromFlag       RegionSource = "--region flag"
	RegionFromConfigFile RegionSource = "config file aws.region"
	RegionFromSDK        RegionSource = "AWS_REGION / AWS_DEFAULT_REGION / profile"
	RegionFromBucket     RegionSource = "bucket region"
	RegionFromDefault    RegionSource = "default (" + DefaultRegion + ")"
)

// RegionalConfigOptions are the inputs to LoadRegionalConfig.
type RegionalConfigOptions struct {
	// Region is an explicit region (the --region flag). It wins when set.
	Region string
	// ConfigRegion is the config file's aws.region (#989): used when neither
	// Region nor the SDK chain gives one.
	ConfigRegion string
	// Profile selects a shared-config profile; "" means the SDK's default
	// (AWS_PROFILE, else "default").
	Profile string
	// Bucket, when set, lets step 3 use the bucket's own region.
	Bucket string
	// LoadOptions are passed through to the SDK loader.
	LoadOptions []func(*awsconfig.LoadOptions) error
}

// LoadRegionalConfig loads the AWS config with its Region resolved by the
// order in the package comment, and reports which step chose it. The returned
// Region is never empty. It refuses LOCALSTACK_ENDPOINT set alone
// (CheckEndpointEnv, #3171).
func LoadRegionalConfig(ctx context.Context, o RegionalConfigOptions) (aws.Config, RegionSource, error) {
	if err := CheckEndpointEnv(); err != nil {
		return aws.Config{}, "", err
	}
	opts := append([]func(*awsconfig.LoadOptions) error(nil), o.LoadOptions...)
	if o.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(o.Profile))
	}
	if o.Region != "" {
		opts = append(opts, awsconfig.WithRegion(o.Region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		if o.Profile != "" {
			return aws.Config{}, "", fmt.Errorf("load AWS config (profile %q): %w", o.Profile, err)
		}
		return aws.Config{}, "", fmt.Errorf("load AWS config: %w", err)
	}

	switch {
	case o.Region != "":
		return cfg, RegionFromFlag, nil
	case cfg.Region != "":
		return cfg, RegionFromSDK, nil
	case o.ConfigRegion != "":
		cfg.Region = o.ConfigRegion
		return cfg, RegionFromConfigFile, nil
	}
	if o.Bucket != "" {
		if r, lookupErr := LookupBucketRegion(ctx, cfg, o.Bucket); lookupErr == nil {
			cfg.Region = r
			return cfg, RegionFromBucket, nil
		}
	}
	cfg.Region = DefaultRegion
	return cfg, RegionFromDefault, nil
}

// LookupBucketRegion asks S3 which region bucket is in. It sends one HeadBucket
// to us-east-1, which answers for any bucket: the region is in the
// x-amz-bucket-region header of a 200, and also of the 301 or 403 S3 sends when
// the bucket is elsewhere or the caller can't list it.
func LookupBucketRegion(ctx context.Context, cfg aws.Config, bucket string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bucketRegionLookupTimeout)
	defer cancel()

	probe := cfg.Copy()
	probe.Region = DefaultRegion
	client := s3.NewFromConfig(probe, func(o *s3.Options) { o.RetryMaxAttempts = 1 }, WithoutChecksumSkipLogs)
	out, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err == nil {
		if r := strings.TrimSpace(aws.ToString(out.BucketRegion)); r != "" {
			return r, nil
		}
		return "", fmt.Errorf("bucket %s: S3 did not name its region", bucket)
	}
	if r := BucketRegionFromError(err); r != "" {
		return r, nil
	}
	return "", fmt.Errorf("look up the region of bucket %s: %w", bucket, err)
}

// BucketRegionFromError returns the bucket region S3 named in an error
// response's x-amz-bucket-region header, or "" when there is none.
func BucketRegionFromError(err error) string {
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.Response == nil {
		return ""
	}
	return strings.TrimSpace(re.Response.Header.Get(bucketRegionHeader))
}

// redirectRegion returns the region to retry in when err is S3 saying the
// bucket lives in another region: a 301 PermanentRedirect, or the 400
// AuthorizationHeaderMalformed S3 sends for a request signed for the wrong
// region. Anything else returns "".
func redirectRegion(err error) string {
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.Response == nil {
		return ""
	}
	switch re.HTTPStatusCode() {
	case http.StatusMovedPermanently:
	case http.StatusBadRequest:
		var ae smithy.APIError
		if !errors.As(err, &ae) || ae.ErrorCode() != "AuthorizationHeaderMalformed" {
			return ""
		}
	default:
		return ""
	}
	return strings.TrimSpace(re.Response.Header.Get(bucketRegionHeader))
}

// bucketRegions is the per-client record of buckets found to live outside the
// client's configured region.
type bucketRegions struct {
	note io.Writer

	mu      sync.Mutex
	regions map[string]string // bucket -> region S3 redirected it to
}

func (b *bucketRegions) get(bucket string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.regions[bucket]
}

// learn records that bucket lives in to, and says so once per bucket.
func (b *bucketRegions) learn(bucket, from, to string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.regions[bucket] == to {
		return
	}
	b.regions[bucket] = to
	if b.note != nil {
		_, _ = fmt.Fprintf(b.note, "Note: bucket %s is in %s, not %s; using %s. Pass --region %s (or set AWS_REGION) to skip this redirect.\n",
			bucket, to, from, to, to)
	}
}

// attemptKey carries an *attempt through one request's middleware stack, so the
// endpoint resolver can report which bucket and region the request went to.
type attemptKey struct{}

type attempt struct {
	bucket string
	region string
}

// redirectingResolver applies the learned region of a bucket to its endpoint
// (and so to its signing region, which S3's endpoint rules derive from it).
type redirectingResolver struct {
	inner   s3.EndpointResolverV2
	buckets *bucketRegions
}

func (r *redirectingResolver) ResolveEndpoint(ctx context.Context, p s3.EndpointParameters) (smithyendpoints.Endpoint, error) {
	bucket := aws.ToString(p.Bucket)
	if bucket != "" {
		if learned := r.buckets.get(bucket); learned != "" {
			p.Region = aws.String(learned)
		}
	}
	if a, ok := ctx.Value(attemptKey{}).(*attempt); ok {
		a.bucket, a.region = bucket, aws.ToString(p.Region)
	}
	return r.inner.ResolveEndpoint(ctx, p)
}

// redirectMiddleware retries a request once in the bucket's region when S3
// says the bucket lives elsewhere. It runs first in the Finalize step, ahead of
// the SDK's retry loop, auth-scheme and endpoint resolution, so the retry is
// re-resolved and re-signed for the new region.
type redirectMiddleware struct {
	buckets *bucketRegions
}

func (*redirectMiddleware) ID() string { return "CargoShipBucketRegionRedirect" }

func (m *redirectMiddleware) HandleFinalize(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (
	middleware.FinalizeOutput, middleware.Metadata, error,
) {
	req, ok := in.Request.(*smithyhttp.Request)
	if !ok {
		return next.HandleFinalize(ctx, in)
	}
	sent := &attempt{}
	first := in
	first.Request = req.Clone()
	out, md, err := next.HandleFinalize(context.WithValue(ctx, attemptKey{}, sent), first)
	if err == nil || sent.bucket == "" {
		return out, md, err
	}
	to := redirectRegion(err)
	if to == "" || to == sent.region {
		return out, md, err
	}
	m.buckets.learn(sent.bucket, sent.region, to)
	// A body that can't be rewound can't be resent; the error stands, but the
	// bucket's next request goes straight to the right region.
	if rewindErr := req.RewindStream(); rewindErr != nil {
		return out, md, err
	}
	retry := in
	retry.Request = req.Clone()
	return next.HandleFinalize(ctx, retry)
}

// WithBucketRegionRedirect makes an S3 client follow S3's wrong-region answers:
// a request S3 redirects to the bucket's region is retried there once, and the
// bucket's later requests go there directly. A note naming the bucket's region
// is written to note (nil for none) the first time each bucket is redirected.
func WithBucketRegionRedirect(note io.Writer) func(*s3.Options) {
	return func(o *s3.Options) {
		buckets := &bucketRegions{note: note, regions: map[string]string{}}
		o.EndpointResolverV2 = &redirectingResolver{inner: o.EndpointResolverV2, buckets: buckets}
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			return stack.Finalize.Add(&redirectMiddleware{buckets: buckets}, middleware.Before)
		})
	}
}

// bucketRegionsOf returns the redirect record of a client made with
// WithBucketRegionRedirect, or nil.
func bucketRegionsOf(c *s3.Client) *bucketRegions {
	if c == nil {
		return nil
	}
	if r, ok := c.Options().EndpointResolverV2.(*redirectingResolver); ok {
		return r.buckets
	}
	return nil
}

// ClientBucketRegion returns the region c sends bucket's requests to: the
// region S3 redirected it to, if it has, else the client's configured region.
func ClientBucketRegion(c *s3.Client, bucket string) string {
	if b := bucketRegionsOf(c); b != nil {
		if r := b.get(bucket); r != "" {
			return r
		}
	}
	return c.Options().Region
}

// FollowBucketRegion makes a KMS client use the region the S3 client c has
// learned for bucket, once it has. The keys CargoShip uses for a bucket's
// manifests and objects live in the bucket's region (S3 requires that of an
// SSE-KMS key), so after a wrong-region redirect KMS must move with S3.
func FollowBucketRegion(c *s3.Client, bucket string) func(*kms.Options) {
	return func(o *kms.Options) {
		buckets := bucketRegionsOf(c)
		if buckets == nil || bucket == "" {
			return
		}
		region := func() string { return buckets.get(bucket) }
		o.EndpointResolverV2 = &kmsFollowEndpoint{inner: o.EndpointResolverV2, region: region}
		o.AuthSchemeResolver = &kmsFollowAuth{inner: o.AuthSchemeResolver, region: region}
	}
}

type kmsFollowEndpoint struct {
	inner  kms.EndpointResolverV2
	region func() string
}

func (k *kmsFollowEndpoint) ResolveEndpoint(ctx context.Context, p kms.EndpointParameters) (smithyendpoints.Endpoint, error) {
	if r := k.region(); r != "" {
		p.Region = aws.String(r)
	}
	return k.inner.ResolveEndpoint(ctx, p)
}

type kmsFollowAuth struct {
	inner  kms.AuthSchemeResolver
	region func() string
}

func (k *kmsFollowAuth) ResolveAuthSchemes(ctx context.Context, p *kms.AuthResolverParameters) ([]*smithyauth.Option, error) {
	if r := k.region(); r != "" {
		p.Region = r
	}
	return k.inner.ResolveAuthSchemes(ctx, p)
}
