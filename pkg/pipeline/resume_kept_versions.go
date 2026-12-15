package pipeline

import (
	"context"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// otherNames returns, by key, the uploads other than the one a resume
// stores whose manifests name an object there (#2381), or an error when
// they couldn't all be listed and read. A nil otherNames is a dataset that
// holds no other manifest.
type otherNames func(ctx context.Context) (map[string][]string, error)

// datasetNames is the otherNames of the dataset under prefix in bucket: the
// keys the final and partial manifests of each upload there but skip, the
// ID it is stored as, name, read with client and kmsClient. It reads them
// once, the first time it is called.
func datasetNames(client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, skip string) otherNames {
	var once sync.Once
	var named map[string][]string
	var err error
	return func(ctx context.Context) (map[string][]string, error) {
		once.Do(func() { named, err = readDatasetNames(ctx, client, kmsClient, bucket, prefix, skip) })
		return named, err
	}
}

// readDatasetNames is datasetNames' read. An object is named at every key
// a read of the manifest may find it at, its key and its Alternates, and
// with the copy a resume kept of a direct file under the prefix as path.Join
// cleaned it (manifest.CleanedCopyKey), as `cargoship delete` counts it
// (#1432, keysNotNamedBy). A manifest that can't be read is an error, as it
// is for delete: what it names is unknown. One stored under another upload's
// ID, a copy or a move, is too (#1426).
func readDatasetNames(ctx context.Context, client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix,
	skip string) (map[string][]string, error) {
	finals, partials, err := manifestIDs(ctx, client, bucket, prefix)
	if err != nil {
		return nil, fmt.Errorf("list the uploads under s3://%s/%s: %w", bucket, manifest.UploadsPrefix(prefix), err)
	}
	named := map[string][]string{}
	add := func(m *manifest.Manifest, id string) {
		at := manifest.NewObjectKeys(m, prefix)
		name := func(k string) {
			if !slices.Contains(named[k], id) {
				named[k] = append(named[k], id)
			}
		}
		for _, k := range manifest.OwnObjectKeys(m, prefix) {
			name(k)
			for _, alt := range at.Alternates(k) {
				name(alt)
			}
			if c, _, ok := manifest.CleanedCopyKey(prefix, k); ok {
				name(c)
			}
		}
	}
	for _, id := range finals {
		if id == skip {
			continue
		}
		m, _, err := manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, bucket, prefix, id, manifest.DownloadOptions{})
		switch {
		case manifest.IsNotFound(err): // deleted since the listing
			continue
		case err != nil:
			return nil, fmt.Errorf("read the manifest of upload %s: %w", id, err)
		}
		add(m, id)
	}
	for _, id := range partials {
		if id == skip || slices.Contains(finals, id) {
			continue
		}
		m, err := manifest.DownloadPartialManifestFromS3WithDecryption(ctx, client, kmsClient, bucket, prefix, id)
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("read the partial manifest of upload %s: %w", id, err)
		case m.UploadID != id:
			return nil, fmt.Errorf("read the partial manifest of upload %s: %w", id,
				&manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID})
		}
		add(m, id)
	}
	return named, nil
}

// manifestIDs lists the IDs of the uploads under prefix in bucket that have
// a final manifest, and those that have a partial one, at the current and
// the legacy location (manifest.UploadsPrefixes), each once, in listing
// order.
func manifestIDs(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string) (finals, partials []string,
	err error) {
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, nil, err
			}
			for _, o := range page.Contents {
				id, name, ok := manifest.UploadIDFromKey(lp, aws.ToString(o.Key))
				switch {
				case !ok:
				case isFinalManifest(name) && !slices.Contains(finals, id):
					finals = append(finals, id)
				case isPartialManifest(name) && !slices.Contains(partials, id):
					partials = append(partials, id)
				}
			}
		}
	}
	return finals, partials, nil
}

// isFinalManifest reports whether name, an object in an upload's root, is
// a final manifest: plaintext or encrypted, compressed or not.
func isFinalManifest(name string) bool {
	switch name {
	case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
		return true
	}
	return false
}

// isPartialManifest reports whether name, an object in an upload's root, is
// a partial manifest, plaintext or encrypted.
func isPartialManifest(name string) bool {
	return name == manifest.PartialManifestFileNameGZ || name == manifest.PartialEncryptedManifestFileNameGZ
}

// readKMS is the KMS client the resume reads other uploads' manifests with,
// the one config holds, or none.
func readKMS(config *PipelineConfig) encryption.KMSClient {
	if c, ok := config.KMSClient.(*kms.Client); ok && c != nil {
		return c
	}
	return nil
}

// resumeRoots returns the roots a run of upload id under prefix stores its
// objects in: its root under the prefix normalized, under the prefix as
// typed when that differs (sweepRoots), and its files/ root under the prefix
// as path.Join cleaned it, where a direct upload before #2052 stored its
// files, when there is one (manifest.CleanedFilesRoot).
func resumeRoots(prefix, id string) []string {
	roots := []string{manifest.UploadKey(prefix, id, "")}
	if stored := objectKeyFor(prefix, "uploads/"+id+"/"); stored != roots[0] {
		roots = append(roots, stored)
	}
	if c := manifest.CleanedFilesRoot(prefix, id); c != "" {
		roots = append(roots, c)
	}
	return roots
}

// refusePrunedResume refuses a resume that runs as a new upload under the
// ID it resumes, which has neither a final nor a partial manifest stored,
// when another upload's manifest under the prefix names an object stored
// under that ID (#2381). Such an upload completed, and `cargoship dataset
// prune` removed its manifest and kept the objects of it that the version
// it compacted reads; a resume of it, as by `create upload --resume
// --upload-id` on a host without its state, stored its chunks and files at
// those keys, and its sweep then deleted those its manifest doesn't name.
// The version no longer restored. A run with no partial manifest stored
// little or nothing, so manifests it can't read refuse it too: whether one
// of them names such an object is unknown. A ghostship cycle resumes its own
// upload, from its own state, and its writer may not read the dataset's
// manifests, so it isn't checked.
func refusePrunedResume(ctx context.Context, config *PipelineConfig) error {
	client, ok := config.S3Client.(*s3.Client)
	if !ok || client == nil || config.SyncCycle == resume.CycleGhostship {
		return nil
	}
	id, b, prefix := config.ResumeUploadID, config.S3Bucket, config.S3Prefix
	named, err := datasetNames(client, readKMS(config), b, prefix, id)(ctx)
	if err != nil {
		return fmt.Errorf("refusing to resume upload %s: none of its manifests is stored under s3://%s/%s, and the "+
			"manifests stored there couldn't all be read to check that none names an object stored under its ID, as "+
			"a version `cargoship dataset prune` compacted names the objects of the versions it removed (%w). A run "+
			"under its ID would store its files over such an object. Nothing was stored; fix the access and retry, or "+
			"start a new upload instead, without --resume and --upload-id", id, b, manifest.UploadsPrefix(prefix), err)
	}
	roots := resumeRoots(prefix, id)
	var keys, by []string
	for k, ids := range named {
		if slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(k, r) }) {
			keys = append(keys, k)
			for _, u := range ids {
				if !slices.Contains(by, u) {
					by = append(by, u)
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	sort.Strings(by)
	return fmt.Errorf("refusing to resume upload %s: none of its manifests is stored under s3://%s/%s, but %s %s %d "+
		"%s stored under its ID, s3://%s/%s among them. Most likely it completed, and `cargoship dataset prune` "+
		"removed its manifest and kept what a later version reads. A run under its ID stores its files at those keys and then "+
		"removes what its own manifest doesn't name, so that version would no longer restore. Nothing was stored; "+
		"start a new upload instead, without --resume and --upload-id", id, b, manifest.UploadsPrefix(prefix),
		plural(len(by), "upload", "uploads"), strings.Join(by, ", ")+plural(len(by), " names", " name"), len(keys),
		plural(len(keys), "object", "objects"), b, keys[0])
}

// otherSpellings returns the spellings of prefix, other than as it is typed,
// that path.Join cleans to the same path (#2381): the prefix as it cleans
// it, x/y for x//y (manifest.CleanedPrefix), or the bucket root, "", for one
// that cleans to it, as x/.. does; or, for a prefix it leaves as it is, that
// prefix with one "//" or "/./" between two of its segments, x//y and x/./y
// for x/y. A direct upload before #2052 to such a spelling
// stored its files under the prefix cleaned, apart from its manifests, and a
// store that maps keys onto a filesystem holds the objects of the two
// spellings as one. A spelling with more than one such segment, or a ".."
// one, isn't among them.
func otherSpellings(prefix string) []string {
	p := manifest.NormalizePrefix(prefix)
	if p == "" {
		return nil
	}
	switch c := path.Clean(p); {
	case c == ".":
		return []string{""} // the bucket root, which x/.. cleans to (#2107)
	case c == ".." || strings.HasPrefix(c, "../"):
		return nil // above the bucket root, where nothing is stored
	case c != p:
		return []string{c} // manifest.CleanedPrefix
	}
	segs := strings.Split(p, "/")
	var out []string
	for i := 1; i < len(segs); i++ {
		head, tail := strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")
		out = append(out, head+"//"+tail, head+"/./"+tail)
	}
	return out
}

// refuseOtherSpelling refuses to resume upload id under prefix when a
// manifest of it, final or partial, is stored under another spelling of the
// prefix (otherSpellings, #2381). The check of a completed upload
// (refuseCompletedResume) looked only under the prefix as this run spells
// it, so a completed upload's ID, resumed with --upload-id under another
// spelling on a host without its state, ran as a new upload under that ID:
// it stored its files where the upload's are, and its sweep deleted those its
// own manifest doesn't name. A listing that fails is said, and doesn't stop
// the resume: a policy that scopes s3:ListBucket to the prefix refuses it. A
// ghostship cycle's prefix is its signed config's, never retyped, so it isn't
// checked.
func refuseOtherSpelling(ctx context.Context, config *PipelineConfig) error {
	client, ok := config.S3Client.(s3.ListObjectsV2APIClient)
	if !ok || client == nil || config.SyncCycle == resume.CycleGhostship {
		return nil
	}
	id, b, typed := config.ResumeUploadID, config.S3Bucket, manifest.NormalizePrefix(config.S3Prefix)
	for _, sp := range otherSpellings(config.S3Prefix) {
		key, final, err := manifestUnder(ctx, client, b, sp, id)
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "⚠️  Could not check whether upload %s is stored under s3://%s/%s, another spelling of "+
				"this prefix (%v). If it is, resuming it here can store this run's files over its files\n", id, b,
				manifest.UploadsPrefix(sp), err)
			continue
		case key == "":
			continue
		case final:
			return fmt.Errorf("refusing to resume upload %s under s3://%s/%s: it is complete under s3://%s/%s, "+
				"another spelling of this prefix that path.Join cleans to the same path (its manifest is s3://%s/%s). "+
				"A run under its ID here stores its files where that upload's are, and then removes those its own "+
				"manifest doesn't name. Nothing was stored; start a new upload instead, without --resume and "+
				"--upload-id", id, b, typed, b, sp, b, key)
		default:
			return fmt.Errorf("refusing to resume upload %s under s3://%s/%s: it was started under s3://%s/%s, "+
				"another spelling of this prefix that path.Join cleans to the same path (its partial manifest is "+
				"s3://%s/%s). A run under its ID here stores its files where that upload's are, and then removes "+
				"those its own manifest doesn't name. Nothing was stored; resume it under s3://%s/%s, the prefix it "+
				"was started with", id, b, typed, b, sp, b, key, b, sp)
		}
	}
	return nil
}

// manifestUnder returns the key of a manifest of upload id under prefix,
// final or partial, at the current or the legacy location
// (manifest.UploadsPrefixes), and whether it is a final one; "" when there
// is none. A final manifest is returned before a partial one.
func manifestUnder(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string) (string, bool, error) {
	partial := ""
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		root := lp + id + "/"
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(root + "manifest.")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return "", false, err
			}
			for _, o := range page.Contents {
				key := aws.ToString(o.Key)
				name, under := strings.CutPrefix(key, root)
				switch {
				case !under:
				case isFinalManifest(name):
					return key, true, nil
				case isPartialManifest(name) && partial == "":
					partial = key
				}
			}
		}
	}
	return partial, false, nil
}

// keptNamed returns those of objs, objects the sweep would take for a
// stopped run's under roots, that no other upload's manifest names (names,
// #2381). One that another names is that upload's, as a version `cargoship
// dataset prune` compacted names the objects of the versions it removed: it
// is kept and said, and not counted, as it isn't a stopped run's. When the
// manifests couldn't all be read, every one is kept, said, and counted in
// Result.Undeleted, as an object the sweep couldn't check is (keptUnchecked).
// who is "run" or "cycle".
func (p *Pipeline) keptNamed(ctx context.Context, objs []sweptObject, names otherNames, roots []string,
	who string) []sweptObject {
	if len(objs) == 0 || names == nil {
		return objs
	}
	b := p.config.S3Bucket
	named, err := names(ctx)
	if err != nil {
		bytes, keys := p.keptCounted(objs)
		stays, them := "They stay", "them"
		if len(objs) == 1 {
			stays, them = "It stays", "it"
		}
		fmt.Fprintf(os.Stderr, "⚠️  Kept %d %s (%s) a stopped %s may have left under s3://%s/%s: the manifests of the "+
			"uploads under s3://%s/%s couldn't all be read to check that none names %s (%v), and a version `cargoship "+
			"dataset prune` compacted names the objects of the versions it removed. %s billed; the budget counts %s, "+
			"as it counts an object the resume couldn't delete: %s\n", len(objs), plural(len(objs), "object", "objects"),
			sweptBytes(bytes), who, b, roots[0], b, manifest.UploadsPrefix(p.config.S3Prefix), them, err, stays, them, keys)
		return nil
	}
	var free, kept []sweptObject
	var by []string
	for _, o := range objs {
		ids := named[o.key]
		if len(ids) == 0 {
			free = append(free, o)
			continue
		}
		kept = append(kept, o)
		for _, id := range ids {
			if !slices.Contains(by, id) {
				by = append(by, id)
			}
		}
	}
	if len(kept) == 0 {
		return free
	}
	sort.Strings(by)
	var bytes int64
	var keys []string
	for i, o := range kept {
		bytes += o.bytes
		if i < unnamedShown {
			keys = append(keys, "s3://"+b+"/"+o.key)
		}
	}
	if n := len(kept) - unnamedShown; n > 0 {
		keys = append(keys, fmt.Sprintf("and %d more", n))
	}
	they, are, them := "they", "are", "them"
	if len(kept) == 1 {
		they, are, them = "it", "is", "it"
	}
	whose := "its"
	if len(by) > 1 {
		whose = "their"
	}
	fmt.Fprintf(os.Stderr, "⚠️  Kept %d %s (%s) under s3://%s/%s that this upload's manifest doesn't name: %s %s %s %s, "+
		"so %s %s %s data, not what a stopped %s left (#2381). An upload whose manifest `cargoship dataset prune` "+
		"removed keeps the objects a later version reads, and a resume under its ID finds them in its root. Leave %s: "+
		"%s\n", len(kept), plural(len(kept), "object", "objects"), sweptBytes(bytes), b, roots[0],
		plural(len(by), "upload", "uploads"), strings.Join(by, ", "), plural(len(by), "names", "name"), them, they, are,
		whose, who, them, strings.Join(keys, ", "))
	return free
}
