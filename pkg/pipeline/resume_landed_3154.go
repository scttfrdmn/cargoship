package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// landedShown is how many keys a resume's landed-manifest error names of
// each kind before it says how many more there are.
const landedShown = 3

// landedManifestError is manifestWriteError's error for a resume whose
// CreateOnly write of the final manifest found the upload's own stored
// (#3154): written by an earlier run of the upload, whose write S3 got
// without answering and stored late (#3136), or by another resume of it.
//
// The review, round 1: it said the upload is complete as that manifest has
// it, and that this run's objects are left in place, since it names objects
// at their keys. Neither holds in general. A resume that found no saved
// progress starts over under the upload's ID, and stores its objects at
// that run's keys (checkUploadIDUnused), with other bytes when the files
// changed, so the manifest names bytes this run replaced; then the resume
// run again said "already completed", exit 0, and the restore failed its
// checks. And a resume's new chunks and files have keys of their own, which
// that manifest doesn't name, and which nothing removed or said. It says
// only what it checked against the manifest stored (checkLanded):
//
//   - What this run stored at a key the manifest names that holds other
//     bytes than it records, or bytes it can't tell from them, is named:
//     those files may not restore, and `cargoship verify --deep` checks
//     the upload. A resume run again would say it completed, so the error
//     doesn't say to run one.
//   - What is left under the upload that no manifest names, the objects
//     this run stored that the manifest doesn't, and the partial manifest,
//     is counted, with its bytes and first keys: it is billed.
//   - Only when the first finds nothing does it say the upload is complete
//     as that manifest has it, and that a resume run again says so.
func (p *Pipeline) landedManifestError(ctx context.Context, what string, err error) error {
	head := fmt.Sprintf("%s: upload %s's final manifest was stored while this resume ran, by an earlier run of the "+
		"upload, whose write S3 stored late, or by another resume of it. It is kept", what, p.config.UploadID)
	upload := "s3://" + p.config.S3Bucket + "/" + manifest.UploadsPrefix(p.config.S3Prefix) + p.config.UploadID
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptSaveTimeout)
	defer cancel()
	sent := p.sentObjectKeys()
	stored, rerr := p.storedFinalManifest(rctx)
	if rerr != nil {
		// Nothing it names can be told apart from what this run stored, so
		// all of that is said, as objects it may not name.
		all := checkLanded(sent, p.GetManifest(), nil, p.config.S3Prefix, p.config.S3Bucket)
		return fmt.Errorf("%s, but it couldn't be read to check it against what this run stored (%v), so whether "+
			"every file restores can't be told: run `cargoship verify --deep %s` on the upload%s%s: %w", head, rerr,
			upload, p.landedSent(all), p.landedLeft(rctx, nil, nil), err)
	}
	l := checkLanded(sent, p.GetManifest(), stored, p.config.S3Prefix, p.config.S3Bucket)
	left := p.landedLeft(rctx, l.unnamed, l.unnamedSizes)
	if len(l.differ) > 0 {
		return fmt.Errorf("%s, but this run stored %d object(s) it names with other bytes than it records, or bytes "+
			"that can't be told from them, so those files may not restore: %s. Run `cargoship verify --deep %s` "+
			"to check the upload%s: %w", head, len(l.differ), p.landedKeys(l.differ), upload, left, err)
	}
	return fmt.Errorf("%s, and every object it names that this run stored holds the bytes it records, so the upload "+
		"is complete as that manifest has it. Run the resume again: it finds that manifest, and says the upload "+
		"already completed%s: %w", head, left, err)
}

// landedSent says, as a sentence, what this run stored, with its bytes and
// first keys, which a manifest that couldn't be read may not name. "" when
// it stored nothing.
func (p *Pipeline) landedSent(l landedCheck) string {
	if len(l.unnamed) == 0 {
		return ""
	}
	var total int64
	for _, s := range l.unnamedSizes {
		total += s
	}
	return fmt.Sprintf(". This run stored %d object(s), %d bytes, which that manifest may not name, and which are "+
		"billed: %s", len(l.unnamed), total, p.landedKeys(l.unnamed))
}

// storedFinalManifest reads the upload's stored final manifest, with the
// run's KMS client for one under a KMS key.
func (p *Pipeline) storedFinalManifest(ctx context.Context) (*manifest.Manifest, error) {
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return nil, fmt.Errorf("the S3 client (%T) can't read it", p.config.S3Client)
	}
	var kmsClient encryption.KMSClient
	if c, ok := p.config.KMSClient.(*kms.Client); ok && c != nil {
		kmsClient = c
	}
	if p.config.ReadKMSClient != nil {
		kmsClient = p.config.ReadKMSClient
	}
	m, _, err := manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, p.config.S3Bucket, p.config.S3Prefix,
		p.config.UploadID, manifest.DownloadOptions{})
	return m, err
}

// sentObjectKeys returns the key of every data object this run sent a PUT
// for, each once: the chunks (as a failed run's cleanup gathers them) and
// the direct files.
func (p *Pipeline) sentObjectKeys() []string {
	p.uploadedKeysMu.Lock()
	rel := append([]string(nil), p.uploadedKeys...)
	p.uploadedKeysMu.Unlock()
	if p.multiPrefixUploader != nil {
		rel = append(rel, p.multiPrefixUploader.SentKeys()...)
	}
	if p.s3Uploader != nil {
		rel = append(rel, p.s3Uploader.SentKeys()...)
	}
	var keys []string
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range rel {
		add(objectKeyFor(p.config.S3Prefix, k))
	}
	if p.directUploader != nil {
		for _, k := range p.directUploader.SentKeys() {
			add(k)
		}
	}
	return keys
}

// landedCheck is what checkLanded found.
type landedCheck struct {
	differ       []string // keys the stored manifest names that hold other bytes, or bytes that can't be told
	unnamed      []string // keys this run stored that the stored manifest doesn't name
	unnamedSizes []int64  // each one's size, as ours records it, 0 when it doesn't
}

// recordedObject is what a manifest records of an object it names: a
// chunk's checksum and size, or a direct file's ETag, checksum and size.
type recordedObject struct {
	checksum, etag string
	size           int64
}

// same reports whether r and o, two manifests' records of one key, record
// the same bytes. A record with nothing to compare by is told apart.
func (r recordedObject) same(o recordedObject) bool {
	switch {
	case r.etag != "" && o.etag != "":
		return r.etag == o.etag && r.size == o.size
	case r.checksum != "" && o.checksum != "":
		return r.checksum == o.checksum && r.size == o.size
	}
	return false
}

// recordedObjects indexes what m records of each object it names, by its
// resolved key under prefix in bucket: its chunks, and its direct files.
func recordedObjects(m *manifest.Manifest, prefix, bucket string) map[string]recordedObject {
	out := map[string]recordedObject{}
	if m == nil {
		return out
	}
	resolve := func(k string) string {
		if m.Prefix != "" {
			return manifest.ResolveObjectKey(m.Prefix, bucket, k)
		}
		return manifest.ResolveObjectKey(prefix, bucket, k)
	}
	for _, c := range m.Chunks {
		out[resolve(c.S3Key)] = recordedObject{checksum: c.Checksum, size: c.CompressedSize}
	}
	for _, f := range m.Files {
		if key := resolve(f.S3Key); f.S3Key != "" {
			if _, chunk := out[key]; !chunk {
				out[key] = recordedObject{checksum: f.Checksum, etag: f.ObjectETag, size: f.Size}
			}
		}
	}
	return out
}

// checkLanded compares what this run stored, at sent, which ours, the
// manifest it sent, records, with what stored, the manifest stored at its
// key, records of the same keys (#3154 review, round 1). A chunk's record is
// the SHA-256 and size of its bytes, a direct file's the ETag S3 gave its PUT,
// or its checksum, and size.
func checkLanded(sent []string, ours, stored *manifest.Manifest, prefix, bucket string) landedCheck {
	mine, theirs := recordedObjects(ours, prefix, bucket), recordedObjects(stored, prefix, bucket)
	var l landedCheck
	for _, key := range sent {
		rec, named := theirs[manifest.ResolveObjectKey(prefix, bucket, key)]
		got := mine[manifest.ResolveObjectKey(prefix, bucket, key)]
		switch {
		case !named:
			l.unnamed = append(l.unnamed, key)
			l.unnamedSizes = append(l.unnamedSizes, got.size)
		case !got.same(rec):
			l.differ = append(l.differ, key)
		}
	}
	return l
}

// landedLeft says what is left under the upload that no manifest names, as a
// sentence that ends with its keys, to go before the error's cause: keys,
// with sizes, this run stored that the stored manifest doesn't name, and the
// upload's partial manifest, if it is stored. "" when nothing is.
func (p *Pipeline) landedLeft(ctx context.Context, keys []string, sizes []int64) string {
	keys, sizes = append([]string(nil), keys...), append([]int64(nil), sizes...)
	if key, size, ok := p.storedPartial(ctx); ok {
		keys, sizes = append(keys, key), append(sizes, size)
	}
	if len(keys) == 0 {
		return ""
	}
	var total int64
	for _, s := range sizes {
		total += s
	}
	return fmt.Sprintf(". Left under the upload, named by no manifest and billed: %d object(s), %d bytes: %s",
		len(keys), total, p.landedKeys(keys))
}

// storedPartial returns the key and size of the upload's partial manifest,
// when it is stored.
func (p *Pipeline) storedPartial(ctx context.Context) (string, int64, bool) {
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return "", 0, false
	}
	name := manifest.PartialManifestFileNameGZ
	if p.config.EncryptManifest {
		name = manifest.PartialEncryptedManifestFileNameGZ
	}
	key := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, name)
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.config.S3Bucket), Key: aws.String(key)})
	if err != nil {
		return "", 0, false
	}
	return key, aws.ToInt64(head.ContentLength), true
}

// landedKeys names the first landedShown of keys, as s3:// URLs, and how
// many more there are.
func (p *Pipeline) landedKeys(keys []string) string {
	shown := make([]string, 0, landedShown)
	for i, k := range keys {
		if i == landedShown {
			break
		}
		shown = append(shown, "s3://"+p.config.S3Bucket+"/"+k)
	}
	s := strings.Join(shown, ", ")
	if len(keys) > landedShown {
		s += fmt.Sprintf(" (and %d more)", len(keys)-landedShown)
	}
	return s
}
