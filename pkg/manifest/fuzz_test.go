package manifest

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// FuzzFromJSON checks that deserializing arbitrary bytes never panics. FromJSON
// is fed manifest data downloaded from S3 / read from disk, so it must degrade
// to an error on garbage input rather than crash.
func FuzzFromJSON(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":"2.0","files":[]}`))
	f.Add([]byte(`{"total_files":9223372036854775807}`))
	f.Add([]byte(`not json`))
	f.Add([]byte(``))
	f.Add([]byte(`{"files":[{"path":"a","size":-1}]}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		// Must not panic. An error return is fine; a *Manifest is fine.
		_, _ = FromJSON(data)
	})
}

// FuzzFromJSONAuto checks the auto-detecting deserializer against arbitrary
// bytes, including inputs that begin with the gzip magic number (0x1f 0x8b) but
// carry a malformed gzip body — the path most likely to mishandle input.
func FuzzFromJSONAuto(f *testing.F) {
	f.Add([]byte(`{"version":"2.0"}`))
	f.Add([]byte{GzipMagicNumber1, GzipMagicNumber2})             // gzip magic, truncated body
	f.Add([]byte{GzipMagicNumber1, GzipMagicNumber2, 0x08, 0x00}) // gzip magic + junk
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = FromJSONAuto(data)
	})
}

// FuzzManifestRoundTrip verifies the JSON round-trip is stable: a manifest built
// from fuzzed inputs, once serialized and parsed back, re-serializes to the same
// bytes. Catches field-tag/marshaling drift and lossy round-trips.
func FuzzManifestRoundTrip(f *testing.F) {
	f.Add("2.0", "upload-1", "bucket", "prefix", "us-east-1", int64(3), int64(1024), "file.txt")
	f.Add("", "", "", "", "", int64(0), int64(0), "")
	f.Add("2.0", "id", "b", "p", "eu-west-1", int64(-5), int64(1<<62), "π/日本語/file")
	f.Add("7", "id", "b", "p", "us-east-1", int64(1), int64(1), "f") // a refused major version (#921)

	f.Fuzz(func(t *testing.T, version, uploadID, bucket, prefix, region string,
		totalFiles, totalBytes int64, filePath string) {

		// The round-trip is byte-stable only for valid UTF-8: encoding/json
		// replaces invalid UTF-8 bytes with U+FFFD on marshal, so an invalid
		// byte wouldn't survive a second ToJSON. Every string the product puts
		// in a manifest (filesystem paths, generated IDs, region names) is
		// valid UTF-8, so restrict the fuzz domain to match reality.
		for _, s := range []string{version, uploadID, bucket, prefix, region, filePath} {
			if !utf8.ValidString(s) {
				t.Skip()
			}
		}

		m := &Manifest{
			Version:    version,
			UploadID:   uploadID,
			Bucket:     bucket,
			Prefix:     prefix,
			Region:     region,
			TotalFiles: totalFiles,
			TotalBytes: totalBytes,
			// Fixed timestamps so the round-trip is deterministic (UTC avoids
			// zone-offset formatting differences between marshal passes).
			CreatedAt: time.Unix(0, 0).UTC(),
			Files: []FileEntry{
				{Path: filePath, Size: totalBytes},
			},
		}

		data1, err := m.ToJSON()
		if err != nil {
			t.Skip() // some inputs (e.g. non-UTF-8) aren't JSON-encodable; not our concern here
		}

		m2, err := FromJSON(data1)
		if err != nil {
			// #921: a newer major format version is refused by design; the
			// round-trip property covers only versions this build reads.
			if checkMajorVersion(version) != nil {
				return
			}
			// #3168: so is a prefix or an upload ID in a form no release
			// since v0.58.0 records, "" or "a/b" as one.
			var form *recordedFormError
			if errors.As(err, &form) {
				return
			}
			t.Fatalf("FromJSON failed to parse output of ToJSON: %v\ndata: %q", err, data1)
		}

		data2, err := m2.ToJSON()
		if err != nil {
			t.Fatalf("re-serialize failed: %v", err)
		}

		if string(data1) != string(data2) {
			t.Fatalf("round-trip not stable:\nfirst:  %q\nsecond: %q", data1, data2)
		}
	})
}

// FuzzParseS3URL checks the S3 URL parser never panics and preserves its core
// invariant: for any accepted s3:// URL, the bucket is the first segment, and
// the prefix is the rest of the URL in its one normalized form (#1118): no
// leading or trailing slashes, so "s3://b//p/" and "s3://b/p" name the same
// prefix.
func FuzzParseS3URL(f *testing.F) {
	f.Add("s3://bucket/prefix/key")
	f.Add("s3://bucket")
	f.Add("s3://bucket/")
	f.Add("s3://bucket//")
	f.Add("s3://bucket//p//")
	f.Add("s3://")
	f.Add("http://not-s3")
	f.Add("")
	f.Add("s3://b/p/with spaces/日本語")

	f.Fuzz(func(t *testing.T, url string) {
		bucket, prefix, err := ParseS3URL(url)
		if err != nil {
			return // rejected input; nothing more to check
		}
		if strings.Contains(bucket, "/") {
			t.Fatalf("bucket %q of %q holds a slash", bucket, url)
		}
		if prefix != NormalizePrefix(prefix) {
			t.Fatalf("prefix %q of %q is not normalized", prefix, url)
		}
		rest, ok := strings.CutPrefix(url, "s3://"+bucket)
		if !ok || (rest != "" && rest[0] != '/') {
			t.Fatalf("reconstruct mismatch: url=%q -> bucket=%q", url, bucket)
		}
		if NormalizePrefix(rest) != prefix {
			t.Fatalf("reconstruct mismatch: url=%q -> bucket=%q prefix=%q", url, bucket, prefix)
		}
	})
}

// FuzzRestorePath fuzzes the restore path sanitizer, which is a SECURITY
// boundary: manifests record absolute source paths and a crafted (or corrupt)
// manifest can contain absolute paths, `..` segments, or Windows volume names.
// #282 was a real path traversal here — `filepath.Join(destDir, entry.Path)`
// escaped destDir — so this is exactly the code where table tests cover the
// cases someone thought of and miss the ones they didn't.
//
// The invariant is absolute and holds for every input:
//
//	restorePath either returns an error, or returns a path inside destDir.
//
// A violation is a path-traversal vulnerability, not merely a wrong answer.
// Both layout modes (dataset-relative and --flatten) and both empty and
// populated SourcePath roots are fuzzed, since the sanitizer's behavior depends
// on all of them.
func FuzzRestorePath(f *testing.F) {
	// Seeds: benign, plus the traversal shapes #282 was about.
	f.Add("data/a.txt", "", false)
	f.Add("/home/u/project/data/a.txt", "/home/u/project", false)
	f.Add("../../../etc/passwd", "", false)
	f.Add("/etc/passwd", "", false)
	f.Add("..", "", false)
	f.Add("../", "", true)
	f.Add("a/../../b", "/a", false)
	f.Add(`C:\Windows\system32`, "", false)
	f.Add("//../..//x", "", false)
	f.Add("", "", false)
	f.Add(".", "", true)
	f.Add("日本語/../../x", "", false)

	f.Fuzz(func(t *testing.T, entryPath, sourcePath string, flatten bool) {
		se := &SelectiveExtractor{
			manifest: &Manifest{SourcePath: sourcePath},
			flatten:  flatten,
		}

		// A fixed, absolute destination so containment is meaningful.
		destDir := t.TempDir()

		got, err := se.restorePath(destDir, entryPath)
		if err != nil {
			return // rejecting input is always an acceptable outcome
		}

		// THE invariant: an accepted path must stay inside destDir.
		absDest, aerr := filepath.Abs(destDir)
		if aerr != nil {
			t.Skipf("cannot resolve destDir: %v", aerr)
		}
		absGot, aerr := filepath.Abs(got)
		if aerr != nil {
			t.Fatalf("restorePath returned an unresolvable path %q (entry=%q): %v", got, entryPath, aerr)
		}
		if absGot != absDest && !strings.HasPrefix(absGot, absDest+string(filepath.Separator)) {
			t.Fatalf("PATH TRAVERSAL: entryPath=%q sourcePath=%q flatten=%v escaped destDir\n  destDir: %s\n  result:  %s",
				entryPath, sourcePath, flatten, absDest, absGot)
		}

		// A path equal to destDir itself is not a file location; the sanitizer
		// should have rejected it rather than returning the directory.
		if absGot == absDest {
			t.Fatalf("restorePath returned destDir itself for entryPath=%q (no filename component)", entryPath)
		}

		// In flatten mode the result must live directly in destDir — that is the
		// whole contract of --flatten (basename into the output dir).
		if flatten && filepath.Dir(absGot) != absDest {
			t.Fatalf("flatten=true produced a nested path: entryPath=%q -> %q (want direct child of %q)",
				entryPath, absGot, absDest)
		}

		// The shell shows a file at RestoreRelativePath and opens it there
		// after a restore, so it must name the path restore wrote (#1620).
		if !flatten {
			rel, rerr := RestoreRelativePath(se.manifest, entryPath)
			if rerr != nil || filepath.Join(destDir, filepath.FromSlash(rel)) != got {
				t.Fatalf("RestoreRelativePath disagrees with restorePath: entryPath=%q sourcePath=%q -> %q (%v), restored at %q",
					entryPath, sourcePath, rel, rerr, got)
			}
		}
	})
}

// FuzzResolveObjectKey fuzzes the S3 key normalizer, which has caused real
// bugs: #273 and #281 (full-URL keys), #1637 (a relative chunk key under a
// prefix or bucket it starts with). It is pure string surgery over prefix,
// bucket, and key — a good fuzz target. #3168: its domain is the keys a
// manifest read admits (FromJSON), no URL and no leading slash.
//
// Invariants:
//   - when prefix is non-empty, the result is prefix-scoped, and the same
//     for the prefix with or without surrounding slashes
//   - a relative chunk key resolves to prefix + "/" + key, whatever the prefix
//     and bucket (#1637)
//   - the result has no leading slash, and resolving it again gives it
//   - the function never panics
func FuzzResolveObjectKey(f *testing.F) {
	f.Add("prefix", "bucket", "prefix/uploads/x/chunk-0.tar.zst")
	f.Add("", "", "")
	f.Add("p", "b", "://")
	f.Add("p", "b", "://nohost")
	f.Add("prefix", "prefix", "prefix/prefix/k")
	f.Add("prefix", "bucket", "prefix/uploads/x/weird://name.txt")
	// #1637: a relative chunk key under a prefix or in a bucket it starts with.
	f.Add("uploads", "b", "uploads/x/shard-0/chunk-0.tar.zst")
	f.Add("p", "uploads", "uploads/x/shard-0/chunk-0.tar.zst")
	f.Add("", "uploads", "uploads/x/files/a.txt")
	f.Add("x/..", "b", "uploads/u/files/a.txt")
	f.Add("a/b/..", "b", "a/uploads/v/shard-0/chunk-0.tar.zst")
	// #3168: the keys a manifest read admits, under the prefix "uploads",
	// whose relative chunk keys start with it, and one it refuses there,
	// which the fuzzer found resolves to a relative chunk key's shape.
	f.Add("uploads", "b", "uploads/20261201-0000000000000001/shard-0/chunk-0.tar.zst")
	f.Add("uploads", "b", "uploads/uploads/20261201-0000000000000001/shard-0/chunk-0.tar.zst")
	f.Add("uploads", "b", "uploads/uploads/20261201-0000000000000001/files/a.txt")
	f.Add("uploads", "0", "0/shard-0/chunk-0")

	f.Fuzz(func(t *testing.T, prefix, bucket, s3Key string) {
		// A manifest Prefix is an S3 key prefix, never a URL. #3168: nor is a
		// stored S3Key a URL, or one with a leading slash: a manifest that
		// records one is refused where it is read (FromJSON), and its keys
		// are never resolved.
		if strings.Contains(prefix, "://") || strings.HasPrefix(s3Key, "/") {
			t.Skip()
		}
		if u, err := url.Parse(s3Key); err == nil && u.Scheme != "" && u.Host != "" {
			t.Skip()
		}

		got := ResolveObjectKey(prefix, bucket, s3Key)

		// The uploaders write a chunk at prefix + "/" + its recorded key, so a
		// relative chunk key resolves there even when it starts with the prefix
		// or the bucket (#1637).
		if isRelativeChunkKey(s3Key) {
			if want := joinPrefix(strings.Trim(prefix, "/"), s3Key); got != want {
				t.Fatalf("relative chunk key not joined with the prefix: prefix=%q bucket=%q s3Key=%q -> %q, want %q",
					prefix, bucket, s3Key, got, want)
			}
		}

		// With a non-empty prefix the key must be prefix-scoped, otherwise the
		// object is addressed outside the upload's namespace. Scoping is checked
		// against the slash-trimmed prefix, since surrounding slashes are not
		// part of an S3 prefix ("archives/" and "archives" name the same
		// namespace, and "archives//key" would be a distinct object).
		if trimmed := strings.Trim(prefix, "/"); trimmed != "" && got != "" {
			if got != trimmed && !strings.HasPrefix(got, trimmed+"/") {
				t.Fatalf("resolved key is not prefix-scoped: prefix=%q bucket=%q s3Key=%q -> %q",
					prefix, bucket, s3Key, got)
			}
			// Surrounding slashes on a prefix are not significant, so resolving
			// with either must give the same key.
			if alt := ResolveObjectKey(trimmed, bucket, s3Key); alt != got {
				t.Fatalf("prefix slash sensitivity: prefix=%q vs %q, bucket=%q s3Key=%q -> %q vs %q",
					prefix, trimmed, bucket, s3Key, got, alt)
			}
		}

		// A resolved key must never have a leading slash: S3 would treat
		// "/key" and "key" as different objects.
		if strings.HasPrefix(got, "/") {
			t.Fatalf("resolved key has a leading slash: prefix=%q bucket=%q s3Key=%q -> %q",
				prefix, bucket, s3Key, got)
		}

		// Resolution is idempotent: feeding an already-resolved key back in must
		// be a no-op, or a key could pick up the prefix twice as it passes
		// through layers (verify -> restore) that each resolve. #3168: for a
		// key a manifest read admits (recordedChunkKey, recordedDirectKey),
		// the only keys resolved. One it refuses, as "x/shard-0/chunk-0" under
		// the prefix "uploads", can resolve to a relative chunk key's shape.
		canon, ok := CanonicalPrefix(prefix)
		if ok && (recordedChunkKey(canon, s3Key) || recordedDirectKey(canon, s3Key)) {
			if again := ResolveObjectKey(prefix, bucket, got); again != got {
				t.Fatalf("not idempotent: prefix=%q bucket=%q s3Key=%q -> %q -> %q",
					prefix, bucket, s3Key, got, again)
			}
		}
	})
}

// FuzzValidateAgainstSchema differentially fuzzes the hand-rolled draft-07
// subset validator (schema_validate.go) against the real struct unmarshal.
// Hand-written validators are a canonical fuzz target, but a crash-only fuzz
// would miss the more valuable class of bug: DRIFT between what the product
// accepts and what the published schema claims.
//
// Invariants:
//   - never panics on arbitrary bytes (it is fed manifests downloaded from S3)
//   - a manifest that FromJSON accepts, re-serialized canonically by the product
//     itself, must validate cleanly against the schema. Any violation there means
//     the product writes manifests its own published schema rejects (#274).
func FuzzValidateAgainstSchema(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":"2.0","upload_id":"u","files":[]}`))
	f.Add([]byte(`{"version":"2.0","files":[{"path":"a.txt","size":1}]}`))
	f.Add([]byte(`{"files":"not-an-array"}`))
	f.Add([]byte(`{"total_files":"not-a-number"}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))
	f.Add([]byte(`not json`))
	f.Add([]byte(``))

	f.Fuzz(func(t *testing.T, data []byte) {
		// 1. Must never panic on arbitrary input.
		_, _ = ValidateAgainstSchema(data)

		// 2. Differential check. Only proceed for input the product itself
		//    accepts as a manifest.
		m, err := FromJSON(data)
		if err != nil || m == nil {
			return
		}

		// Re-serialize through the product's own writer. This is the exact byte
		// shape CargoShip uploads, so it MUST satisfy the published schema —
		// regardless of how odd the fuzzer's field values are. (Fuzzing the raw
		// input directly would flag inputs that merely tolerate extra fields;
		// what matters is that what we WRITE complies.)
		out, err := m.ToJSON()
		if err != nil {
			return
		}

		violations, err := ValidateAgainstSchema(out)
		if err != nil {
			t.Fatalf("schema validation errored on product-generated manifest: %v\njson: %s", err, out)
		}
		if len(violations) > 0 {
			t.Fatalf("product-generated manifest violates its own published schema (#274):\n  violations: %v\n  json: %s",
				violations, out)
		}
	})
}
