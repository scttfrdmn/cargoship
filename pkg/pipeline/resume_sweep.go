package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// sweepQuietPeriod is how long a multipart upload under a resumed upload must
// have received no part before the resume's sweep aborts it (#2004), as
// `cargoship delete` waits (#1616): one still receiving parts is a run storing
// a chunk there.
const sweepQuietPeriod = 15 * time.Minute

// sweepTimeout bounds a resume's sweep (#2004). What it hasn't reached by then
// stays, and is said.
const sweepTimeout = 2 * time.Minute

// SweepTotal is what a resume's sweep removed from under its upload (#2004):
// the data objects a stopped run stored that no manifest names, and the
// multipart uploads it left open.
type SweepTotal struct {
	Objects int64 // data objects deleted
	Bytes   int64 // their bytes
	Uploads int64 // multipart uploads aborted
	// UploadBytes is the bytes of the parts the aborted multipart uploads
	// held, which S3 billed until they were aborted.
	UploadBytes int64
	// ByClass is the data objects deleted, by the class S3 listed each in
	// (STANDARD for none). S3 bills one deleted from a class with a minimum
	// storage duration for the rest of it, so the budget books that early
	// deletion, as `cargoship delete` does (#2043 review M1).
	ByClass map[types.StorageClass]ClassTotal
}

// noteDeleted adds a data object of bytes in class, which the sweep deleted,
// to ByClass. bytes is the size S3 listed it at, which is what S3 stores of
// it (ClassTotal.Stored, #2110 item 3).
func (s *SweepTotal) noteDeleted(class types.StorageClass, bytes int64) {
	if class == "" {
		class = types.StorageClassStandard
	}
	if s.ByClass == nil {
		s.ByClass = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := s.ByClass[class]
	t.Bytes += bytes
	t.Stored += bytes
	t.Objects++
	s.ByClass[class] = t
}

// sweepAPI is the S3 calls the sweep makes; *s3.Client satisfies it. The
// HEAD is DeleteConfirmed's, of a key its delete's answer doesn't confirm
// (#2061).
type sweepAPI interface {
	s3.ListObjectsV2APIClient
	s3.ListMultipartUploadsAPIClient
	s3.ListPartsAPIClient
	manifest.DeleteAPI
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// sweepResumed sweeps the upload a resume just completed, whose final
// manifest m is stored (#2004). A run that was killed (SIGKILL, a crash, a
// power loss) can leave objects under uploads/<id>/ that no manifest names: a
// chunk or direct file it stored after its last partial-manifest save, and
// the multipart uploads it had open. The resume skipped what the partial
// manifest recorded and deleted what it left out of its manifest
// (deleteReplaced), but never looked for the rest. Those stayed, billed and
// reported nowhere, though a resume that succeeds stores what an
// uninterrupted run would (#1959). The sweep follows `cargoship delete`'s
// rules:
//
//   - A data object (under shard-<n>/ or files/) is deleted when m doesn't
//     name it, this run didn't send it, deleteReplaced didn't handle it, and
//     S3 dates it before this run started.
//   - A multipart upload initiated before this run started is aborted once it
//     has received no part for sweepQuietPeriod. One that received a part
//     since is left and named: a run may still be storing it.
//   - A listing, delete or abort that fails doesn't fail the resume. It is
//     said on stderr, naming what was left, and what is left is counted in
//     Result.Undeleted, so the budget ledger errs high, as #1959's does.
//
// What it removed is said, by count and bytes, and is Result.Swept. Anything
// S3 dates from the second this run started on is left, so another run of the
// same upload that starts meanwhile keeps what it writes. Nothing else guards
// two runs resuming one upload at once.
//
// A ghostship cycle's resume deletes and aborts nothing; it says what it
// found instead (reportUnnamed).
//
// Only a run whose manifest names what it stored sweeps: one with the
// multi-prefix or the direct uploader. The single-prefix uploader's chunks
// are never recorded by the manifest builder (noteStored), so the sweep would
// take each one for a stopped run's.
//
// #2043 review N1: a run interrupted once its manifest is stored, as a Ctrl-C
// after the response to its write was lost, doesn't sweep. Every request would
// fail at once, and its warnings say that what a stopped run left couldn't be
// listed, which is alarming after a resume that stored its manifest. It says
// once what it didn't look for instead.
func (p *Pipeline) sweepResumed(ctx context.Context, m *manifest.Manifest) {
	client, ok := p.sweepClient(m)
	switch {
	case !ok:
	case ctx.Err() != nil:
		fmt.Fprintf(os.Stderr, "⚠️  Interrupted before it looked under upload %s for objects a stopped run left there that "+
			"no manifest names. The upload is complete; any such object stays billed until `cargoship delete` removes "+
			"the upload\n", p.config.UploadID)
	default:
		p.sweepWith(ctx, client, m)
	}
}

// sweepClient returns the client sweepResumed sweeps the upload with, its
// final manifest m stored, and whether it sweeps it at all.
func (p *Pipeline) sweepClient(m *manifest.Manifest) (*s3.Client, bool) {
	if p.config.ResumeUploadID == "" || !p.config.UseRealS3 || m == nil || p.runStarted.IsZero() {
		return nil, false
	}
	if p.s3Uploader != nil || (p.multiPrefixUploader == nil && p.directUploader == nil) {
		return nil, false
	}
	client, ok := p.config.S3Client.(*s3.Client)
	return client, ok && client != nil
}

// sweepWith is sweepResumed's sweep, made with client.
func (p *Pipeline) sweepWith(ctx context.Context, client sweepAPI, m *manifest.Manifest) {
	roots := p.sweepRoots()
	// A listing dates an object to the second, so one this run stored in the
	// second it started lists as from the second before.
	cutoff := p.runStarted.Truncate(time.Second)
	keep := p.sweepKeeps(m, roots[0])
	if p.config.SyncCycle == resume.CycleGhostship {
		p.reportUnnamed(ctx, client, roots, cutoff, keep)
		return
	}
	p.sweepObjects(ctx, client, roots, cutoff, keep)
	p.sweepUploads(ctx, client, roots, cutoff)
	s := p.swept
	var what []string
	if s.Objects > 0 {
		what = append(what, fmt.Sprintf("%d %s (%s)", s.Objects, plural(int(s.Objects), "object", "objects"),
			sweptBytes(s.Bytes)))
	}
	if s.Uploads > 0 {
		what = append(what, fmt.Sprintf("%d open multipart %s (%s of parts)", s.Uploads,
			plural(int(s.Uploads), "upload", "uploads"), sweptBytes(s.UploadBytes)))
	}
	if len(what) > 0 {
		p.infof("🧹 Removed %s that a stopped run left under upload %s, which no manifest names\n",
			strings.Join(what, " and "), p.config.UploadID)
	}
}

// sweepRoots returns the roots the sweep lists. The first is the upload's own
// uploads/<id>/ under the prefix normalized, where its manifests are. #2049:
// the second, when it differs, is the root the uploaders store its objects
// under, the prefix as the state carries it (objectKeyFor). A resume state
// saved before #1012 can carry a prefix such as "p/", so its chunks are stored
// at p//uploads/<id>/…, the legacy root manifest.UploadsPrefixes names. S3
// keeps that apart from p/uploads/<id>/, so what a stopped run left there was
// never swept. A state with a normalized prefix stores nothing outside the
// first, and the sweep lists nothing more.
func (p *Pipeline) sweepRoots() []string {
	base := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, "")
	stored := objectKeyFor(p.config.S3Prefix, "uploads/"+p.config.UploadID+"/")
	if stored == base {
		return []string{base}
	}
	return []string{base, stored}
}

// sweepKeeps returns the full keys of the data objects under base, the
// upload's own uploads/<id>/, that the sweep keeps: those m names (chunks,
// and direct files with the objects their duplicates share), those this run
// sent, and those deleteReplaced deleted or counted, which a cycle's
// reportUnnamed names instead. A chunk's key is relative
// to the prefix, as the uploaders take it (objectKeyFor); a direct file's is
// full.
//
// #2043 review L2: each key is kept in two forms: as stored, and as a store
// that maps keys onto a filesystem, MinIO in FS mode for one, lists it
// (listedKey). A resume state saved before #1012 can carry a prefix such as
// "p/", so its chunks are stored at p//uploads/<id>/…. S3 lists those under
// another root than base, but such a store lists them under base, as
// p/uploads/<id>/…, and the sweep took them for a stopped run's.
//
// Round 1 delta (issuecomment-7515563377): it kept the second form only. A
// prefix can hold an interior "//", s3://b/x//y giving x//y, which
// NormalizePrefix keeps, so S3 lists x//y/uploads/<id>/… as stored, which
// matched nothing kept, and the sweep deleted every object the manifest
// names. Whether a key is full or relative to the prefix is now decided on
// the key as stored. The sweep takes an object for a stopped run's only when
// neither form of its key is kept (unnamedObjects), so one that only
// collapses onto a kept key is kept too, which errs on the side of keeping.
// #2049: base is the first of sweepRoots; a key listed under either root is
// looked up in both forms, so p//uploads/<id>/… matches as stored.
func (p *Pipeline) sweepKeeps(m *manifest.Manifest, base string) map[string]bool {
	keep := make(map[string]bool, 2*(len(m.Chunks)+len(m.Files)))
	add := func(key string) {
		switch {
		case key == "":
			return
		case !strings.HasPrefix(key, base) && !strings.HasPrefix(listedKey(key), base):
			key = objectKeyFor(p.config.S3Prefix, key)
		}
		keep[key] = true
		keep[listedKey(key)] = true
	}
	for _, c := range m.Chunks {
		add(c.S3Key)
	}
	for _, f := range m.Files {
		add(f.S3Key)
		add(f.OriginalS3Key)
	}
	if p.multiPrefixUploader != nil {
		for _, k := range p.multiPrefixUploader.SentKeys() {
			add(k)
		}
	}
	if p.directUploader != nil {
		for _, k := range p.directUploader.SentKeys() {
			add(k)
		}
	}
	for k := range p.replacedObjects() {
		add(k)
	}
	return keep
}

// listedKey is key as a store that maps keys onto a filesystem lists it: with
// no leading slash and no empty segment (#2043 review L2).
func listedKey(key string) string {
	key = strings.TrimLeft(key, "/")
	for strings.Contains(key, "//") {
		key = strings.ReplaceAll(key, "//", "/")
	}
	return key
}

// sweptObject is a data object the sweep deletes: its key, bytes and class.
type sweptObject struct {
	key   string
	bytes int64
	class types.StorageClass
}

// unnamedObjects lists the data objects under each of roots (sweepRoots)
// that keep (sweepKeeps) holds in neither form, as listed nor collapsed
// (listedKey), and that S3 dates before cutoff, and the keys of the partial
// manifests there. A key listed under both roots, as by a store that ignores
// a listing's Prefix, is taken once. #2049 review L2: it was taken once by
// its listedKey, but on S3 p/uploads/<id>/x and p//uploads/<id>/x are two
// objects, so a stopped run's leftover under the second root stayed, billed
// and named nowhere. A store that maps keys onto a filesystem lists the
// collapsed key, which only the first root holds. A listing that fails
// doesn't stop the next root's; the first that failed is returned, its root
// with its error, with what the others listed.
func (p *Pipeline) unnamedObjects(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, cutoff time.Time,
	keep map[string]bool) (left []sweptObject, partials []string, failed string, err error) {
	seen := map[string]bool{}
	for _, base := range roots {
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(p.config.S3Bucket),
			Prefix: aws.String(base)})
		for pages.HasMorePages() {
			page, perr := pages.NextPage(ctx)
			if perr != nil {
				if err == nil {
					failed, err = base, perr
				}
				break
			}
			for _, o := range page.Contents {
				key := aws.ToString(o.Key)
				rel, under := strings.CutPrefix(key, base)
				if !under || seen[key] {
					continue
				}
				seen[key] = true
				if rel == manifest.PartialManifestFileNameGZ || rel == manifest.PartialEncryptedManifestFileNameGZ {
					partials = append(partials, key)
					continue
				}
				data := strings.HasPrefix(rel, "shard-") || strings.HasPrefix(rel, DirectFilesSegment+"/")
				named := keep[key] || keep[listedKey(key)]
				if !data || named || o.LastModified == nil || !o.LastModified.Before(cutoff) {
					continue
				}
				left = append(left, sweptObject{key: key, bytes: aws.ToInt64(o.Size), class: types.StorageClass(o.StorageClass)})
			}
		}
	}
	return left, partials, failed, err
}

// sweepObjects deletes the data objects under roots that keep doesn't hold
// and S3 dates before cutoff.
func (p *Pipeline) sweepObjects(ctx context.Context, client sweepAPI, roots []string, cutoff time.Time, keep map[string]bool) {
	left, _, failed, err := p.unnamedObjects(ctx, client, roots, cutoff, keep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Could not list s3://%s/%s to remove what a stopped run left there: %v. Any "+
			"object such a run stored there that no manifest names stays billed, and the budget doesn't count it\n",
			p.config.S3Bucket, failed, err)
	}
	// #2061: an object is booked deleted only when the answer lists it so, or
	// a HEAD finds it gone (manifest.DeleteConfirmed, #2035). A Quiet delete's
	// answer lists only the keys S3 couldn't delete, so an empty 200 from a
	// store that deleted nothing booked the early deletion of each object it
	// still held. A batch whose request fails doesn't stop the others.
	for i := 0; i < len(left); i += manifest.DeleteBatch {
		batch := left[i:min(i+manifest.DeleteBatch, len(left))]
		keys := make([]string, len(batch))
		for j, o := range batch {
			keys[j] = o.key
		}
		done, failed, err := manifest.DeleteConfirmed(ctx, client, p.config.S3Bucket, keys, nil)
		confirmed := make(map[string]bool, len(done))
		for _, k := range done {
			confirmed[k] = true
		}
		why := manifest.FailedOf(failed)
		for _, o := range batch {
			if confirmed[o.key] {
				p.swept.Objects++
				p.swept.Bytes += o.bytes
				p.swept.noteDeleted(o.class, o.bytes)
				continue
			}
			reason := why[o.key]
			if err != nil {
				reason = manifest.DeleteCause(err).Error()
			}
			fmt.Fprintf(os.Stderr, "⚠️  Could not delete s3://%s/%s, which a stopped run stored and no manifest names: "+
				"%s. It may still be stored and billed until you delete it; the budget counts it\n",
				p.config.S3Bucket, o.key, reason)
			p.noteUndeletedIn(o.class, ClassTotal{Bytes: o.bytes, Stored: o.bytes, Objects: 1})
		}
	}
}

// unnamedShown is how many of a stopped cycle's objects reportUnnamed names.
const unnamedShown = 20

// reportUnnamed is the sweep of a resumed ghostship cycle (#2004 design call,
// issuecomment-7510809024). A fleet writer's role is delete-free by design
// (fleet.WriterIAMPolicy): it may not delete an object, nor list or abort a
// multipart upload, which the bucket's AbortIncompleteMultipartUpload rule
// that `ghostship init` writes removes. So it sends none of those calls,
// which would warn on every resume of a cycle of what the writer can never
// do; nor do deletePartialManifest and deleteReplaced. It lists the upload,
// which the role may, and says in one line on stderr what is left there that
// this role can't delete: the upload's partial manifest, which its final
// manifest supersedes; the stored objects this resume left out of its
// manifest, which deleteReplaced deletes for any other run; and what a
// stopped cycle stored that no manifest names, each by count and bytes. It
// names the partial and the first unnamedShown of the others, and says a
// role with s3:DeleteObject can delete them. Those others are counted in
// Result.Undeleted, so the budget ledger errs high. A listing that fails is
// one warning.
func (p *Pipeline) reportUnnamed(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, cutoff time.Time,
	keep map[string]bool) {
	base := roots[0]
	left, partials, failed, err := p.unnamedObjects(ctx, client, roots, cutoff, keep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Could not list s3://%s/%s to find what a stopped cycle left there: %v. Any "+
			"object such a cycle stored there that no manifest names stays billed, and the budget doesn't count it; "+
			"so does the upload's partial manifest, which this writer's role can't delete\n", p.config.S3Bucket, failed, err)
	}
	// What this resume left out of its manifest, which keep holds, so left
	// doesn't. #2113: only the upload's own objects are named and counted;
	// ownReplaced says each other one is kept, as it may be another upload's,
	// which the line would have an operator delete.
	all := p.replacedObjects()
	replaced, unchecked := p.ownReplaced(ctx, client, all)
	p.noteUnchecked(all, unchecked, nil, func(_ string, o replacedObject) { p.noteUndeleted(ctx, o) })
	if len(left) == 0 && len(partials) == 0 && len(replaced) == 0 {
		return
	}
	var what, keys []string
	for _, k := range partials {
		keys = append(keys, "s3://"+p.config.S3Bucket+"/"+k)
	}
	if len(partials) > 0 {
		what = append(what, fmt.Sprintf("its %s, which its final manifest supersedes",
			plural(len(partials), "partial manifest", "partial manifests")))
	}
	shown := 0
	name := func(key string) {
		if shown < unnamedShown {
			keys = append(keys, "s3://"+p.config.S3Bucket+"/"+key)
		}
		shown++
	}
	var replacedBytes int64
	for _, k := range slices.Sorted(maps.Keys(replaced)) {
		o := replaced[k]
		replacedBytes += o.bytes
		p.noteUndeleted(ctx, o)
		name(o.key)
	}
	if len(replaced) > 0 {
		what = append(what, fmt.Sprintf("%d stored %s (%s) this resume left out of its manifest, which the budget "+
			"counts", len(replaced), plural(len(replaced), "object", "objects"), sweptBytes(replacedBytes)))
	}
	var bytes int64
	for _, o := range left {
		bytes += o.bytes
		p.noteUndeletedIn(o.class, ClassTotal{Bytes: o.bytes, Stored: o.bytes, Objects: 1})
		name(o.key)
	}
	if len(left) > 0 {
		what = append(what, fmt.Sprintf("%d %s (%s) a stopped cycle stored that no manifest names, which the budget "+
			"counts", len(left), plural(len(left), "object", "objects"), sweptBytes(bytes)))
	}
	more := ""
	if n := shown - unnamedShown; n > 0 {
		more = fmt.Sprintf(", and %d more", n)
	}
	stays, them := "They stay", "them"
	if len(partials)+shown == 1 {
		stays, them = "It stays", "it"
	}
	fmt.Fprintf(os.Stderr, "⚠️  This writer's role can't delete, by design, what upload %s leaves under s3://%s/%s: %s. "+
		"%s billed; a role with s3:DeleteObject can delete %s: %s%s\n", p.config.UploadID, p.config.S3Bucket, base,
		strings.Join(what, ", and "), stays, them, strings.Join(keys, ", "), more)
}

// sweepUploads aborts the multipart uploads under roots (sweepRoots)
// initiated before cutoff that have received no part for the quiet period.
// A listing that fails is said once, for the first root it failed under.
func (p *Pipeline) sweepUploads(ctx context.Context, client sweepAPI, roots []string, cutoff time.Time) {
	var now time.Time
	var open []types.MultipartUpload
	seen := map[string]bool{} // by upload ID
	warned := false
	for _, base := range roots {
		pages := s3.NewListMultipartUploadsPaginator(client, &s3.ListMultipartUploadsInput{
			Bucket: aws.String(p.config.S3Bucket), Prefix: aws.String(base)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				if !warned {
					fmt.Fprintf(os.Stderr, "⚠️  Could not list the multipart uploads under s3://%s/%s to abort those a "+
						"stopped run left open: %v. S3 bills the parts of any such upload until it is aborted, and the "+
						"budget doesn't count them\n", p.config.S3Bucket, base, err)
					warned = true
				}
				break
			}
			if t, ok := awsmiddleware.GetServerTime(page.ResultMetadata); ok && now.IsZero() {
				now = t
			}
			for _, u := range page.Uploads {
				// A server can ignore the listing's Prefix, as the emulator does
				// (#1715), so only one under base is taken.
				id := aws.ToString(u.UploadId)
				if strings.HasPrefix(aws.ToString(u.Key), base) && u.Initiated != nil && u.Initiated.Before(cutoff) &&
					!seen[id] {
					seen[id] = true
					open = append(open, u)
				}
			}
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	for _, u := range open {
		key := aws.ToString(u.Key)
		last, bytes, gone, err := uploadParts(ctx, client, p.config.S3Bucket, u)
		switch {
		case gone:
			continue // completed or aborted since it was listed
		case err != nil:
			fmt.Fprintf(os.Stderr, "⚠️  Left the multipart upload of s3://%s/%s, which a stopped run may have left "+
				"open: its parts can't be listed (%v). S3 bills them until it is aborted, and the budget doesn't count "+
				"them\n", p.config.S3Bucket, key, err)
			continue
		case now.Sub(last) < sweepQuietPeriod:
			ago := now.Sub(last)
			if ago < 0 {
				ago = 0
			}
			fmt.Fprintf(os.Stderr, "⚠️  Left the multipart upload of s3://%s/%s: it received a part %s ago, so a run "+
				"may still be storing it. If none is, S3 bills its parts until it is aborted (`cargoship delete` "+
				"aborts one quiet for %s); the budget counts them\n", p.config.S3Bucket, key,
				ago.Round(time.Second), sweepQuietPeriod)
			p.noteUndeletedIn(types.StorageClass(u.StorageClass), openParts(bytes))
			continue
		}
		_, err = client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(p.config.S3Bucket),
			Key: u.Key, UploadId: u.UploadId})
		var noUpload *types.NoSuchUpload
		switch {
		case err == nil:
			p.swept.Uploads++
			p.swept.UploadBytes += bytes
		case errors.As(err, &noUpload):
		default:
			fmt.Fprintf(os.Stderr, "⚠️  Could not abort the multipart upload of s3://%s/%s, which a stopped run left "+
				"open: %v. S3 bills its parts until it is aborted; the budget counts them\n", p.config.S3Bucket, key, err)
			p.noteUndeletedIn(types.StorageClass(u.StorageClass), openParts(bytes))
		}
	}
}

// openParts is the parts of an open multipart upload, of bytes, as
// Result.Undeleted counts them: their bytes, and no object. S3 bills them,
// and no listing of objects shows them, so reconcile can't measure them, and
// they are an estimate to the budget (ClassTotal.Estimated, #2094 review).
func openParts(bytes int64) ClassTotal {
	return ClassTotal{Bytes: bytes, Stored: bytes, Estimated: true}
}

// uploadParts returns when multipart upload u last received a part (when it
// started, with none), the bytes of its parts, and whether it is gone.
func uploadParts(ctx context.Context, client s3.ListPartsAPIClient, bucket string, u types.MultipartUpload) (
	last time.Time, bytes int64, gone bool, err error) {
	last = aws.ToTime(u.Initiated)
	pages := s3.NewListPartsPaginator(client, &s3.ListPartsInput{Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		var noUpload *types.NoSuchUpload
		if errors.As(err, &noUpload) {
			return last, bytes, true, nil
		}
		if err != nil {
			return last, bytes, false, err
		}
		for _, part := range page.Parts {
			bytes += aws.ToInt64(part.Size)
			if lm := aws.ToTime(part.LastModified); lm.After(last) {
				last = lm
			}
		}
	}
	return last, bytes, false, nil
}

// sweptBytes is n bytes in a short form.
func sweptBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
