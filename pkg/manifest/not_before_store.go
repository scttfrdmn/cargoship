package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ErrNotPatched is the error StoreNotBefore returns, wrapped, when the
// manifest's JSON can't be stored again with not_before alone changed:
// nothing is sent then.
var ErrNotPatched = errors.New("the manifest can't be stored again with only not_before changed")

// StoreNotBefore stores the manifest of upload uploadID under prefix in
// bucket again, recording that a read by date counts the version from at
// (NotBefore), as dataset prune stamps a version it keeps (#3005). src is
// the read of it (DownloadOptions.ETag), from its key at the normalized
// location (UploadKey(prefix, uploadID, ManifestFileNameGZ)), which is where
// it is stored again: the prefix it was read under, not the one it records,
// which a dataset copied there records from where it was copied.
//
// The object stored is the one read, its JSON patched: the top-level
// not_before is set to at, and every other byte is kept, so a field this
// release doesn't know, which a later release stored, is stored again as it
// was (the #3035 review). A stamp that decoded the manifest into this
// release's struct and encoded it again dropped it. The JSON patched must
// decode, in this release, as the manifest read with NotBefore set to at,
// or nothing is sent (ErrNotPatched). So must the object be the one src read
// (ErrManifestChanged otherwise). It is stored compressed, with opts, as
// UploadToS3 stores a manifest, StoredUnder and IfUnchanged included. An
// encrypted manifest (--encrypt-manifest) is refused, as UploadToS3 refuses
// one: dataset prune refuses an encrypted dataset before it plans. It returns
// the manifest stored.
func StoreNotBefore(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string, src ManifestSource,
	at time.Time, opts ...WriteOption) (*Manifest, error) {
	key := UploadKey(prefix, uploadID, ManifestFileNameGZ)
	if src.Encrypted {
		return nil, fmt.Errorf("refusing to store the encrypted manifest of %s again in plaintext", uploadID)
	}
	if src.Key != key {
		return nil, fmt.Errorf("%w: the manifest of %s was read from s3://%s/%s, not from s3://%s/%s, where it would "+
			"be stored again", ErrNotPatched, uploadID, src.Bucket, src.Key, bucket, key)
	}
	body, etag, err := downloadS3ObjectETag(ctx, s3Client, bucket, key)
	if err != nil {
		return nil, fmt.Errorf("read s3://%s/%s again: %w", bucket, key, err)
	}
	if src.ETag != "" && etag != src.ETag {
		return nil, fmt.Errorf("%w: s3://%s/%s has ETag %s now, and had %s when it was read", ErrManifestChanged,
			bucket, key, etag, src.ETag)
	}
	plain := body
	if len(body) >= 2 && body[0] == 0x1f && body[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("read s3://%s/%s again: %w", bucket, key, err)
		}
		plain, err = readAllLimited(zr, MaxManifestJSONBytes, "decompressed manifest")
		if err != nil {
			return nil, fmt.Errorf("read s3://%s/%s again: %w", bucket, key, err)
		}
	}
	was, err := FromJSON(plain)
	if err != nil {
		return nil, fmt.Errorf("read s3://%s/%s again: %w", bucket, key, err)
	}
	if was.Encryption != nil && was.Encryption.ManifestEncrypted {
		return nil, fmt.Errorf("refusing to write manifest %s in plaintext: it is marked encrypted (--encrypt-manifest)", uploadID)
	}
	value, err := json.Marshal(at.UTC())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotPatched, err)
	}
	patched, err := withMember(plain, "not_before", value)
	if err != nil {
		return nil, fmt.Errorf("%w: s3://%s/%s: %w", ErrNotPatched, bucket, key, err)
	}
	stored, err := FromJSON(patched)
	if err != nil {
		return nil, fmt.Errorf("%w: s3://%s/%s, patched, doesn't read: %w", ErrNotPatched, bucket, key, err)
	}
	was.NotBefore = at.UTC()
	want, err := was.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotPatched, err)
	}
	got, err := stored.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotPatched, err)
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("%w: s3://%s/%s, patched, reads as another manifest than the one read with not_before "+
			"set", ErrNotPatched, bucket, key)
	}
	const what = "manifest"
	if err := checkWriteCounts(what, uploadID, len(stored.Files)+len(stored.UnstoredFiles), len(stored.Chunks)); err != nil {
		return nil, err
	}
	if err := checkWriteJSON(what, uploadID, len(patched)); err != nil {
		return nil, err
	}
	data, err := gzipBytes(patched)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize manifest: %w", err)
	}
	if err := checkWriteObject(what, uploadID, len(data)); err != nil {
		return nil, err
	}
	input := &s3.PutObjectInput{
		Bucket:          aws.String(bucket),
		Key:             aws.String(key),
		Body:            bytes.NewReader(data),
		ContentType:     aws.String("application/json"),
		ContentEncoding: aws.String("gzip"),
	}
	stored.applyManifestSSE(input)
	if err := putManifestObject(ctx, s3Client, input, data, manifestReadOrder(prefix, uploadID), opts); err != nil {
		return nil, fmt.Errorf("failed to upload manifest to S3: %w", err)
	}
	return stored, nil
}

// withMember returns data, a JSON object, with its member name set to
// value, which is JSON: in place, where data holds it, or added after its
// last member. Every other byte of data is kept. A name data holds twice is
// refused: which of the two a reader takes isn't a patch's to choose.
func withMember(data []byte, name string, value []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("it isn't a JSON object")
	}
	start, end := -1, -1 // of name's value
	last := int(dec.InputOffset())
	members := 0
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		off := int(dec.InputOffset())
		if off < len(raw) || !bytes.Equal(data[off-len(raw):off], raw) {
			return nil, fmt.Errorf("member %q isn't where its decoder read it", key)
		}
		if key == name {
			if start >= 0 {
				return nil, fmt.Errorf("it holds %q twice", name)
			}
			start, end = off-len(raw), off
		}
		last = off
		members++
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, errors.New("its object doesn't end")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows its object")
	}
	out := make([]byte, 0, len(data)+len(name)+len(value)+8)
	switch {
	case start >= 0:
		out = append(append(append(out, data[:start]...), value...), data[end:]...)
	case members == 0:
		out = append(out, data[:last]...)
		out = fmt.Appendf(out, "\n  %q: %s\n", name, value)
		out = append(out, data[last:]...)
	default:
		out = append(out, data[:last]...)
		out = fmt.Appendf(out, ",\n  %q: %s", name, value)
		out = append(out, data[last:]...)
	}
	return out, nil
}
