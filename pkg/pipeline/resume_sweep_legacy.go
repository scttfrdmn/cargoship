package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// LegacyKept is what a resume found under its upload, and kept, at keys a
// direct upload from v0.31.0 to v0.43.x stored its files at,
// uploads/<id>/<path> with no files/ segment, that no manifest names
// (#2312). Such an upload saved no partial manifest, so its resume stores
// every file again, and those objects are most likely a stopped run's
// copies. The resume deletes none of them: nothing ties them to this
// resume's source, or tells them from the objects of a run of that release
// still storing the upload, whose manifest would name them. They stay
// billed until removed by hand, and the budget doesn't count them. A copy
// such a run stored under shard-<n>/ or files/, of a source file whose path
// starts with one, is among them when a HEAD shows the metadata that
// release's uploader gave it (keepLegacyData, review round 4), as is one
// under the prefix cleaned, where such a run to a prefix like x//y stored
// the files.
type LegacyKept struct {
	Objects int64 // objects kept
	Bytes   int64 // their bytes, as S3 lists them
	// ByClass is the objects and bytes by the class S3 listed each in
	// (STANDARD for none).
	ByClass map[types.StorageClass]ClassTotal
	// KeysFile is the file their keys are listed in, one per line, or ""
	// when it couldn't be written. Those to check before removing come
	// last, after a line that starts with legacyCheckFirst.
	KeysFile string
}

// legacyCheckFirst starts the line of a keys file (writeLegacyKeys) after
// which the keys to check before removing are listed, those in an upload
// root below the upload's own that holds no manifest, or couldn't be checked
// for one (#2312 review round 3). The Resuming guide's loop stops at it. No
// key starts with it: each is under the upload's root, uploads/<id>/.
const legacyCheckFirst = "# check first"

// legacyKeysDir is the directory keptLegacy lists each upload's kept keys
// in, ~/.cargoship/legacy-copies.
func legacyKeysDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, ".cargoship", "legacy-copies"), nil
}

// keptLegacy says on stderr what legacy holds, the objects unnamedObjects
// found under roots, the upload's own, at keys a direct upload from v0.31.0
// to v0.43.x stored its files at that no manifest names, with those
// keepLegacyData found such an upload stored under files/ or shard-, or
// under the prefix cleaned (review rounds 4 and 5, legacyFinds), and counts
// them in p.legacyKept (Result.LegacyKept), not in Result.Undeleted: the
// budget doesn't count them (#2312). It deletes none. One in an upload root
// below the upload's own that holds a manifest is another upload's, and left
// out (unheld). One in such a root that holds none, under roots or under the
// prefix cleaned, or whose roots couldn't be checked, is kept and named
// apart, for another upload may be stored there.
// Their keys are written to a file under legacyKeysDir, one per line, those
// named apart last, after a legacyCheckFirst line, for the cleanup by hand
// docs/guides/resuming.md describes; one that holds a line break is left out
// of it. A key is said on stderr as shownKey shows it.
func (p *Pipeline) keptLegacy(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, legacy []sweptObject) {
	if len(legacy) == 0 {
		return
	}
	free, nested, unchecked, err := unheld(ctx, manifest.NewStoredUploads(client, p.config.S3Bucket), legacy, sweptKey, roots)
	// #2312 review round 5: one under the prefix cleaned in an upload root
	// below the upload's own there, which cleanedLeftovers found holds no
	// manifest (cleanedUnheld), as unheld asks only below roots.
	if c := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID); c != "" {
		up := strings.TrimSuffix(c, DirectFilesSegment+"/")
		own := free[:0:0]
		for _, o := range free {
			if strings.HasPrefix(o.key, c) && manifest.InUploadRootBelow(up, o.key) {
				nested = append(nested, o)
				continue
			}
			own = append(own, o)
		}
		free = own
	}
	byKey := func(a, b sweptObject) int { return strings.Compare(a.key, b.key) }
	free = slices.SortedFunc(slices.Values(free), byKey)
	apart := slices.SortedFunc(slices.Values(append(slices.Clip(nested), unchecked...)), byKey)
	kept := slices.SortedFunc(slices.Values(append(slices.Clip(free), apart...)), byKey)
	if len(kept) == 0 {
		return
	}
	k := LegacyKept{ByClass: map[types.StorageClass]ClassTotal{}}
	for _, o := range kept {
		class := o.class
		if class == "" {
			class = types.StorageClassStandard
		}
		t := k.ByClass[class]
		t.Objects++
		t.Bytes += o.bytes
		t.Stored += o.bytes
		k.ByClass[class] = t
		k.Objects++
		k.Bytes += o.bytes
	}
	file, left, ferr := writeLegacyKeys(p.config.UploadID, free, apart)
	if ferr == nil {
		k.KeysFile = file
	}
	p.legacyKept = k

	n := len(kept)
	they, are, stay, them, copies := "They", "are", "They stay", "them", "copies"
	if n == 1 {
		they, are, stay, them, copies = "It", "is", "It stays", "it", "a copy"
	}
	keysAre := "Their keys are"
	if n == 1 {
		keysAre = "Its key is"
	}
	listed := fmt.Sprintf("%s in %s, one per line", keysAre, file)
	switch {
	case ferr != nil:
		listed = fmt.Sprintf("%s in no file: %v. The Resuming guide lists %s with `aws s3api list-objects-v2`",
			keysAre, ferr, them)
	case left > 0:
		listed += fmt.Sprintf(", but for %d that %s a line break", left, plural(left, "holds", "hold"))
	}
	b := p.config.S3Bucket
	var under []string
	for _, o := range kept {
		root := roots[0]
		if !strings.HasPrefix(o.key, root) {
			// keepLegacyData's, under the prefix cleaned.
			root = strings.TrimSuffix(manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID), DirectFilesSegment+"/")
		}
		if u := "s3://" + b + "/" + root; !slices.Contains(under, u) {
			under = append(under, u)
		}
	}
	var keys []string
	for i, o := range kept {
		if i < unnamedShown {
			keys = append(keys, shownKey("s3://"+b+"/"+o.key))
		}
	}
	if more := n - unnamedShown; more > 0 {
		keys = append(keys, fmt.Sprintf("and %d more", more))
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) under %s at keys a direct upload before v0.44.0 stored its "+
		"files at, which no manifest names (#2312). %s %s most likely %s a stopped run of that release stored: such a "+
		"run recorded nothing of what it stored, so this resume stored every file again. %s billed until you remove "+
		"%s, and the budget doesn't count %s. %s. Copy out any you want, then remove the rest by hand once no run of "+
		"that release is still storing this upload, as the Resuming guide describes: %s\n", n,
		plural(n, "object", "objects"), legacyBytes(k), strings.Join(under, " and "), they, are, copies, stay, them, them, listed,
		strings.Join(keys, ", "))
	if len(apart) == 0 {
		return
	}
	why := "holds no manifest"
	if len(unchecked) > 0 {
		why = fmt.Sprintf("holds no manifest, or couldn't be checked for one (%v)", err)
	}
	var named []string
	for i, o := range apart {
		if i < unnamedShown {
			named = append(named, shownKey("s3://"+b+"/"+o.key))
		}
	}
	if more := len(apart) - unnamedShown; more > 0 {
		named = append(named, fmt.Sprintf("and %d more", more))
	}
	last := ""
	if ferr == nil {
		last = fmt.Sprintf("; the keys file lists %s last, after its %q line", plural(len(apart), "it", "them"),
			legacyCheckFirst)
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %d of them %s in an upload root below this upload's that %s. Another upload may be "+
		"stored there, at a prefix inside this upload's, so check that none is before you remove %s%s: %s\n",
		len(apart), plural(len(apart), "is", "are"), why, plural(len(apart), "it", "those"), last,
		strings.Join(named, ", "))
}

// shownKey is s, an S3 URI that holds a key S3 listed, as a message shows it
// (#2312 review round 3): as it is when it is valid UTF-8 and every rune
// prints, or else quoted, with each that doesn't escaped (\r, \n, \x1b,
// \u202e), so a key can't move the cursor, clear the line or reorder the
// text on a terminal, and still says each byte it holds.
func shownKey(s string) string {
	if utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return s
	}
	return strconv.Quote(s)
}

// legacyBytes is k's bytes, and by class when it holds more than one.
func legacyBytes(k LegacyKept) string {
	classes := slices.Sorted(maps.Keys(k.ByClass))
	if len(classes) == 1 {
		return fmt.Sprintf("%s in %s", sweptBytes(k.Bytes), classes[0])
	}
	by := make([]string, 0, len(classes))
	for _, c := range classes {
		by = append(by, fmt.Sprintf("%s %s", c, sweptBytes(k.ByClass[c].Bytes)))
	}
	return fmt.Sprintf("%s: %s", sweptBytes(k.Bytes), strings.Join(by, ", "))
}

// writeLegacyKeys writes the keys of free, then, after a line that starts
// with legacyCheckFirst, those of apart, to the file of upload id under
// legacyKeysDir, one per line, and returns its path and how many it left
// out, those whose key holds a line break, which a line can't hold. It
// writes a file beside it and renames that onto it (#2312 review round 3),
// so a link at the file's name is replaced, not followed.
func writeLegacyKeys(id string, free, apart []sweptObject) (file string, left int, err error) {
	return writeLegacyKeysOps(fsync.Ops{}, id, free, apart)
}

// writeLegacyKeysOps is writeLegacyKeys with the fsyncs it makes, so the
// file survives a power loss whole (#2959); a test replaces them.
func writeLegacyKeysOps(ops fsync.Ops, id string, free, apart []sweptObject) (file string, left int, err error) {
	dir, err := legacyKeysDir()
	if err != nil {
		return "", 0, err
	}
	if err := resume.ValidateUploadID(id); err != nil {
		return "", 0, fmt.Errorf("name the keys file: %w", err)
	}
	var sb strings.Builder
	write := func(objects []sweptObject) {
		for _, o := range objects {
			if strings.ContainsAny(o.key, "\r\n") {
				left++
				continue
			}
			sb.WriteString(o.key)
			sb.WriteByte('\n')
		}
	}
	write(free)
	if len(apart) > 0 {
		sb.WriteString(legacyCheckFirst + ": each key below is in an upload root below this upload's that holds no " +
			"manifest, or couldn't be checked for one. Another upload may be stored there: check before you remove it.\n")
		write(apart)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, fmt.Errorf("create %s: %w", dir, err)
	}
	file = filepath.Join(dir, id+".txt")
	tmp, err := os.CreateTemp(dir, id+".*.tmp")
	if err != nil {
		return "", 0, fmt.Errorf("write %s: %w", file, err)
	}
	_, err = tmp.WriteString(sb.String())
	if serr := ops.SyncFile(tmp); err == nil { // #2959: synced before the rename, the directory after
		err = serr
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), file)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", 0, fmt.Errorf("write %s: %w", file, err)
	}
	if err := ops.SyncDir(dir); err != nil {
		return "", 0, fmt.Errorf("write %s: %w", file, err)
	}
	return file, left, nil
}

// legacyPathMeta is the metadata key the direct uploader of v0.31.0 to v0.43.x
// gave each object it stored, the file's local path (v0.43.1
// pkg/pipeline/direct_uploader.go:299). #1037 removed it in v0.44.0, the
// release #1020 moved direct objects under files/ in, and no other writer
// ever set it, so an object that carries it is a copy such a release stored
// (#2312 review round 4).
const legacyPathMeta = "cargoship-file-path"

// legacyHeadWorkers is how many HEADs headLegacy sends at once.
const legacyHeadWorkers = 16

// legacyHeads is what headLegacy found of a set of objects.
type legacyHeads struct {
	plain  []sweptObject // stored, without legacyPathMeta
	legacy []sweptObject // stored, with it
	gone   []sweptObject // a HEAD found no object
	failed []sweptObject // a HEAD failed otherwise
	denied int           // how many of failed S3 denied (headDenied)
	err    error         // the first such failure
}

// headDenied reports whether err is S3 refusing a HEAD: AccessDenied or
// Forbidden, or a 403 with no code (deniedHead), as a HEAD's has no body.
// So a HEAD with expired or invalid credentials reads as one too, and the
// refusal's advice says to check them (#2359 review round 5).
func headDenied(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden":
			return true
		}
	}
	return deniedHead(err)
}

// headLegacy HEADs each of objs, for whether it carries legacyPathMeta,
// legacyHeadWorkers at a time.
func headLegacy(ctx context.Context, client headObjectAPI, bucket string, objs []sweptObject) legacyHeads {
	type answer struct {
		legacy bool
		err    error
	}
	answers := make([]answer, len(objs))
	sem := make(chan struct{}, legacyHeadWorkers)
	var wg sync.WaitGroup
	for i, o := range objs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key)})
			if err != nil {
				answers[i] = answer{err: err}
				return
			}
			_, has := out.Metadata[legacyPathMeta]
			answers[i] = answer{legacy: has}
		}()
	}
	wg.Wait()
	var h legacyHeads
	for i, a := range answers {
		switch {
		case a.err != nil && manifest.IsNotFound(a.err):
			h.gone = append(h.gone, objs[i])
		case a.err != nil:
			h.failed = append(h.failed, objs[i])
			if headDenied(a.err) {
				h.denied++
			}
			if h.err == nil {
				h.err = a.err
			}
		case a.legacy:
			h.legacy = append(h.legacy, objs[i])
		default:
			h.plain = append(h.plain, objs[i])
		}
	}
	return h
}

// legacyDataRoots are the roots under which an object the sweep takes for a
// stopped run's data object (under shard-<n>/ or files/) may be a copy a
// direct upload from v0.31.0 to v0.43.x stored, of a source file whose path
// starts with files/ or shard-: the upload's own root, when such an upload
// stored this upload's files there (preFilesRoot), and the files/ root under
// the prefix as path.Join cleaned it (manifest.CleanedFilesRoot), where such
// an upload to x//y stored those of files/.
func (p *Pipeline) legacyDataRoots(roots []string) []string {
	var in []string
	if p.preFilesRoot(roots[0]) {
		in = append(in, roots[0])
	}
	if c := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID); c != "" {
		in = append(in, c)
	}
	return in
}

// keepLegacyData returns those of left, objects sweepObjects would delete
// or keeps for another reason (legacyAmong), that aren't a copy a direct upload from v0.31.0 to v0.43.x stored
// (#2312 review round 4), and those that are, for keptLegacy to say and
// count with the others. Such an upload stored a source file whose path
// starts with files/ or shard- at uploads/<id>/files/… or
// uploads/<id>/shard-…, where a run since v0.44.0 stores its files and
// chunks, so nothing in its key tells it from a stopped run's, and the sweep
// deleted it, though it may be the only copy of the file: the resume's
// source may not be that upload's (a wrong --upload-id), or a run of that
// release may still be storing it. Each one under legacyDataRoots is HEADed:
// one that carries legacyPathMeta is such a copy. One a HEAD finds gone is
// dropped. One a HEAD fails for otherwise is kept, said, and counted in
// Result.Undeleted, as an object the resume couldn't delete is.
func (p *Pipeline) keepLegacyData(ctx context.Context, client headObjectAPI, roots []string, left []sweptObject) (rest,
	legacy []sweptObject) {
	in := p.legacyDataRoots(roots)
	var asked []sweptObject
	for _, o := range left {
		if slices.ContainsFunc(in, func(r string) bool { return strings.HasPrefix(o.key, r) }) {
			asked = append(asked, o)
			continue
		}
		rest = append(rest, o)
	}
	if len(asked) == 0 {
		return rest, nil
	}
	h := headLegacy(ctx, client, p.config.S3Bucket, asked)
	if len(h.failed) > 0 {
		bytes, keys := p.keptCounted(h.failed)
		they, stays, them := "they are", "They stay", "them"
		if len(h.failed) == 1 {
			they, stays, them = "it is", "It stays", "it"
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept %d %s (%s) a stopped run may have left under upload %s, which no manifest "+
			"names: the HEAD that tells whether %s a copy a direct upload before v0.44.0 stored, which may be the only "+
			"copy of a file, failed (%v) (#2312). %s billed; the budget counts %s, as it counts an object the resume "+
			"couldn't delete: %s%s\n", len(h.failed), plural(len(h.failed), "object", "objects"), sweptBytes(bytes),
			p.config.UploadID, they, h.err, stays, them, keys, p.nestedCaution(h.failed))
	}
	plain := make(map[string]bool, len(h.plain))
	for _, o := range h.plain {
		plain[o.key] = true
	}
	rest = rest[:0]
	for _, o := range left { // in the order sweepObjects deletes them
		if plain[o.key] || !slices.ContainsFunc(in, func(r string) bool { return strings.HasPrefix(o.key, r) }) {
			rest = append(rest, o)
		}
	}
	return rest, h.legacy
}

// legacyFinds gathers, for keptLegacy, the copies a direct upload from
// v0.31.0 to v0.43.x stored under files/ or shard- that a resume's sweep
// (sweepObjects) finds by HEAD (keepLegacyData, legacyAmong): among the
// objects it would delete, and among those it keeps for another reason
// first (#2312 review round 5), a second copy of one of this upload's files
// under the prefix cleaned (cleanedLeft's shared) and one in an upload root
// below this upload's that holds no manifest (keptNested), whose lines say
// it can be deleted. A ghostship cycle's sweep has none, and HEADs nothing:
// its writer can't (#2270).
type legacyFinds struct {
	client headObjectAPI
	roots  []string // the upload's own (sweepRoots)
	found  []sweptObject
}

// legacyAmong returns those of objs that keepLegacyData doesn't find are
// such a copy, and adds those it does to f; a nil f returns objs.
func (p *Pipeline) legacyAmong(ctx context.Context, f *legacyFinds, objs []sweptObject) []sweptObject {
	if f == nil || len(objs) == 0 {
		return objs
	}
	rest, legacy := p.keepLegacyData(ctx, f.client, f.roots, objs)
	f.found = append(f.found, legacy...)
	return rest
}

// nestedCaution is what the failed-HEAD line of keepLegacyData adds for those
// of objs in an upload root below this upload's, under its own root or the
// prefix cleaned, as keptNested's line says of them (#2359 review round 5):
// they reach it only from a root that holds no manifest (unheld,
// cleanedUnheld), where another upload may be stored. "" when none is.
func (p *Pipeline) nestedCaution(objs []sweptObject) string {
	own := []string{manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, "")}
	if c := manifest.CleanedFilesRoot(p.config.S3Prefix, p.config.UploadID); c != "" {
		own = append(own, strings.TrimSuffix(c, DirectFilesSegment+"/"))
	}
	n := 0
	for _, o := range objs {
		if slices.ContainsFunc(own, func(r string) bool { return manifest.InUploadRootBelow(r, o.key) }) {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(". %d of them %s in an upload root below this upload's that holds no manifest. An upload "+
		"stored at a prefix inside this upload's files/ stores its objects in such a root when its manifest is under "+
		"another spelling of that prefix, so %s may be that upload's: check that none is before you remove %s",
		n, plural(n, "is", "are"), plural(n, "it", "they"), plural(n, "it", "them"))
}

// refuseOverLegacy refuses a resume, before it stores anything, that would
// store a file, or in a chunked run (direct false) a chunk, at a key that
// holds a copy a direct upload from v0.31.0 to v0.43.x stored (#2312 review
// round 4), as S3 would replace the copy, which may be the only one of its
// file. Such an upload stored a source file whose path starts with files/ or
// shard- at uploads/<id>/files/… or uploads/<id>/shard-…, where a run since
// v0.44.0 stores its files and chunks: its copy of files/a.txt is at the key
// this run stores a.txt at. Only a resume to the upload's own root
// (preFilesRoot) is checked, as only there did such an upload store at those
// keys, and not a ghostship cycle, whose writer can't HEAD what it stored
// (#2270). The client must be an *s3.Client, as the sweep's is.
func (p *Pipeline) refuseOverLegacy(ctx context.Context, rootPath string, direct bool) error {
	if p.config.ResumeUploadID == "" || !p.config.UseRealS3 || p.config.SyncCycle == resume.CycleGhostship {
		return nil
	}
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return nil
	}
	return p.refuseOverLegacyWith(ctx, client, rootPath, direct)
}

// refuseOverLegacyWith is refuseOverLegacy's check, made with client. It
// lists the upload's root, as the skip check does (resumeIndex.listed, which
// it shares), and HEADs each object there that no partial manifest names at
// a key this run may store at: files/<path> where the source holds <path>
// and isn't a directory there, in a direct run, and a chunk's key
// (chunkShaped) in a chunked one. One that carries legacyPathMeta, or whose
// HEAD fails but with a 404, refuses the resume, by key and the file it
// would store there. A listing that fails is a warning, and the run goes on.
func (p *Pipeline) refuseOverLegacyWith(ctx context.Context, client storedObjectsAPI, rootPath string, direct bool) error {
	root := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, "")
	if !p.preFilesRoot(root) {
		return nil
	}
	b := p.config.S3Bucket
	var sizes map[string]int64
	var err error
	if p.resumeIdx != nil {
		sizes, err = p.resumeIdx.listed.all(ctx, client, b, root)
	} else {
		sizes, err = listStoredSizes(ctx, client, b, root)
	}
	switch {
	case err != nil && endedBy(ctx, err):
		return err
	case err != nil:
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list s3://%s/%s to check that this resume stores nothing over a copy "+
			"a direct upload before v0.44.0 stored there of a file whose path starts with files/ or shard- (%v) "+
			"(#2312). Such a copy, at a key this resume stores a file or chunk at, is replaced\n", b, root, err)
		return nil
	}
	named := p.resumeIdx.namedKeys(p.config.S3Prefix)
	var asked []sweptObject
	stores := map[string]string{} // a key asked, by the source path this run stores there
	for k := range sizes {
		rel, ok := strings.CutPrefix(k, root)
		if !ok || named[k] {
			continue
		}
		if src, isFile := strings.CutPrefix(rel, DirectFilesSegment+"/"); direct && isFile {
			if !plainSegments(src) {
				continue
			}
			fi, err := os.Lstat(filepath.Join(rootPath, filepath.FromSlash(src)))
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && fi.IsDir() {
				continue // this run stores no file there
			}
			stores[k] = src
			asked = append(asked, sweptObject{key: k})
			continue
		}
		if !direct && chunkShaped(rel) {
			asked = append(asked, sweptObject{key: k})
		}
	}
	if len(asked) == 0 {
		return nil
	}
	h := headLegacy(ctx, client, b, asked)
	if err := ctx.Err(); err != nil {
		return err
	}
	over := slices.SortedFunc(slices.Values(append(slices.Clip(h.legacy), h.failed...)),
		func(a, c sweptObject) int { return strings.Compare(a.key, c.key) })
	if len(over) == 0 {
		return nil
	}
	// #2359 review round 5 (#2381): one another upload's manifest names is
	// that upload's data, as a version `cargoship dataset prune` compacted
	// names the objects of the versions it removed. It is refused as
	// refuseNamedResume refuses, and none is offered for deletion; when the
	// manifests can't all be read, the advice to delete a copy says so.
	unread, err := p.refuseOverNamed(ctx, over, direct)
	if err != nil {
		return err
	}
	failed := make(map[string]bool, len(h.failed))
	for _, o := range h.failed {
		failed[o.key] = true
	}
	var keys []string
	for i, o := range over {
		if i == unnamedShown {
			keys = append(keys, fmt.Sprintf("and %d more", len(over)-unnamedShown))
			break
		}
		k := shownKey("s3://" + b + "/" + o.key)
		if src, ok := stores[o.key]; ok {
			k += " (where it would store " + shownKey(src) + ")"
		}
		if failed[o.key] && len(h.legacy) > 0 {
			k += " (its HEAD failed)"
		}
		keys = append(keys, k)
	}
	var why []string
	if n := len(h.legacy); n > 0 {
		why = append(why, fmt.Sprintf("%d %s a copy a direct upload before v0.44.0 stored of a file, which may be "+
			"the only copy of that file", n, plural(n, "object is", "objects are each")))
	}
	if n := len(h.failed); n > 0 {
		such := "such a copy"
		if len(h.legacy) == 0 {
			such = "a copy a direct upload before v0.44.0 stored of a file, which may be the only copy of that file,"
		}
		why = append(why, fmt.Sprintf("the HEAD that tells whether %d %s %s failed (%v)", n,
			plural(n, "object is", "objects are"), such, h.err))
	}
	what := "a chunk"
	if direct {
		what = "a file"
	}
	remedy := overLegacyRemedy(len(h.legacy), h.denied, len(h.failed))
	if unread != nil && len(h.legacy) > 0 {
		remedy += fmt.Sprintf(". Before you delete a copy, check that no other upload's manifest under s3://%s/%s "+
			"names it, which a version `cargoship dataset prune` compacted does of the objects of the versions it "+
			"removed: they couldn't all be read (%v)", b, manifest.UploadsPrefix(p.config.S3Prefix), unread)
	}
	return fmt.Errorf("refusing to resume upload %s (#2312): %s, at a key this resume would store %s at, which "+
		"would replace it. %s: %s", p.config.UploadID, strings.Join(why, ", and "), what, remedy,
		strings.Join(keys, ", "))
}

// refuseOverNamed is refuseOverLegacyWith's check of over, the objects it
// would refuse to store over, against the other manifests under the prefix
// (p.names, #2381): a refusal, by #2381's rule, when one names any of them,
// as this resume would replace that upload's data, or the error that kept
// them from being read, for the refusal's advice to say. It reads nothing
// for a run that has no names, as one with no other manifest to read.
func (p *Pipeline) refuseOverNamed(ctx context.Context, over []sweptObject, direct bool) (unread, refusal error) {
	if p.names == nil {
		return nil, nil
	}
	named, err := p.names(ctx)
	switch {
	case err != nil && endedBy(ctx, err):
		return nil, err
	case err != nil:
		return err, nil
	}
	var by, keys []string
	for _, o := range over {
		ids := named[o.key]
		if len(ids) == 0 {
			continue
		}
		keys = append(keys, o.key)
		for _, id := range ids {
			if !slices.Contains(by, id) {
				by = append(by, id)
			}
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	slices.Sort(by)
	b := p.config.S3Bucket
	shown := make([]string, 0, min(len(keys), unnamedShown)+1)
	for i, k := range keys {
		if i == unnamedShown {
			shown = append(shown, fmt.Sprintf("and %d more", len(keys)-unnamedShown))
			break
		}
		shown = append(shown, shownKey("s3://"+b+"/"+k))
	}
	what := "a chunk"
	if direct {
		what = "a file"
	}
	return nil, fmt.Errorf("refusing to resume upload %s (#2381): %s %s %d %s stored under its ID, at a key this "+
		"resume would store %s at, which would replace it, so that version would no longer restore. Don't delete "+
		"%s: %s that upload's data. Nothing was stored; %s: %s", p.config.UploadID,
		plural(len(by), "upload", "uploads"), strings.Join(by, ", ")+plural(len(by), " names", " name"), len(keys),
		plural(len(keys), "object", "objects"), what, plural(len(keys), "it", "them"),
		plural(len(keys), "it is", "they are"), namedRemedy(p.config), strings.Join(shown, ", "))
}

// overLegacyRemedy is what refuseOverLegacyWith's refusal says to do, by
// cause (#2312 review round 5), of copies, the objects that are a copy a
// direct upload before v0.44.0 stored, and failed, those whose HEAD failed,
// denied of them by S3. A copy is copied out and deleted. An object whose
// HEAD failed may be the stopped run's own, so it isn't to be deleted: one S3
// denied needs s3:GetObject, which a HEAD needs, and without which it can't
// be copied out either, or credentials that aren't expired or invalid, which
// a HEAD's 403 reads as too (headDenied); one that failed otherwise, as
// SlowDown or a 500 does, needs only another try.
func overLegacyRemedy(copies, denied, failed int) string {
	switch {
	case failed == 0:
		return fmt.Sprintf("Copy out any you want to keep, delete %s, then resume again, as the Resuming guide "+
			"describes", plural(copies, "it", "them"))
	case copies == 0 && denied == failed:
		return fmt.Sprintf("Grant this run s3:GetObject on %s, which a HEAD needs, or check its credentials, then "+
			"resume again",
			plural(denied, "it", "them"))
	case copies == 0 && denied == 0:
		return "Resume again once S3 answers the HEAD: an error such as SlowDown or InternalError passes"
	}
	var do []string
	if copies > 0 {
		do = append(do, fmt.Sprintf("copy out any copy you want to keep, delete %s, as the Resuming guide describes",
			plural(copies, "the copy", "the copies")))
	}
	if denied > 0 {
		do = append(do, "grant this run s3:GetObject on each object whose HEAD S3 denied, which a HEAD needs, or "+
			"check its credentials")
	}
	s := strings.Join(do, "; ") + "; then resume again"
	if failed > denied {
		s += ", which asks again each HEAD that failed"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// chunkShaped reports whether rel, a key below an upload's root, is one the
// archiver gives a chunk: shard-<n>/chunk-<n>.tar, or .tar.zst.
func chunkShaped(rel string) bool {
	shard, name, ok := strings.Cut(rel, "/")
	n, isShard := strings.CutPrefix(shard, "shard-")
	if !ok || !isShard || !decimal(n) {
		return false
	}
	id, isChunk := strings.CutPrefix(name, "chunk-")
	if !isChunk {
		return false
	}
	if s, ok := strings.CutSuffix(id, ".tar.zst"); ok {
		return decimal(s)
	}
	s, ok := strings.CutSuffix(id, ".tar")
	return ok && decimal(s)
}

// decimal reports whether s is one or more ASCII digits.
func decimal(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}

// namedKeys is the full key of each object ix's partial manifest records,
// direct files' as recorded and chunks' under prefix (objectKeyFor), with
// each as recorded too; nil for a run that resumes nothing.
func (ix *resumeIndex) namedKeys(prefix string) map[string]bool {
	if ix == nil {
		return nil
	}
	named := make(map[string]bool, len(ix.entries)+2*len(ix.chunks))
	for _, e := range ix.entries {
		named[e.S3Key] = true
	}
	for k := range ix.chunks {
		named[k] = true
		named[objectKeyFor(prefix, k)] = true
	}
	return named
}
