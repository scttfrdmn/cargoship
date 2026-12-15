package pipeline

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// LegacyKept is what a resume found under its upload, and kept, at keys a
// direct upload from v0.31.0 to v0.43.x stored its files at,
// uploads/<id>/<path> with no files/ segment, that no manifest names
// (#2312). Such an upload saved no partial manifest, so its resume stores
// every file again, and those objects are most likely a stopped run's
// copies. The resume deletes none of them: nothing ties them to this
// resume's source, or tells them from the objects of a run of that release
// still storing the upload, whose manifest would name them. They stay
// billed until removed by hand, and the budget doesn't count them.
type LegacyKept struct {
	Objects int64 // objects kept
	Bytes   int64 // their bytes, as S3 lists them
	// ByClass is the objects and bytes by the class S3 listed each in
	// (STANDARD for none).
	ByClass map[types.StorageClass]ClassTotal
	// KeysFile is the file their keys are listed in, one per line, or ""
	// when it couldn't be written.
	KeysFile string
}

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
// Their keys are written to a file under legacyKeysDir, one per line, for
// the cleanup by hand docs/guides/resuming.md describes; one that holds a
// line break is left out of it.
func (p *Pipeline) keptLegacy(ctx context.Context, client s3.ListObjectsV2APIClient, roots []string, legacy []sweptObject) {
	if len(legacy) == 0 {
		return
	}
	free, nested, unchecked, err := unheld(ctx, manifest.NewStoredUploads(client, p.config.S3Bucket), legacy, sweptKey, roots)
	apart := append(slices.Clip(nested), unchecked...)
	kept := append(slices.Clip(free), apart...)
	if len(kept) == 0 {
		return
	}
	slices.SortFunc(kept, func(a, b sweptObject) int { return strings.Compare(a.key, b.key) })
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
	file, left, ferr := writeLegacyKeys(p.config.UploadID, kept)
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
			keys = append(keys, "s3://"+b+"/"+o.key)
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
			named = append(named, "s3://"+b+"/"+o.key)
		}
	}
	if more := len(apart) - unnamedShown; more > 0 {
		named = append(named, fmt.Sprintf("and %d more", more))
	}
	fmt.Fprintf(os.Stderr, "⚠️  %d of them %s in an upload root below this upload's that %s. Another upload may be "+
		"stored there, at a prefix inside this upload's, so check that none is before you remove %s: %s\n",
		len(apart), plural(len(apart), "is", "are"), why, plural(len(apart), "it", "those"), strings.Join(named, ", "))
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

// writeLegacyKeys writes the keys of kept to the file of upload id under
// legacyKeysDir, one per line, and returns its path and how many it left
// out, those whose key holds a line break, which a line can't hold.
func writeLegacyKeys(id string, kept []sweptObject) (file string, left int, err error) {
	dir, err := legacyKeysDir()
	if err != nil {
		return "", 0, err
	}
	if !manifest.IsUploadIDSegment(id) {
		return "", 0, fmt.Errorf("upload ID %q can't name a file", id)
	}
	var sb strings.Builder
	for _, o := range kept {
		if strings.ContainsAny(o.key, "\r\n") {
			left++
			continue
		}
		sb.WriteString(o.key)
		sb.WriteByte('\n')
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, fmt.Errorf("create %s: %w", dir, err)
	}
	file = filepath.Join(dir, id+".txt")
	if err := os.WriteFile(file, []byte(sb.String()), 0o600); err != nil {
		return "", 0, fmt.Errorf("write %s: %w", file, err)
	}
	return file, left, nil
}
