package pipeline

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// LegacyKept is what a resume found under its upload, and kept, at keys a
// direct upload from v0.31.0 to v0.43.x stored its files at,
// uploads/<id>/<path> with no files/ segment, outside shard-<n>/ and files/,
// that no manifest names (#2312). Such an upload saved no partial manifest,
// so its resume stores every file again, and those objects are most likely a
// stopped run's copies. The resume deletes none of them: nothing ties them
// to this resume's source, or tells them from the objects of a run of that
// release still storing the upload, whose manifest would name them. They
// stay billed until removed by hand, and the budget doesn't count them. A
// copy such a run stored under shard-<n>/ or files/, of a source file whose
// path starts with one, isn't here: nothing tells it from a stopped run's
// data object, so the sweep deletes it as one (docs/guides/resuming.md).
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
// to v0.43.x stored its files at that no manifest names, and counts them in
// p.legacyKept (Result.LegacyKept), not in Result.Undeleted: the budget
// doesn't count them (#2312). It deletes none. One in an upload root below
// the upload's own that holds a manifest is another upload's, and left out
// (unheld). One in such a root that holds none, or whose roots couldn't be
// checked, is kept and named apart, for another upload may be stored there.
// Their keys are written to a file under legacyKeysDir, one per line, those
// named apart last, after a legacyCheckFirst line, for the cleanup by hand
// docs/guides/resuming.md describes; one that holds a line break is left out
// of it. A key is said on stderr as shownKey shows it.
func (p *Pipeline) keptLegacy(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, legacy []sweptObject) {
	if len(legacy) == 0 {
		return
	}
	free, nested, unchecked, err := unheld(ctx, manifest.NewStoredUploads(client, p.config.S3Bucket), legacy, sweptKey, roots)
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
	var keys []string
	for i, o := range kept {
		if i < unnamedShown {
			keys = append(keys, shownKey("s3://"+b+"/"+o.key))
		}
	}
	if more := n - unnamedShown; more > 0 {
		keys = append(keys, fmt.Sprintf("and %d more", more))
	}
	fmt.Fprintf(os.Stderr, "⚠️  Kept %d %s (%s) under s3://%s/%s at keys a direct upload before v0.44.0 stored its "+
		"files at, which no manifest names (#2312). %s %s most likely %s a stopped run of that release stored: such a "+
		"run recorded nothing of what it stored, so this resume stored every file again. %s billed until you remove "+
		"%s, and the budget doesn't count %s. %s. Copy out any you want, then remove the rest by hand once no run of "+
		"that release is still storing this upload, as the Resuming guide describes: %s\n", n,
		plural(n, "object", "objects"), legacyBytes(k), b, roots[0], they, are, copies, stay, them, them, listed,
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
	fmt.Fprintf(os.Stderr, "⚠️  %d of them %s in an upload root below this upload's that %s. Another upload may be "+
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
	return file, left, nil
}
