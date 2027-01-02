package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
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
	// SmallByClass is, of each class's ByClass objects, those of them under
	// 128 KB, which S3 bills at the class's minimum, and that one deleted
	// early bills for the rest of its class's minimum duration at it
	// (#2275). The sweep knows each one's size, as S3 lists it, so Sized is
	// ByClass's Objects.
	SmallByClass map[types.StorageClass]SmallTotal
}

// noteDeleted adds a data object of bytes in class, which the sweep deleted,
// to ByClass, and to SmallByClass (#2275). bytes is the size S3 listed it
// at, which is what S3 stores of it (ClassTotal.Stored, #2110 item 3).
func (s *SweepTotal) noteDeleted(class types.StorageClass, bytes int64) {
	if class == "" {
		class = types.StorageClassStandard
	}
	if s.ByClass == nil {
		s.ByClass = make(map[types.StorageClass]ClassTotal, 1)
	}
	if s.SmallByClass == nil {
		s.SmallByClass = make(map[types.StorageClass]SmallTotal, 1)
	}
	o := ClassTotal{Bytes: bytes, Stored: bytes, Objects: 1}
	t := s.ByClass[class]
	t.add(o)
	s.ByClass[class] = t
	sized := s.SmallByClass[class]
	sized.add(o)
	s.SmallByClass[class] = sized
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
//     S3 dates it before this run started. #2312: an object at a key a
//     direct upload from v0.31.0 to v0.43.x stored a file at is never
//     deleted; keptLegacy says and counts those m doesn't name. One such an
//     upload stored under shard-<n>/ or files/, of a source file whose path
//     starts with one, is told from a stopped run's data object by a HEAD
//     (keepLegacyData, review round 4), and one whose HEAD fails is kept.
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
// two runs resuming one upload at once. #2203: that second is S3's
// (sweepCutoff), not this host's, and what is left for it is said and counted
// in Result.Undeleted (keptRecent), as the rest of the sweep errs high. A
// host clock behind S3's left a stopped run's last objects, dated after the
// host's cutoff, billed and counted nowhere; one ahead of it could date a
// concurrent run's objects before it.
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
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Interrupted before it looked under upload %s for objects a stopped run left there that "+
			"no manifest names. The upload is complete; any such object stays billed until `cargoship delete` removes "+
			"the upload\n", p.config.UploadID)
	default:
		// #2381: an object another upload's manifest names is that upload's,
		// as the resume read them before it stored anything (p.names), and
		// reads them again only if that failed (review round 2).
		names := p.names
		if names == nil {
			names = datasetNames(client, readKMS(p.config), p.config.S3Bucket, p.config.S3Prefix, p.config.UploadID)
		}
		p.sweepNamed(ctx, client, m, names)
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

// sweepWith is sweepResumed's sweep, made with client, of a dataset that
// holds no other upload's manifest.
func (p *Pipeline) sweepWith(ctx context.Context, client sweepAPI, m *manifest.Manifest) {
	p.sweepNamed(ctx, client, m, nil)
}

// sweepNamed is sweepResumed's sweep, made with client, which keeps what
// names says another upload's manifest names (keptNamed, #2381). #2359
// review round 5: of the copies a direct upload before v0.44.0 stored too,
// before keptLegacy says them as copies to remove by hand, as a version
// `cargoship dataset prune` compacted names an upload's objects at their
// keys. names is read once in the sweep (namesOnce).
func (p *Pipeline) sweepNamed(ctx context.Context, client sweepAPI, m *manifest.Manifest, names otherNames) {
	roots := p.sweepRoots()
	keep, stored := p.sweepKeeps(m, roots[0])
	listed := p.unnamedObjects(ctx, client, roots, keep)
	listed.names = namesOnce(names)
	cutoff := p.sweepCutoff(listed.clock)
	if p.config.SyncCycle == resume.CycleGhostship {
		p.keptLegacy(ctx, client, roots, p.keptNamed(ctx, listed.legacy, listed.names, roots, "cycle")) // #2312
		p.reportUnnamed(ctx, client, roots, cutoff, listed, keep, stored)
		return
	}
	data := p.sweepObjects(ctx, client, roots, cutoff, listed, keep, stored)
	p.keptLegacy(ctx, client, roots, p.keptNamed(ctx, append(listed.legacy, data...), listed.names, roots, "run")) // #2312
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
// saved before #1012 could carry a prefix such as "p/", so its chunks were
// stored at p//uploads/<id>/…. S3 keeps that apart from p/uploads/<id>/, so
// what a stopped run left there was never swept. A state with a normalized
// prefix stores nothing outside the first, and the sweep lists nothing more;
// since #3167 a resume of one with another prefix is refused first
// (RefuseNonCanonicalPrefix).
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
// sent but a left-out file's that no PUT stored (leftOutUnstored), and those
// deleteReplaced deleted or counted, which a cycle's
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
//
// #2111: a direct file's key in the files/ root under the prefix as
// path.Join cleaned it (manifest.CleanedFilesRoot), where a run before #2052
// stored the files, and its entry records them, is full too, as stored with
// its leading slashes dropped. It was taken for one relative to the prefix,
// which matched nothing, harmlessly while the sweep didn't list that root.
// stored holds each key in the first form alone (cleanedKeeps).
func (p *Pipeline) sweepKeeps(m *manifest.Manifest, base string) (keep, stored map[string]bool) {
	keep = make(map[string]bool, 2*(len(m.Chunks)+len(m.Files)))
	stored = make(map[string]bool, len(m.Chunks)+len(m.Files))
	cleaned := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID)
	add := func(key string) {
		switch {
		case key == "":
			return
		case cleaned != "" && strings.HasPrefix(strings.TrimLeft(key, "/"), cleaned):
			key = strings.TrimLeft(key, "/")
		case !strings.HasPrefix(key, base) && !strings.HasPrefix(listedKey(key), base):
			key = objectKeyFor(p.config.S3Prefix, key)
		}
		stored[key] = true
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
		unstored := p.leftOutUnstored()
		for _, k := range p.directUploader.SentKeys() {
			if !unstored[k] {
				add(k)
			}
		}
	}
	for k := range p.replacedObjects() {
		add(k)
	}
	return keep, stored
}

// leftOutUnstored returns the keys of the direct files the run left out
// (#1766) that no PUT of this run left an object at: S3 refused each
// (SkippedFile.object is nil). The sweep doesn't keep them as keys this run
// sent (sweepKeeps). #2311: what such a key holds is a stopped run's. A
// resume sends again a file the stopped run stored that changed since, and
// one it then leaves out loses its entry from the manifest, so the stopped
// run's object at its key was kept by that rule, named by no manifest, and
// neither deleted nor counted: deleteSkippedObjects deletes only what a PUT
// of this run left. A key a PUT of this run may have stored at is the left-out
// file's object, which deleteSkippedObjects deletes or counts, so the sweep
// keeps it, and counts it only once.
func (p *Pipeline) leftOutUnstored() map[string]bool {
	out := map[string]bool{}
	for _, f := range p.skipped {
		if f.object == nil {
			out[p.directUploader.buildS3Key(f.Path)] = true
		}
	}
	return out
}

// cleanedKeeps splits keep (sweepKeeps) for the files/ root under the prefix
// cleaned (cleanedLeftovers) (#2111). shared holds each key keep holds only
// as listedKey collapses another, one the listing of the upload's roots, seen
// (unnamedObjects), gave apart from it; kept holds the rest. Under x//y, a
// file the resume stored again at x//y/uploads/<id>/files/a.txt is kept as
// x/y/uploads/<id>/files/a.txt too, the key a stopped run before #2052 left
// its copy at. S3 holds two objects there, so that copy is a second one,
// billed. But a store can list the two keys apart and hold one body for
// both, at the path the key collapses to, as the Substrate emulator did
// before v0.136.0 (#2142), so deleting that copy would delete the resume's
// file. Nothing in a listing or a HEAD tells the two apart: on such a store
// each key keeps its own PUT's ETag, size and date, and a HEAD of the typed
// key after the delete would find the loss only once it was made. So a
// shared key is kept, said as a second copy S3 bills that can be deleted,
// and counted (cleanedLeft), which errs high (#2724). A store that maps keys
// onto a filesystem lists the second key alone, which is the resume's file,
// and kept.
func cleanedKeeps(keep, stored, seen map[string]bool) (kept, shared map[string]bool) {
	kept, shared = maps.Clone(keep), map[string]bool{}
	for k := range seen {
		if c := listedKey(k); c != k && kept[c] && !stored[c] {
			delete(kept, c)
			shared[c] = true
		}
	}
	return kept, shared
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

// sweptObject is a data object the sweep deletes: its key, bytes and class,
// and the time S3 dates it at (LastModified), zero for one it gives no date.
type sweptObject struct {
	key   string
	bytes int64
	class types.StorageClass
	at    time.Time
}

// sweptFrom is o, listed under the sweep, as a sweptObject.
func sweptFrom(o types.Object) sweptObject {
	return sweptObject{key: aws.ToString(o.Key), bytes: aws.ToInt64(o.Size), class: types.StorageClass(o.StorageClass),
		at: aws.ToTime(o.LastModified)}
}

// s3Clock is S3's clock as the sweep read it (#2203): the latest bound it
// found on the time S3's clock read when this run started, and whether it
// found one.
type s3Clock struct {
	started time.Time
	ok      bool
}

// read takes the bound a response gives, whose metadata md carries the Date
// S3 sent it with, which this host received at got: that Date, less the time
// this host took from the run's start to got. S3's Date header is to the
// second, and S3 wrote it before got, so the bound is never later than S3's
// clock at the run's start. got and started carry this host's monotonic
// clock, which a step of its wall clock doesn't move. The latest bound of
// several is the closest.
func (c *s3Clock) read(md middleware.Metadata, got, started time.Time) {
	date, ok := awsmiddleware.GetServerTime(md)
	if !ok || date.IsZero() || started.IsZero() {
		return
	}
	if b := date.Add(-got.Sub(started)); !c.ok || b.After(c.started) {
		c.started, c.ok = b, true
	}
}

// sweepCutoff is the time the sweep keeps what S3 dates at or after: the
// second S3's clock read when this run started (clock), truncated, since a
// listing dates an object to the second, so one this run stored in the
// second it started lists as from the second before (#2004). #2203: it was
// this host's clock at the run's start. One behind S3's left unnamed what a
// stopped run stored within the skew, said nowhere and uncounted; one ahead
// of it dated a concurrent run's objects before the cutoff. With no Date
// from S3, as from a store that sends none, it is this host's clock, as
// before.
func (p *Pipeline) sweepCutoff(clock s3Clock) time.Time {
	if clock.ok {
		return clock.started.Truncate(time.Second)
	}
	return p.runStarted.Truncate(time.Second)
}

// sweepListing is what unnamedObjects lists under the upload.
type sweepListing struct {
	left     []sweptObject   // the data objects no manifest names, of any date
	legacy   []sweptObject   // the objects at a direct upload's keys before #1020 no manifest names (#2312)
	partials []string        // the keys of the partial manifests
	seen     map[string]bool // each key listed under a root (cleanedKeeps)
	clock    s3Clock         // S3's clock, from the listing's responses
	failed   string          // the first root a listing of failed
	err      error           // and its error
	names    otherNames      // what other uploads' manifests name (#2381)
}

// unnamedObjects lists the data objects under each of roots (sweepRoots)
// that keep (sweepKeeps) holds in neither form, as listed nor collapsed
// (listedKey), of any date, and the keys of the partial manifests there.
// #2203: the caller splits the objects at the cutoff, which their listing
// gives (s3Clock), and says and counts those it keeps for their date
// (keptRecent). A key listed under both roots, as by a store that ignores
// a listing's Prefix, is taken once. #2049 review L2: it was taken once by
// its listedKey, but on S3 p/uploads/<id>/x and p//uploads/<id>/x are two
// objects, so a stopped run's leftover under the second root stayed, billed
// and named nowhere. A store that maps keys onto a filesystem lists the
// collapsed key, which only the first root holds. A listing that fails
// doesn't stop the next root's; the first that failed is returned, its root
// with its error, with what the others listed.
//
// A data object is one under shard-<n>/ or files/. #2312: in the root a
// direct upload from v0.31.0 to v0.43.x stored this upload's files in
// (preFilesRoot), an object at a key such an upload stored a file at
// (preFilesShaped) that keep holds in neither form is returned apart, as
// legacy, of any date, for keptLegacy to report: the sweep never deletes
// one. Such an upload saved no partial manifest, so its resume starts afresh
// and stores every file again; the stopped run's copies stayed, billed,
// named by no manifest, and said nowhere. A copy it stored under shard-<n>/
// or files/, of a source file whose path starts with one, is data here, as
// nothing in its key tells it from a stopped run's: sweepObjects HEADs it
// before it deletes it (keepLegacyData).
func (p *Pipeline) unnamedObjects(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string,
	keep map[string]bool) sweepListing {
	l := sweepListing{seen: map[string]bool{}}
	preFiles := p.preFilesRoot(roots[0])
	for _, base := range roots {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(p.config.S3Bucket),
			Prefix: aws.String(base)})
		for pages.HasMorePages() {
			page, perr := pages.NextPage(ctx)
			if perr != nil {
				if l.err == nil {
					l.failed, l.err = base, perr
				}
				break
			}
			l.clock.read(page.ResultMetadata, time.Now(), p.runStarted)
			for _, o := range page.Contents {
				key := aws.ToString(o.Key)
				rel, under := strings.CutPrefix(key, base)
				if !under || l.seen[key] {
					continue
				}
				l.seen[key] = true
				if rel == manifest.PartialManifestFileNameGZ || rel == manifest.PartialEncryptedManifestFileNameGZ {
					l.partials = append(l.partials, key)
					continue
				}
				data := strings.HasPrefix(rel, "shard-") || strings.HasPrefix(rel, DirectFilesSegment+"/")
				legacy := !data && preFiles && base == roots[0] && preFilesShaped(rel)
				if !data && !legacy || keep[key] || keep[listedKey(key)] {
					continue
				}
				if legacy {
					l.legacy = append(l.legacy, sweptFrom(o))
					continue
				}
				l.left = append(l.left, sweptFrom(o))
			}
		}
	}
	return l
}

// manifestObjectPrefix starts the name of every manifest object CargoShip
// stores at an upload's root, final, partial or encrypted, compressed or not,
// and a compaction's backup of one (manifest's manifestNamePrefix).
const manifestObjectPrefix = "manifest."

// preFilesRoot reports whether base, the upload's own root (sweepRoots), is
// where a direct upload from v0.31.0 to v0.43.x stored this upload's files
// (#2312). That uploader path.Join-ed the prefix, "uploads", the upload ID
// and each file's path, with no files/ segment (#1020), so the root is base
// only when path.Join keeps the prefix as manifest.UploadKey does. Under a
// prefix it changes, x//y or x/.. for one, the files were stored under the
// prefix cleaned, which the sweep doesn't list for them, and doesn't report.
func (p *Pipeline) preFilesRoot(base string) bool {
	id := p.config.UploadID
	return manifest.IsUploadIDSegment(id) && path.Join(p.config.S3Prefix, "uploads", id)+"/" == base
}

// preFilesShaped reports whether rel, a key below the upload's own root that
// is under neither shard-<n>/ nor files/, is one a direct upload from v0.31.0
// to v0.43.x stored a file at (#2312), and no CargoShip writes there now: a
// path with no ".", ".." or empty segment, as path.Join left it
// (plainSegments), that isn't a manifest's name at the root. Such a key names
// none of the objects CargoShip has stored there since #1020, so one no
// manifest names is most likely a stopped run's copy of a file, which the
// sweep keeps and reports (keptLegacy). A root file whose name starts with
// "manifest." is left out whatever it is, as one of the upload's manifests
// may be stored at its key.
func preFilesShaped(rel string) bool {
	if !strings.Contains(rel, "/") && strings.HasPrefix(rel, manifestObjectPrefix) {
		return false
	}
	return rel != "" && plainSegments(rel)
}

// beforeCutoff splits objs at cutoff (sweepCutoff): old, those S3 dates
// before it, which the sweep may take, and recent, those it dates at or after
// it, or not at all, which it keeps (keptRecent).
func beforeCutoff(objs []sweptObject, cutoff time.Time) (old, recent []sweptObject) {
	for _, o := range objs {
		if !o.at.IsZero() && o.at.Before(cutoff) {
			old = append(old, o)
			continue
		}
		recent = append(recent, o)
	}
	return old, recent
}

// keptRecent says on stderr that the sweep keeps recent, objects a stopped
// run may have left where, which S3 dates at or after cutoff, the second this
// run started by S3's clock, or not at all, and counts them (keptCounted), as
// it counts an object it couldn't delete (#2203). They were left with no word,
// and the budget didn't count them. Such an object may be a run's that
// started meanwhile, or a stopped run's stored in that second: S3 dates an
// object to the second, and a supervisor can start a resume within a second
// of the run it restarts.
func (p *Pipeline) keptRecent(recent []sweptObject, cutoff time.Time, where string) {
	if len(recent) == 0 {
		return
	}
	bytes, keys := p.keptCounted(recent)
	them, stays, they := "them", "They stay", "they"
	if len(recent) == 1 {
		them, stays, they = "it", "It stays", "it"
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) %s: S3 dates %s from %s on, the second this resume started by S3's "+
		"clock, or gives %s no date, so %s may be a run's that started meanwhile. %s billed until `cargoship delete` "+
		"removes the upload; the budget counts %s, as it counts an object the resume couldn't delete: %s\n",
		len(recent), plural(len(recent), "object", "objects"), sweptBytes(bytes), where, them,
		cutoff.UTC().Format(time.RFC3339), them, they, stays, them, keys)
}

// unheld splits objs, what the sweep would take for a stopped run's under
// own, the upload's own root, or roots, they were listed under (sweepRoots),
// key giving an object's key (#2125 review B1, #2088 review H1): free, those
// in no upload root below own, which the sweep may take; nested, those in a
// root below own that holds no upload's manifest; and unchecked, those whose
// roots it couldn't check, with the error. The rest, each in a root below own
// that holds one, are left out, as that upload's. A root below own is that of
// another upload stored at a prefix inside files/, …/files/sub/uploads/B/
// (manifest.InUploadRootBelow). own holds the upload's manifest, so only a
// key in a root below it asks (StoredUploads.Holding), and only such a root
// holds it: a key in none is free, and asks nothing. Holding was asked of
// none under the upload's own root, so the sweep deleted B's manifest and
// chunks. A check that fails returns every key one was asked of as
// unchecked, and no more are asked, so a root that can't be listed is
// listed once. Under the prefix cleaned, which holds no manifest of this
// upload's, each root of a key asks, by the rule `budget reconcile` counts
// what the sweep keeps by (cleanedUnheld, #2160).
//
// #2125 review B1′: a key in a root below own that holds no manifest isn't
// free. The upload stored there may have stored its manifest under another
// spelling of its prefix, which S3 keys apart and which no listing from the
// key can find: B under x//y/uploads/u/files/s inherits x//y, so a direct run
// of it before #2052 stored its file at x/y/uploads/u/files/s/uploads/B/
// files/f.txt, in u's files/ root under the prefix cleaned, and its manifest
// at x//y/uploads/u/files/s/uploads/B/. Many prefixes clean to one key, so no
// check of them all is complete. It is returned as nested, for the caller to
// keep, name and count.
func unheld[T any](ctx context.Context, stored *manifest.StoredUploads, objs []T, key func(T) string, own []string) (
	free, nested, unchecked []T, err error) {
	below := func(root string) bool {
		return slices.ContainsFunc(own, func(o string) bool { return len(root) > len(o) && strings.HasPrefix(root, o) })
	}
	inside := func(o T) bool {
		return slices.ContainsFunc(own, func(r string) bool { return manifest.InUploadRootBelow(r, key(o)) })
	}
	held := map[string]bool{}
	for _, o := range objs {
		if !inside(o) {
			continue
		}
		root, err := stored.Holding(ctx, key(o))
		if err != nil {
			return slices.DeleteFunc(slices.Clone(objs), inside), nil, slices.DeleteFunc(slices.Clone(objs),
				func(o T) bool { return !inside(o) }), err
		}
		held[key(o)] = root != "" && below(root)
	}
	for _, o := range objs {
		switch {
		case held[key(o)]:
		case inside(o):
			nested = append(nested, o)
		default:
			free = append(free, o)
		}
	}
	return free, nested, nil, nil
}

// cleanedUnheld is unheld for objs in root, the files/ root under the prefix
// cleaned (manifest.CleanedFilesRoot), which holds no manifest of this
// upload's: each is sorted by manifest.CleanedLeftoverOf, which asks of every
// root of its key, the rule `budget reconcile` judges what the sweep keeps by
// (#2160). free is those the sweep may take, and nested those in an upload
// root below the upload's own there that holds no manifest, which it keeps,
// names and counts (keptNested). held is those in a root that holds an
// object named like a manifest, which it keeps too, as before, and names and
// counts (keptHeld, #2821): that name may be another upload's manifest, or a
// planted one, or a stopped run's copy of a source file so named, and no name
// tells whether what is there is this upload's. Left out, unbooked, as that
// upload's, a planted one had the run's own copies there billed and never
// booked, which errs low. A check that fails returns every one of objs as
// unchecked, with its error, and no more are asked.
func cleanedUnheld[T any](ctx context.Context, stored *manifest.StoredUploads, root string, objs []T, key func(T) string) (
	free, nested, held, unchecked []T, err error) {
	for _, o := range objs {
		fate, err := manifest.CleanedLeftoverOf(ctx, stored, root, key(o))
		switch fate {
		case manifest.LeftoverUnchecked:
			return nil, nil, nil, slices.Clone(objs), err
		case manifest.LeftoverNested:
			nested = append(nested, o)
		case manifest.LeftoverHeld:
			held = append(held, o)
		case manifest.LeftoverFree:
			free = append(free, o)
		}
	}
	return free, nested, held, nil, nil
}

// sweptKey is a sweptObject's key, for unheld and cleanedUnheld.
func sweptKey(o sweptObject) string { return o.key }

// cleanedLeftovers lists root, the files/ root a direct upload before #2052
// stored this upload's files in, under the prefix as path.Join cleaned it
// (manifest.CleanedFilesRoot: x/y/uploads/<id>/files/ under x//y), for the
// files a stopped run left there: those kept (cleanedKeeps) doesn't hold, of
// any date (#2111; #2203: cleanedLeft splits them at the cutoff, as the
// sweep's own root's are split). Such a run stored every file there, some
// before its first partial-manifest save, or after its last, so never
// recorded, and sweepRoots doesn't hold the root: they stayed, named by no
// manifest, and billed. Those shared holds are returned apart, as
// sharedLeft, for cleanedLeft to keep. The root is in the uploads/ tree of
// the dataset stored at the cleaned prefix, so a file there is taken for the
// upload's only under #2088 review H1's binding, as `cargoship delete` and
// deleteReplaced (replacedCleaned) take one: a key with no ".", ".." or
// empty segment below the root (manifest.IsCleanedLeftover), in no upload
// root that holds an upload's manifest, each key's roots asked about
// (cleanedUnheld). A file in a root that holds an object named like a
// manifest is returned as held, whether shared holds it or not, for
// cleanedLeft to keep and book (#2821), and heldRoot is the first such root.
// One in a root below the root's upload root that holds none is returned as
// nested, of those shared doesn't hold, for cleanedLeft to keep (#2125
// review B1′). A check that fails returns them all as unchecked, with its
// error; a listing that fails returns its error alone. `budget reconcile`
// judges what this keeps by the same rule, manifest.CleanedLeftoverOf
// (#2160), and holds the upload, as booked, where such a root holds an
// object named like a manifest (#2806). A prefix that cleans to the bucket
// root has no such root: the copies there are left, as #2095 documents
// (cleanedFilesRoot).
func (p *Pipeline) cleanedLeftovers(ctx context.Context, client s3.ListObjectsV2APIClient, root string,
	kept, shared map[string]bool) (left, sharedLeft, nested, held, unchecked []sweptObject, heldRoot string, err error) {
	if root == "" {
		return nil, nil, nil, nil, nil, "", nil
	}
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(p.config.S3Bucket),
		Prefix: aws.String(root)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, nil, nil, nil, nil, "", err
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if !manifest.IsCleanedLeftover(root, key) || kept[key] {
				continue
			}
			obj := sweptFrom(o)
			if shared[key] {
				sharedLeft = append(sharedLeft, obj)
				continue
			}
			left = append(left, obj)
		}
	}
	all := append(slices.Clip(left), sharedLeft...)
	if len(all) == 0 {
		return nil, nil, nil, nil, nil, "", nil
	}
	stored := manifest.NewStoredUploads(client, p.config.S3Bucket)
	free, inside, held, unchecked, err := cleanedUnheld(ctx, stored, root, all, sweptKey)
	if err != nil {
		return nil, nil, nil, nil, unchecked, "", err
	}
	if len(held) > 0 {
		// CleanedLeftoverOf listed its roots already, so this lists none.
		if heldRoot, err = stored.Holding(ctx, held[0].key); err != nil {
			return nil, nil, nil, nil, all, "", err
		}
	}
	left, sharedLeft = nil, nil
	for _, o := range free {
		if shared[o.key] {
			sharedLeft = append(sharedLeft, o)
			continue
		}
		left = append(left, o)
	}
	// A copy shared holds is said as one, whatever root it is in.
	for _, o := range inside {
		if shared[o.key] {
			sharedLeft = append(sharedLeft, o)
			continue
		}
		nested = append(nested, o)
	}
	return left, sharedLeft, nested, held, nil, heldRoot, nil
}

// cleanedLeft is what cleanedLeftovers takes for a stopped run's, for
// sweepObjects to delete, or reportUnnamed to name (#2111), of what kept and
// shared (cleanedKeeps) leave, and S3 dates before cutoff. What it can't take
// is said on stderr: a root it couldn't list; the files in one it couldn't
// check for a manifest; those shared holds, whose key, its slashes collapsed,
// is a file's of this upload, which deleting could delete on a store that
// holds the two keys as one object; and those S3 dates from cutoff on, or
// not at all (keptRecent, #2203). Those files are kept, named, and counted in
// Result.Undeleted, as an object the resume couldn't delete is, erring high
// (#1959), but for a copy finds takes (legacyAmong) of those shared holds and
// those in a root below. who is "run" or "cycle", and to what the sweep does
// there. #2422: of those shared holds and those in a root below, what
// another upload's manifest names (names) is kept as that upload's first
// (keptNamed), and, when the manifests can't all be read, every one is kept
// and counted there, so neither line says any of it can be deleted.
func (p *Pipeline) cleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, cutoff time.Time,
	kept, shared map[string]bool, who, to string, names otherNames, finds *legacyFinds) []sweptObject {
	root := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID)
	left, sharedLeft, nested, held, unchecked, heldRoot, err := p.cleanedLeftovers(ctx, client, root, kept, shared)
	// #2422: one line for the two, as keptNamed says them.
	unnamed := p.keptNamed(ctx, append(slices.Clip(nested), sharedLeft...), names, []string{root}, who)
	nested, sharedLeft = nil, nil
	for _, o := range unnamed {
		if shared[o.key] {
			sharedLeft = append(sharedLeft, o)
			continue
		}
		nested = append(nested, o)
	}
	// #2312 review round 5: a copy a direct upload before v0.44.0 stored is
	// kept as one, not said as a file that can be deleted.
	nested = p.legacyAmong(ctx, finds, nested)
	sharedLeft = p.legacyAmong(ctx, finds, sharedLeft)
	b := p.config.S3Bucket
	where := fmt.Sprintf("a stopped %s left in s3://%s/%s, where a direct upload before v0.52.0 stored this upload's "+
		"files, which no manifest names", who, b, root)
	p.keptNested(nested, where, "file", "files")
	p.keptHeld(held, heldRoot, where)
	left, recent := beforeCutoff(left, cutoff)
	p.keptRecent(recent, cutoff, where)
	switch {
	case err == nil:
	case len(unchecked) == 0:
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list s3://%s/%s, where a direct upload before v0.52.0 stored this upload's "+
			"files, to %s what a stopped %s left there: %v. Any file such a %s stored there that no manifest names stays "+
			"billed, and the budget doesn't count it\n", b, root, to, who, err, who)
	default:
		p.keptUnchecked(unchecked, err, where, "file", "files")
	}
	if len(sharedLeft) > 0 {
		bytes, keys := p.keptCounted(sharedLeft)
		has, them, files, is := "each has", "them", "files", "each is a second copy"
		if len(sharedLeft) == 1 {
			has, them, files, is = "it has", "it", "file", "it is a second copy"
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) %s: %s the key, its slashes collapsed, of a file this upload "+
			"stores in s3://%s/%s, and a store can hold the two keys as one object, so deleting %s could delete this "+
			"upload's %s. S3 holds two objects: there %s, billed, which you can delete. The budget counts %s, as it "+
			"counts an object the resume couldn't delete: %s\n", len(sharedLeft), plural(len(sharedLeft), "file", "files"),
			sweptBytes(bytes), where, has, b,
			manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, DirectFilesSegment+"/"), them, files, is, them, keys)
	}
	return left
}

// keptUnchecked says on stderr that the sweep keeps unchecked, objects that
// a stopped run left where, which unheld couldn't check for an upload's
// manifest in their roots, with err, and counts them (keptCounted); one and
// many name them. Each error of StoredUploads names the root it listed.
func (p *Pipeline) keptUnchecked(unchecked []sweptObject, err error, where, one, many string) {
	if len(unchecked) == 0 {
		return
	}
	bytes, keys := p.keptCounted(unchecked)
	they, are, stays, them := "they", "are", "They stay", "them"
	if len(unchecked) == 1 {
		they, are, stays, them = "it", "is", "It stays", "it"
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) %s: the resume couldn't check whether an upload's manifest is stored in "+
		"a root %s %s in (%v), so %s may be that upload's. %s billed; the budget counts %s, as it counts an object the "+
		"resume couldn't delete: %s\n", len(unchecked), plural(len(unchecked), one, many), sweptBytes(bytes), where, they,
		are, err, they, stays, them, keys)
}

// keptCounted counts objs, files the sweep keeps that may be a stopped run's
// (cleanedLeft), in Result.Undeleted, and returns their bytes and their keys,
// the first unnamedShown named, each as shownKey shows it.
func (p *Pipeline) keptCounted(objs []sweptObject) (bytes int64, keys string) {
	var named []string
	for i, o := range objs {
		bytes += o.bytes
		p.noteUndeletedIn(o.class, ClassTotal{Bytes: o.bytes, Stored: o.bytes, Objects: 1})
		if i < unnamedShown {
			named = append(named, shownKey("s3://"+p.config.S3Bucket+"/"+o.key)) // #2312 review round 5
		}
	}
	if n := len(objs) - unnamedShown; n > 0 {
		named = append(named, fmt.Sprintf("and %d more", n))
	}
	return bytes, strings.Join(named, ", ")
}

// keptNested says on stderr that the sweep keeps nested, objects that a
// stopped run left where, each in an upload root below this upload's that
// holds no manifest (unheld, #2125 review B1′), and counts them
// (keptCounted); one and many name them. Such a root is also what a file of
// this upload's own from under a source directory named uploads/ is in,
// wp-content/uploads/2024/05/ for one, so the line says that too, and that
// such a file can be deleted (delta review L2).
func (p *Pipeline) keptNested(nested []sweptObject, where, one, many string) {
	if len(nested) == 0 {
		return
	}
	bytes, keys := p.keptCounted(nested)
	each, they, file, stays, them := "each is", "they", "files", "They stay", "them"
	if len(nested) == 1 {
		each, they, file, stays, them = "it is", "it", "file", "It stays", "it"
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) %s: %s in an upload root below this upload's that holds no manifest. "+
		"An upload stored at a prefix inside this upload's files/ stores its objects in such a root when its manifest "+
		"is under another spelling of that prefix, which S3 keys apart, as x//y is of x/y, so %s may be that upload's. "+
		"Or %s may be this upload's own: a stopped run's %s from under a source directory named uploads/, as in "+
		"wp-content/uploads/2024/05/. If no upload is stored at that prefix, you can delete %s. "+
		"%s billed; the budget counts %s, as it counts an object the resume couldn't delete: %s\n", len(nested),
		plural(len(nested), one, many), sweptBytes(bytes), where, each, they, they, file, them, stays, them, keys)
}

// keptHeld says on stderr that the sweep keeps held, files that a stopped
// run left where, each in an upload root that holds an object named like a
// manifest, root the first (cleanedUnheld, #2821), and counts them
// (keptCounted). The name is no proof of whose they are: another upload's
// manifest, a planted one, or a stopped run's copy of a source file so
// named. Counted, they err high where they are that upload's; left out, as
// before, a planted one had this upload's own copies billed and never
// booked.
func (p *Pipeline) keptHeld(held []sweptObject, root, where string) {
	if len(held) == 0 {
		return
	}
	bytes, keys := p.keptCounted(held)
	each, they, stays, them := "each is", "they are", "They stay", "them"
	if len(held) == 1 {
		each, they, stays, them = "it is", "it is", "It stays", "it"
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) %s: %s in an upload root that holds an object named like a manifest, "+
		"s3://%s/%s, which may be another upload's, and no name tells whether %s this upload's files or that upload's. "+
		"Find out whose they are before you remove anything there. %s billed; the budget counts %s, as it counts an "+
		"object the resume couldn't delete, which errs high if they are that upload's: %s\n", len(held),
		plural(len(held), "file", "files"), sweptBytes(bytes), where, each, p.config.S3Bucket, root, they, stays, them,
		keys)
}

// ownUnheld is those of left, the data objects unnamedObjects found under
// roots, the upload's own, in no root below them (unheld, #2125 review). The
// upload's own root holds its manifest, so its own objects are left to the
// sweep, and a key in no root below it asks nothing. One in a root below it
// is another upload's: it is left when its root holds a manifest, and kept,
// said and counted when it holds none (keptNested, review B1′), as are those
// it couldn't check (keptUnchecked), but for a copy finds takes of those in
// a root that holds none (legacyAmong); who is "run" or "cycle". #2422: of
// those in a root that holds none, what another upload's manifest names
// (names) is kept as that upload's first (keptNamed), and, when the
// manifests can't all be read, every one is kept and counted there, so
// keptNested says none of it can be deleted.
func (p *Pipeline) ownUnheld(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, left []sweptObject,
	who string, names otherNames, finds *legacyFinds) []sweptObject {
	free, nested, unchecked, err := unheld(ctx, manifest.NewStoredUploads(client, p.config.S3Bucket), left, sweptKey, roots)
	where := p.ownWhere(roots, who)
	nested = p.keptNamed(ctx, nested, names, roots, who) // #2422
	nested = p.legacyAmong(ctx, finds, nested)           // #2312 review round 5
	p.keptNested(nested, where, "object", "objects")
	p.keptUnchecked(unchecked, err, where, "object", "objects")
	return free
}

// ownWhere is where ownUnheld's objects are, for the lines that say what the
// sweep keeps of them; who is "run" or "cycle".
func (p *Pipeline) ownWhere(roots []string, who string) string {
	return fmt.Sprintf("a stopped %s left under s3://%s/%s, which no manifest names", who, p.config.S3Bucket, roots[0])
}

// sweepObjects deletes the data objects under roots that listed found keep
// doesn't hold and S3 dates before cutoff, in no root below them that holds
// an upload's manifest (ownUnheld), and what cleanedLeft takes; stored is
// keep's keys as stored (sweepKeeps). #2203: those it keeps for their date
// are said and counted (keptRecent). #2312: it returns, undeleted, those a
// direct upload before v0.44.0 stored under files/ or shard-, of those it
// would delete and those it keeps for another reason (legacyFinds).
func (p *Pipeline) sweepObjects(ctx context.Context, client sweepAPI, roots []string, cutoff time.Time,
	listed sweepListing, keep, stored map[string]bool) (legacy []sweptObject) {
	if listed.err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list s3://%s/%s to remove what a stopped run left there: %v. Any "+
			"object such a run stored there that no manifest names stays billed, and the budget doesn't count it\n",
			p.config.S3Bucket, listed.failed, listed.err)
	}
	finds := &legacyFinds{client: client, roots: roots}
	left := p.ownUnheld(ctx, client, roots, listed.left, "run", listed.names, finds)
	left, recent := beforeCutoff(left, cutoff)
	p.keptRecent(recent, cutoff, p.ownWhere(roots, "run"))
	kept, shared := cleanedKeeps(keep, stored, listed.seen)
	left = append(left, p.cleanedLeft(ctx, client, cutoff, kept, shared, "run", "remove", listed.names,
		finds)...) // #2111
	left = p.keptNamed(ctx, left, listed.names, roots, "run") // #2381
	// #2312 review round 4: a copy a direct upload before v0.44.0 stored of a
	// source file under files/ or shard-, which no key tells from these. What
	// another upload's manifest names of these is kept first, as its data
	// (#2381), and sweepNamed keeps what it names of the copies found here
	// before keptLegacy says them, so none of it is said as a copy to remove
	// by hand.
	left = p.legacyAmong(ctx, finds, left)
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
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not delete s3://%s/%s, which a stopped run stored and no manifest names: "+
				"%s. It may still be stored and billed until you delete it; the budget counts it\n",
				p.config.S3Bucket, o.key, reason)
			p.noteUndeletedIn(o.class, ClassTotal{Bytes: o.bytes, Stored: o.bytes, Objects: 1})
		}
	}
	return finds.found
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
	listed sweepListing, keep, stored map[string]bool) {
	base := roots[0]
	partials := listed.partials
	if listed.err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list s3://%s/%s to find what a stopped cycle left there: %v. Any "+
			"object such a cycle stored there that no manifest names stays billed, and the budget doesn't count it; "+
			"so does the upload's partial manifest, which this writer's role can't delete\n", p.config.S3Bucket,
			listed.failed, listed.err)
	}
	left := p.ownUnheld(ctx, client, roots, listed.left, "cycle", listed.names, nil)
	left, recent := beforeCutoff(left, cutoff)
	p.keptRecent(recent, cutoff, p.ownWhere(roots, "cycle")) // #2203
	kept, shared := cleanedKeeps(keep, stored, listed.seen)
	left = append(left, p.cleanedLeft(ctx, client, cutoff, kept, shared, "cycle", "find", listed.names,
		nil)...) // #2111
	left = p.keptNamed(ctx, left, listed.names, roots, "cycle") // #2381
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
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  This writer's role can't delete, by design, what upload %s leaves under s3://%s/%s: %s. "+
		"%s billed; a role with s3:DeleteObject can delete %s: %s%s\n", p.config.UploadID, p.config.S3Bucket, base,
		strings.Join(what, ", and "), stays, them, strings.Join(keys, ", "), more)
}

// sweepUploads aborts the multipart uploads under roots (sweepRoots)
// initiated before cutoff that have received no part for the quiet period.
// A listing that fails is said once, for the first root it failed under.
//
// #2125 review: one in a root below roots that holds an upload's manifest,
// another upload's stored at a prefix inside files/, is left, as the sweep
// leaves its objects (unheld). And the direct uploader stores a large file
// by multipart, so a run before #2052 under x//y that stopped while it stored
// one left the upload open under the prefix cleaned, in
// x/y/uploads/<id>/files/ (manifest.CleanedFilesRoot), which wasn't listed:
// its parts stayed, billed, named nowhere. One there is aborted under the
// binding cleanedLeftovers deletes a file there by: a key with no ".", ".."
// or empty segment below the root, in no root that holds an upload's
// manifest. One whose roots can't be checked is left, said, and counted, and
// so is one in a root there that holds an object named like a manifest,
// which no name tells whose it is (#2821).
//
// #2203: one S3 dates from cutoff on, the second this run started by S3's
// clock (sweepCutoff), or not at all, is left, said and counted, as one that
// received a part within the quiet period is. It was left with no word, and
// the budget didn't count its parts.
func (p *Pipeline) sweepUploads(ctx context.Context, client sweepAPI, roots []string, cutoff time.Time) {
	var now time.Time
	var open, cleanedOpen []types.MultipartUpload
	seen := map[string]bool{}   // by upload ID
	recent := map[string]bool{} // by upload ID: initiated from cutoff on, or undated
	warned := false
	cleaned := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID)
	listed := roots
	if cleaned != "" {
		listed = append(slices.Clip(roots), cleaned)
	}
	for _, base := range listed {
		pages := s3list.NewListMultipartUploadsPaginator(client, &s3.ListMultipartUploadsInput{
			Bucket: aws.String(p.config.S3Bucket), Prefix: aws.String(base)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				if !warned {
					_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list the multipart uploads under s3://%s/%s to abort those a "+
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
				id, key := aws.ToString(u.UploadId), aws.ToString(u.Key)
				if !strings.HasPrefix(key, base) || seen[id] {
					continue
				}
				if u.Initiated == nil || !u.Initiated.Before(cutoff) {
					recent[id] = true
				}
				if base == cleaned {
					if manifest.IsCleanedLeftover(cleaned, key) {
						seen[id] = true
						cleanedOpen = append(cleanedOpen, u)
					}
					continue
				}
				seen[id] = true
				open = append(open, u)
			}
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	holders := manifest.NewStoredUploads(client, p.config.S3Bucket)
	uploadKey := func(u types.MultipartUpload) string { return aws.ToString(u.Key) }
	why := map[string]error{} // by upload ID: why its roots couldn't be checked
	// #2125 review B1′ keeps an object in a root below that holds no
	// manifest; an upload there is aborted as before.
	open, ownNested, ownUnchecked, ownErr := unheld(ctx, holders, open, uploadKey, roots)
	cleanedOpen, cleanedNested, cleanedHeld, cleanedUnchecked, cleanedErr := cleanedUnheld(ctx, holders, cleaned,
		cleanedOpen, uploadKey)
	open, cleanedOpen = append(open, ownNested...), append(cleanedOpen, cleanedNested...)
	for _, u := range ownUnchecked {
		why[aws.ToString(u.UploadId)] = ownErr
	}
	for _, u := range cleanedUnchecked {
		why[aws.ToString(u.UploadId)] = cleanedErr
	}
	// #2821: one in a root that holds an object named like a manifest is
	// left, as before, and its parts counted: no name tells whose it is.
	heldIn := map[string]string{} // by upload ID: the root
	for _, u := range cleanedHeld {
		root, err := holders.Holding(ctx, aws.ToString(u.Key)) // listed already
		if err == nil && root == "" {
			err = errors.New("its root no longer lists as holding one")
		}
		if err != nil {
			why[aws.ToString(u.UploadId)] = err
			continue
		}
		heldIn[aws.ToString(u.UploadId)] = root
	}
	for _, u := range slices.Concat(open, ownUnchecked, cleanedOpen, cleanedUnchecked, cleanedHeld) {
		key := aws.ToString(u.Key)
		last, bytes, gone, err := uploadParts(ctx, client, p.config.S3Bucket, u)
		switch {
		case gone:
			continue // completed or aborted since it was listed
		case err != nil:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left the multipart upload of s3://%s/%s, which a stopped run may have left "+
				"open: its parts can't be listed (%v). S3 bills them until it is aborted, and the budget doesn't count "+
				"them\n", p.config.S3Bucket, key, err)
			continue
		case why[aws.ToString(u.UploadId)] != nil:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left the multipart upload of s3://%s/%s, which a stopped run may have left "+
				"open: the resume couldn't check whether an upload's manifest is stored in a root it is in (%v), so it "+
				"may be that upload's. S3 bills its parts until it is aborted; the budget counts them\n",
				p.config.S3Bucket, key, why[aws.ToString(u.UploadId)])
			p.noteUndeletedIn(types.StorageClass(u.StorageClass), openParts(bytes))
			continue
		case heldIn[aws.ToString(u.UploadId)] != "":
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left the multipart upload of s3://%s/%s, which a stopped run may have left "+
				"open: it is in an upload root that holds an object named like a manifest, s3://%s/%s, which may be "+
				"another upload's, and no name tells whose it is. S3 bills its parts until it is aborted; the budget "+
				"counts them\n", p.config.S3Bucket, key, p.config.S3Bucket, heldIn[aws.ToString(u.UploadId)])
			p.noteUndeletedIn(types.StorageClass(u.StorageClass), openParts(bytes))
			continue
		case recent[aws.ToString(u.UploadId)]:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left the multipart upload of s3://%s/%s: S3 dates its start from %s on, the "+
				"second this resume started by S3's clock, or gives it no date, so a run that started meanwhile may be "+
				"storing it. If none is, S3 bills its parts until it is aborted (`cargoship delete` aborts one quiet "+
				"for %s); the budget counts them\n", p.config.S3Bucket, key, cutoff.UTC().Format(time.RFC3339),
				sweepQuietPeriod)
			p.noteUndeletedIn(types.StorageClass(u.StorageClass), openParts(bytes))
			continue
		case now.Sub(last) < sweepQuietPeriod:
			ago := now.Sub(last)
			if ago < 0 {
				ago = 0
			}
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left the multipart upload of s3://%s/%s: it received a part %s ago, so a run "+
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
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not abort the multipart upload of s3://%s/%s, which a stopped run left "+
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
