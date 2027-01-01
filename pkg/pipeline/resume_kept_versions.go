package pipeline

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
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
// keys under the roots of upload skip (underUpload) that the final and
// partial manifests of each other upload there name, read with client and
// kmsClient. It reads them the first time it is called, and keeps what a
// read found. #2381 review round 2: and only that. A read that fails is made
// again by the next call, so one failure as the resume starts, which it only
// warns of, doesn't keep everything its sweep would take, hours later,
// unasked. The calls are made one at a time.
func datasetNames(client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, skip string) otherNames {
	var mu sync.Mutex
	var named map[string][]string
	return func(ctx context.Context) (map[string][]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if named != nil {
			return named, nil
		}
		n, err := readDatasetNames(ctx, client, kmsClient, bucket, prefix, skip)
		if err != nil {
			return nil, err
		}
		named = n
		return named, nil
	}
}

// underUpload reports whether key is under a root upload id's objects can be
// stored at: one that ends in uploads/<id>/, at the bucket root or after a
// slash, under any spelling of the prefix (resumeRoots, sweepRoots). Only
// such a key is looked up in what datasetNames returns (#2381 review: it kept
// every key the dataset names).
func underUpload(key, id string) bool {
	seg := "uploads/" + id + "/"
	return strings.HasPrefix(key, seg) || strings.Contains(key, "/"+seg)
}

// readDatasetNames is datasetNames' read. An object is named at every key
// a read of the manifest may find it at, its key and its Alternates, and
// with the copy a resume kept of a direct file under the prefix as path.Join
// cleaned it (manifest.CleanedCopyKey), as `cargoship delete` counts it
// (#1432, keysNotNamedBy); of those, only the keys under skip's roots are
// kept (underUpload). A manifest that can't be read is an error, as it is
// for delete: what it names is unknown. One stored under another upload's
// ID, a copy or a move, is too (#1426). Each is read in the form its listing
// found it in (#2381 review): an upload that lists no encrypted manifest is
// read as plaintext, one GET, not after four GETs of the encrypted names.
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
			if underUpload(k, skip) && !slices.Contains(named[k], id) {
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
	hasFinal := map[string]bool{}
	for _, f := range finals {
		hasFinal[f.id] = true
		if f.id == skip {
			continue
		}
		var m *manifest.Manifest
		if f.encrypted {
			m, _, err = manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, bucket, prefix, f.id, manifest.DownloadOptions{})
		} else {
			m, _, err = manifest.DownloadPlaintextWithOptions(ctx, client, bucket, prefix, f.id, manifest.DownloadOptions{})
		}
		switch {
		case manifest.IsNotFound(err): // deleted since the listing
			continue
		case err != nil:
			return nil, fmt.Errorf("read the manifest of upload %s: %w", f.id, err)
		}
		add(m, f.id)
	}
	for _, pm := range partials {
		if pm.id == skip || hasFinal[pm.id] {
			continue
		}
		var m *manifest.Manifest
		name := manifest.PartialManifestFileNameGZ
		if pm.encrypted {
			name = manifest.PartialEncryptedManifestFileNameGZ
			m, err = manifest.DownloadPartialManifestFromS3WithDecryption(ctx, client, kmsClient, bucket, prefix, pm.id)
		} else {
			m, err = manifest.DownloadPartialManifestFromS3(ctx, client, bucket, prefix, pm.id)
		}
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			// #3166 review round 11: naming the object, as a final
			// manifest's read names it: the partial manifest's reader
			// names none, and a resume only warns of one it can't read.
			return nil, fmt.Errorf("read the partial manifest of upload %s, s3://%s/%s: %w", pm.id, bucket,
				manifest.UploadKey(prefix, pm.id, name), err)
		case m.UploadID != pm.id:
			return nil, fmt.Errorf("read the partial manifest of upload %s: %w", pm.id,
				&manifest.UploadIDMismatchError{Requested: pm.id, Recorded: m.UploadID})
		}
		add(m, pm.id)
	}
	return named, nil
}

// listedManifest is an upload manifestIDs lists a manifest of, and whether
// one it lists is encrypted.
type listedManifest struct {
	id        string
	encrypted bool
}

// manifestIDs lists the uploads under prefix in bucket that have a final
// manifest, and those that have a partial one, at the current and the legacy
// location (manifest.UploadsPrefixes), each once, in listing order, with
// whether a manifest of the kind it lists is encrypted.
func manifestIDs(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string) (finals, partials []listedManifest,
	err error) {
	note := func(list []listedManifest, id string, encrypted bool) []listedManifest {
		i := slices.IndexFunc(list, func(l listedManifest) bool { return l.id == id })
		if i < 0 {
			return append(list, listedManifest{id: id, encrypted: encrypted})
		}
		list[i].encrypted = list[i].encrypted || encrypted
		return list
	}
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, nil, err
			}
			for _, o := range page.Contents {
				id, name, ok := manifest.UploadIDFromKey(lp, aws.ToString(o.Key))
				switch {
				case !ok:
				case isFinalManifest(name):
					finals = note(finals, id, name == manifest.EncryptedManifestFileNameGZ ||
						name == manifest.EncryptedManifestFileName)
				case isPartialManifest(name):
					partials = note(partials, id, name == manifest.PartialEncryptedManifestFileNameGZ)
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

// readKMS is the KMS client the resume reads other uploads' manifests with:
// config's ReadKMSClient, or else its KMSClient, or none. #2381 review: a
// plaintext resume holds no KMSClient, so every --encrypt-manifest manifest
// under the prefix was unreadable to it, and the resume was refused, or its
// sweep kept everything, though the caller could decrypt them.
func readKMS(config *PipelineConfig) encryption.KMSClient {
	if config.ReadKMSClient != nil {
		return config.ReadKMSClient
	}
	if c, ok := config.KMSClient.(*kms.Client); ok && c != nil {
		return c
	}
	return nil
}

// resumeNames is what other uploads' manifests under config's prefix name
// under the roots of the upload it resumes (datasetNames), read with
// config's S3 client when it is one, or nil.
func resumeNames(config *PipelineConfig) otherNames {
	client, ok := config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return nil
	}
	return datasetNames(client, readKMS(config), config.S3Bucket, config.S3Prefix, config.ResumeUploadID)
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

// refuseNamedResume refuses a resume of upload config.ResumeUploadID when
// another upload's manifest under the prefix, which names says, names an
// object stored under that ID (#2381). Such an upload completed, and
// `cargoship dataset prune` removed its manifest and kept the objects of it
// that the version it compacted reads. A resume of it stored its chunks and
// files at those keys, and removed those its own manifest doesn't name, in
// its sweep and as replaced (deleteReplaced): the version no longer
// restored. partial is whether the resume found a partial manifest of the
// upload: with none, it runs as a new upload under the ID, as by `create
// upload --resume --upload-id` on a host without its state; with one, it
// resumes it, as when a prune before v0.52.0 left the upload's partial
// manifest (#2004), or a cycle's resume left its partial beside its final
// (#2381 review: only a resume with none was checked). When the manifests
// can't all be read, whether one of them names such an object is unknown. A
// resume with no partial manifest of an upload stored little or nothing, so
// it is refused then too. One with a partial manifest is only warned, as a
// manifest under the destination its other checks can't read is a warning
// (#1759, #2081): it reads them again once its manifest is stored, and its
// sweep (keptNamed) and its delete of what it left out of its manifest
// (keptReplaced) keep what one that still can't be read may name. So is a
// ghostship cycle's, whose writer may not read the dataset's manifests, by
// design, and, review round 2, a sync's, which saves no partial manifest
// however much it stored (newSyncPipelineConfig). The remedy a refusal names
// is namedRemedy's.
func refuseNamedResume(ctx context.Context, config *PipelineConfig, names otherNames, partial bool) error {
	if names == nil {
		return nil
	}
	id, b, prefix := config.ResumeUploadID, config.S3Bucket, config.S3Prefix
	stored := fmt.Sprintf("none of its manifests is stored under s3://%s/%s", b, manifest.UploadsPrefix(prefix))
	most := "Most likely it completed, and `cargoship dataset prune` removed its manifest and kept what a later version reads"
	if partial {
		stored = fmt.Sprintf("its partial manifest is stored under s3://%s/%s", b, manifest.UploadsPrefix(prefix))
		most = "Most likely it completed, and `cargoship dataset prune` removed its final manifest, kept what a later " +
			"version reads, and left its partial manifest, as a prune before v0.52.0 did"
	}
	named, err := names(ctx)
	if err != nil {
		cycle := config.SyncCycle == resume.CycleGhostship
		if cycle || partial || config.SyncCycle == resume.CycleSync {
			// A cycle deletes nothing (reportUnnamed).
			then := "this cycle can store its files over them"
			if !cycle {
				then = "this resume can store its files over them, but it removes none of them: once its manifest " +
					"is stored it reads those manifests again, and keeps each object it would remove that one names, " +
					"or, if they still can't all be read, each one, which the budget counts"
			}
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not read the manifests stored under s3://%s/%s to check that none names an "+
				"object stored under upload %s (%v). A version `cargoship dataset prune` compacted names the objects of the "+
				"versions it removed; if one names this upload's, %s\n", b, manifest.UploadsPrefix(prefix), id, err, then)
			return nil
		}
		// #3166 review round 10, rule H: fixing the access is no way on from
		// a manifest the format floor refuses, whose refusal gives its own.
		fix := "fix the access and retry, or "
		if floor.Refused(err) {
			fix = ""
		}
		return fmt.Errorf("refusing to resume upload %s: %s, and the manifests stored there couldn't all be read to "+
			"check that none names an object stored under its ID, as a version `cargoship dataset prune` compacted "+
			"names the objects of the versions it removed (%w). A run under its ID would store its files over such an "+
			"object, and remove those its own manifest doesn't name. Nothing was stored; %s%s", id, stored, err, fix,
			namedRemedy(config))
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
	return fmt.Errorf("refusing to resume upload %s: %s, but %s %s %d %s stored under its ID, s3://%s/%s among "+
		"them. %s. A run under its ID stores its files at those keys and then removes what its own manifest doesn't "+
		"name, so that version would no longer restore. Nothing was stored; %s", id, stored,
		plural(len(by), "upload", "uploads"), strings.Join(by, ", ")+plural(len(by), " names", " name"), len(keys),
		plural(len(keys), "object", "objects"), b, keys[0], most, namedRemedy(config))
}

// namedRemedy is what a refusal of a resume of config's upload says to do
// instead (#2381 review round 2): start a new upload. A cycle's resume is
// `cargoship resume <id>` of its local state, with no --resume or
// --upload-id to leave out, so it says to remove that state, and what
// starts afresh then.
func namedRemedy(config *PipelineConfig) string {
	clean := "`cargoship resume clean " + shellarg.Quote(config.ResumeUploadID) + "`"
	switch config.SyncCycle {
	case resume.CycleGhostship:
		return "remove its local resume state with " + clean + ", and the agent's next cycle starts afresh"
	case resume.CycleSync:
		return "remove its local resume state with " + clean + ", and the next `cargoship sync` stores a new version"
	}
	return "start a new upload instead, without --resume and --upload-id, and remove any local resume state of " +
		"this upload with " + clean
}

// otherSpellings returns the spellings of prefix, other than as it is typed,
// that path.Join cleans to the same path (#2381): the prefix as it cleans
// it, x/y for x//y (manifest.CleanedPrefix); that path with a "./" before it
// or a "/." after it, ./x/y and x/y/.; and that path with one "//" or "/./"
// between two of its segments, x//y and x/./y, but for the one typed. A
// prefix that cleans to the bucket root, as x/.. does, has the root's two:
// "" and ".". #2381 review: for a prefix typed unclean, only the cleaned one
// was returned, so an upload under x/./y was resumed under x//y, and its
// files were swept. Review round 2: none had a "./" before it or a "/."
// after it, so a prefix of one segment, and the bucket root, had none at
// all: an upload under top/y/. resumed under top/y had its files deleted
// and overwritten, and its manifest no longer read. A direct upload before
// #2052 to such a spelling stored its files under the prefix cleaned, apart
// from its manifests, and a store that maps keys onto a filesystem holds the
// objects of the two spellings as one. A spelling with more than one such
// segment, or a ".." one, isn't among them.
func otherSpellings(prefix string) []string {
	p := manifest.NormalizePrefix(prefix)
	c := path.Clean(p) // "." for the bucket root, "" (#2107)
	var all []string
	switch {
	case c == "..", strings.HasPrefix(c, "../"):
		return nil // above the bucket root, where nothing is stored
	case c == ".":
		all = []string{"", "."}
	default:
		all = []string{c, "./" + c, c + "/."} // c is manifest.CleanedPrefix
		segs := strings.Split(c, "/")
		for i := 1; i < len(segs); i++ {
			head, tail := strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")
			all = append(all, head+"//"+tail, head+"/./"+tail)
		}
	}
	var out []string
	for _, sp := range all {
		if sp != p {
			out = append(out, sp)
		}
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
// own manifest doesn't name. A listing S3 denies is said, and doesn't stop
// the resume: a policy that scopes s3:ListBucket to the prefix refuses it.
// Those are said in one line, with the first denial. #2381 review: any other
// failure, a throttle or a 5xx, says nothing of the
// upload, so it refuses the resume. A ghostship cycle's prefix is its signed
// config's, never retyped, so it isn't checked.
func refuseOtherSpelling(ctx context.Context, config *PipelineConfig) error {
	client, ok := config.S3Client.(s3.ListObjectsV2APIClient)
	if !ok || client == nil || config.SyncCycle == resume.CycleGhostship {
		return nil
	}
	id, b, typed := config.ResumeUploadID, config.S3Bucket, manifest.NormalizePrefix(config.S3Prefix)
	// #2381 review round 3: the spellings S3 denied are said in one line, as
	// a policy that scopes s3:ListBucket to the prefix denies them all, and
	// a line each said it two to six times on every resume.
	var denied []string
	var deniedErr error
	defer func() {
		if len(denied) == 0 {
			return
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not check whether upload %s is stored under %s, %s of this prefix (%v). If "+
			"it is, resuming it here can store this run's files over its files\n", id, strings.Join(denied, " or "),
			plural(len(denied), "another spelling", "other spellings"), deniedErr)
	}()
	for _, sp := range otherSpellings(config.S3Prefix) {
		key, final, err := manifestUnder(ctx, client, b, sp, id)
		switch {
		case err != nil && manifest.IsAccessDenied(err):
			denied = append(denied, "s3://"+b+"/"+manifest.UploadsPrefix(sp))
			if deniedErr == nil {
				deniedErr = err
			}
			continue
		case err != nil:
			return fmt.Errorf("refusing to resume upload %s under s3://%s/%s: couldn't check whether it is stored under "+
				"s3://%s/%s, another spelling of this prefix that path.Join cleans to the same path (%w). If it is, a run "+
				"under its ID here stores its files where that upload's are, and then removes those its own manifest "+
				"doesn't name. Nothing was stored; retry", id, b, typed, b, manifest.UploadsPrefix(sp), err)
		case key == "":
			continue
		case final:
			return fmt.Errorf("refusing to resume upload %s under s3://%s/%s: it is complete under s3://%s/%s, "+
				"another spelling of this prefix that path.Join cleans to the same path (its manifest is s3://%s/%s). "+
				"A run under its ID here stores its files where that upload's are, and then removes those its own "+
				"manifest doesn't name. Nothing was stored; %s", id, b, typed, b, sp, b, key, namedRemedy(config))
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
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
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

// namesOnce is names, read at most once, its answer, or its error, given to
// each call (#2359 review round 5): the sweep asks it of what it would delete
// and of the copies keptLegacy says, and a read that failed isn't made
// again there. nil for a nil names.
func namesOnce(names otherNames) otherNames {
	if names == nil {
		return nil
	}
	var once sync.Once
	var named map[string][]string
	var err error
	return func(ctx context.Context) (map[string][]string, error) {
		once.Do(func() { named, err = names(ctx) })
		return named, err
	}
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
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) a stopped %s may have left under s3://%s/%s: the manifests of the "+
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
			keys = append(keys, shownKey("s3://"+b+"/"+o.key))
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
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) under s3://%s/%s that this upload's manifest doesn't name: %s %s %s %s, "+
		"so %s %s %s data, not what a stopped %s left (#2381). An upload whose manifest `cargoship dataset prune` "+
		"removed keeps the objects a later version reads, and a resume under its ID finds them in its root. Leave %s: "+
		"%s\n", len(kept), plural(len(kept), "object", "objects"), sweptBytes(bytes), b, roots[0],
		plural(len(by), "upload", "uploads"), strings.Join(by, ", "), plural(len(by), "names", "name"), them, they, are,
		whose, who, them, strings.Join(keys, ", "))
	return free
}

// keptReplaced returns those of keys, the objects deleteReplaced would
// delete, that no other upload's manifest names (p.names), as the sweep's
// keptNamed does (#2381 review round 2). One that another names is that
// upload's, as a version `cargoship dataset prune` compacted names the
// objects of the versions it removed: it is kept and said, and not counted.
// When the manifests couldn't all be read, every one is kept, said, and
// counted in Result.Undeleted in the class S3 holds it in (classes), as an
// object the resume couldn't delete is. A resume that couldn't read them as
// it started is only warned (refuseNamedResume), and deleted them all. One
// S3 doesn't hold (gone) is returned, as deleteReplaced books it as neither.
// A read again, made only when that one failed (datasetNames), is on ctx,
// which a signal ends, bounded by sweepTimeout.
func (p *Pipeline) keptReplaced(ctx context.Context, keys []string, left map[string]replacedObject,
	classes map[string]types.StorageClass, gone map[string]bool) []string {
	if len(keys) == 0 || p.names == nil {
		return keys
	}
	// #2381 review round 3: on a bound of its own, the sweep's
	// (sweepTimeout), not the save's that deleteReplaced's lookups run on: a
	// read again is a LIST and a GET of each manifest. #2417 review: on ctx,
	// which a signal ends, as a read cut short keeps and counts every one.
	rctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	named, err := p.names(rctx)
	cancel()
	var free, kept, by []string
	for _, k := range keys {
		switch {
		case gone[k]:
			free = append(free, k)
		case err != nil:
			kept = append(kept, k)
		case len(named[k]) > 0:
			kept = append(kept, k)
			for _, id := range named[k] {
				if !slices.Contains(by, id) {
					by = append(by, id)
				}
			}
		default:
			free = append(free, k)
		}
	}
	if len(kept) == 0 {
		return free
	}
	b := p.config.S3Bucket
	var bytes int64
	var shown []string
	for i, k := range kept {
		t := left[k].total()
		bytes += t.Stored
		if err != nil {
			p.noteUndeletedIn(classes[k], t)
		}
		if i < unnamedShown {
			shown = append(shown, "s3://"+b+"/"+k)
		}
	}
	if n := len(kept) - unnamedShown; n > 0 {
		shown = append(shown, fmt.Sprintf("and %d more", n))
	}
	stays, them, they, are := "They stay", "them", "they", "are"
	if len(kept) == 1 {
		stays, them, they, are = "It stays", "it", "it", "is"
	}
	if err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d stored %s (%s) this resume left out of the manifest: the manifests of the "+
			"uploads under s3://%s/%s couldn't all be read to check that none names %s (%v), and a version `cargoship "+
			"dataset prune` compacted names the objects of the versions it removed. %s billed; the budget counts %s, "+
			"as it counts an object the resume couldn't delete: %s\n", len(kept), plural(len(kept), "object", "objects"),
			sweptBytes(bytes), b, manifest.UploadsPrefix(p.config.S3Prefix), them, err, stays, them,
			strings.Join(shown, ", "))
		return free
	}
	sort.Strings(by)
	whose := "its"
	if len(by) > 1 {
		whose = "their"
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d stored %s (%s) this resume left out of the manifest: %s %s %s %s, so %s %s %s "+
		"data (#2381). An upload whose manifest `cargoship dataset prune` removed keeps the objects a later version "+
		"reads, and a resume under its ID finds them in its root. Leave %s: %s\n", len(kept),
		plural(len(kept), "object", "objects"), sweptBytes(bytes), plural(len(by), "upload", "uploads"),
		strings.Join(by, ", "), plural(len(by), "names", "name"), them, they, are, whose, them, strings.Join(shown, ", "))
	return free
}
