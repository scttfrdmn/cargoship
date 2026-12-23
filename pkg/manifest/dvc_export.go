// Package manifest provides manifest generation and DVC interoperability.
package manifest

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// DVCFile is the top-level structure of a DVC sidecar .dvc file.
//
// DVC v3+ format:
//
//	outs:
//	  - path: data.csv
//	    md5:  a304afb96060aad90176268345e10355
//	    size: 1024000
//	    hash: md5
//	    meta:
//	      cloud_bucket: mybucket
//	      cloud_key: uploads/20251206-abc/shard-0/chunk-0.tar.zst
type DVCFile struct {
	Outs []DVCOutput `yaml:"outs"`
}

// DVCOutput describes a single tracked output entry inside a .dvc file.
type DVCOutput struct {
	// Path is the file path relative to the location of the .dvc file.
	Path string `yaml:"path"`

	// MD5 is the DVC-compatible MD5 hex digest of the tracked file.
	// Required for dvc status to compare workspace content against the record.
	MD5 string `yaml:"md5,omitempty"`

	// Size is the uncompressed file size in bytes.
	Size int64 `yaml:"size,omitempty"`

	// Hash names the scheme MD5 was taken with. CargoShip writes "md5", the MD5
	// of the raw bytes, which is what DVC 3 computes. DVC 3 reads an out without
	// it as a DVC 2 entry ("md5-dos2unix", taken after converting a text file's
	// CRLF line endings to LF), so a CRLF text file looked modified (#1189).
	Hash string `yaml:"hash,omitempty"`

	// Meta carries CargoShip-specific cloud location metadata.
	// DVC ignores unknown meta fields but passes them through, so they
	// survive round-trips through dvc status / dvc push / dvc pull.
	Meta *DVCMeta `yaml:"meta,omitempty"`
}

// DVCHashMD5 is the DVC 3 hash scheme of an MD5 over a file's raw bytes, the
// value of a .dvc out's `hash` field.
const DVCHashMD5 = "md5"

// DVCMeta holds CargoShip cloud-storage provenance embedded in a .dvc file.
type DVCMeta struct {
	// CloudBucket is the S3 bucket that holds the CargoShip archive chunk.
	CloudBucket string `yaml:"cloud_bucket,omitempty"`

	// CloudKey is the S3 object key of the archive chunk containing this file.
	CloudKey string `yaml:"cloud_key,omitempty"`

	// UploadID is the CargoShip upload session that produced this .dvc file.
	UploadID string `yaml:"upload_id,omitempty"`
}

// DVCGenerateOptions configures .dvc file generation.
type DVCGenerateOptions struct {
	// Overwrite replaces an existing .dvc file. By default it is kept, since it
	// may be a git-tracked file carrying fields CargoShip doesn't write
	// (remote:, deps) (#916).
	Overwrite bool

	// OnSkip, if set, is called with the path of each existing .dvc file kept.
	OnSkip func(path string)

	// caseProbe and normProbe, when set, are a test's answers to whether the
	// output directory ignores case (caseInsensitive) and Unicode
	// normalization (normalizationInsensitive), as a restore's are
	// (SelectiveExtractor.caseProbe, #2413).
	caseProbe, normProbe func(*os.Root) (bool, error)

	// warn is where an export says what it left in the output directory
	// that it couldn't undo, as a probe's file it couldn't remove (#2490):
	// nil is os.Stderr, and a test sets it.
	warn io.Writer
}

// warnings is where an export with opts says what it left that it
// couldn't undo (warn, #2490).
func (opts *DVCGenerateOptions) warnings() io.Writer {
	if opts.warn == nil {
		return termsafe.Stderr()
	}
	return opts.warn
}

// GenerateDVCFiles emits one DVC sidecar .dvc file per FileEntry in the
// manifest into outputDir, preserving the relative directory structure of the
// source tree.
//
// Each .dvc file is named <filename>.dvc and placed in the same subdirectory
// as the file it describes would occupy under outputDir, so that the generated
// tree mirrors the original source layout and can be committed to a DVC
// project alongside the data files.
//
// Only FileEntry values with a non-empty ContentHash are written; entries
// without a hash are silently skipped because dvc status requires the md5
// field to function.
//
// An export in which two files' .dvc files would be one file in outputDir,
// as Data.csv.dvc and data.csv.dvc are on a directory that ignores case, is
// refused before anything is written, naming both files (#2413).
//
// The function returns the number of .dvc files written. It does not modify m.
// It used to set m.DVCCompatibility (files generated, the DVC cache directory),
// but neither caller writes the manifest back afterwards, so that record was
// never stored (#1188).
func (m *Manifest) GenerateDVCFiles(outputDir string, opts *DVCGenerateOptions) (int, error) {
	if opts == nil {
		opts = &DVCGenerateOptions{}
	}

	// #916: every write goes through a root at outputDir, so no manifest entry
	// can place a file outside it. Entries used to be joined onto outputDir as
	// recorded, so a ".." entry overwrote a file elsewhere and an absolute one
	// built a nested <out>/Users/... tree (inside the user's data, since upload's
	// --generate-dvc-files writes into the source directory).
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return 0, fmt.Errorf("create %s: %w", outputDir, err)
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", outputDir, err)
	}
	defer func() { _ = root.Close() }()
	// #2413: two files whose .dvc files are one file there are refused
	// before anything is written.
	if err := m.refuseSharedSidecars(root, outputDir, opts); err != nil {
		return 0, err
	}

	// #2411 review: an error stops the export midway, so it says how far it
	// got, of the .dvc files it would write.
	total := 0
	for _, entry := range m.Files {
		if entry.ContentHash != "" {
			total++
		}
	}
	written, kept := 0, 0
	rd := readingOf(m.SourcePath, m.Files)
	for _, entry := range m.Files {
		if entry.ContentHash == "" {
			continue // no MD5 → skip; dvc status would be useless
		}

		rel, err := dvcRelPath(rd, entry.Path)
		if err != nil {
			return written, fmt.Errorf("%w; %s", err, dvcProgress(written, kept, total))
		}
		n, err := writeDVCFile(root, rel, entry, m.UploadID, m.Bucket, opts)
		if err != nil {
			return written, fmt.Errorf("write .dvc file for %s: %w; %s", entry.Path, err, dvcProgress(written, kept, total))
		}
		written += n
		kept += 1 - n
	}
	return written, nil
}

// dvcProgress says how far an export got before an error stopped it: the .dvc
// files written and kept, of total.
func dvcProgress(written, kept, total int) string {
	s := fmt.Sprintf("wrote %d of the %d .dvc files before it", written, total)
	switch kept {
	case 0:
	case 1:
		s += ", and kept 1 existing one"
	default:
		s += fmt.Sprintf(", and kept %d existing ones", kept)
	}
	return s
}

// dvcRelPath is where an entry's .dvc file goes, relative to the output
// directory: the entry's path relative to the upload's source, slash-separated.
// An entry with a ".." segment, or nothing left after cleaning, is refused
// rather than remapped (#916).
//
// A Windows writer's path, as restore judges one (rd, the version's
// pathReading), has its `\` read as a separator on any OS and its drive
// dropped, as restore lays it out (#1836). On POSIX, `C:\data\x.txt` was one
// name.
func dvcRelPath(rd pathReading, entryPath string) (string, error) {
	win := rd.windowsFile(entryPath)
	rel := rd.relative(entryPath) // #1826
	rel = strings.TrimPrefix(rel, filepath.ToSlash(filepath.VolumeName(rel)))
	if win {
		rel = trimDrive(rel)
	}
	rel = strings.TrimLeft(rel, "/")
	var clean []string
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("refusing to write a .dvc file for %q: the path leaves the output directory", entryPath)
		}
		clean = append(clean, seg)
	}
	if len(clean) == 0 {
		return "", fmt.Errorf("refusing to write a .dvc file for %q: no usable path", entryPath)
	}
	return strings.Join(clean, "/"), nil
}

// DVCLocalPath returns where the local copy of the entry of m at entryPath
// lies under localRoot: at the entry's path relative to the upload's source,
// as dvc export places its .dvc file (#984). Entries record the absolute path
// walked at upload, so joining one onto localRoot named a file that never
// exists. An entry dvc export would refuse (a ".." segment, or no usable
// path) is refused here too. It reads every path m records to judge one
// under a root of "." or none, as dvc export does (#1886 review round 2), so
// for many paths use DVCLocalPathFunc.
func DVCLocalPath(m *Manifest, localRoot, entryPath string) (string, error) {
	return DVCLocalPathFunc(m, localRoot)(entryPath)
}

// DVCLocalPathFunc returns DVCLocalPath for m and localRoot, judging how m's
// paths are read once, for each path of m it is called with.
func DVCLocalPathFunc(m *Manifest, localRoot string) func(entryPath string) (string, error) {
	rd := readingOf(m.SourcePath, m.Files)
	return func(entryPath string) (string, error) {
		rel, err := dvcRelPath(rd, entryPath)
		if err != nil {
			return "", err
		}
		return filepath.Join(localRoot, filepath.FromSlash(rel)), nil
	}
}

// writeDVCFile creates the .dvc sidecar for one FileEntry at rel+".dvc" inside
// root, keeping an existing one unless opts.Overwrite. It returns 1 when it
// wrote a file. Only a regular file there is an existing .dvc file: anything
// else is refused, with Overwrite too (#2366).
func writeDVCFile(root *os.Root, rel string, entry FileEntry, uploadID, bucket string, opts *DVCGenerateOptions) (int, error) {
	dvcRel := rel + ".dvc"
	if fi, err := root.Lstat(dvcRel); err == nil {
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			return 0, fmt.Errorf("refusing to write %s: it is a symlink", dvcRel)
		case fi.IsDir():
			// #2366: a directory was kept as the .dvc file, so the file had
			// none, and the export said it skipped one that exists.
			return 0, fmt.Errorf("refusing to write %s: it is a directory", dvcRel)
		case !fi.Mode().IsRegular():
			return 0, fmt.Errorf("refusing to write %s: it is not a regular file", dvcRel)
		}
		if !opts.Overwrite {
			if opts.OnSkip != nil {
				opts.OnSkip(dvcRel)
			}
			return 0, nil
		}
	}
	if err := prepareParents(root, dvcRel); err != nil {
		return 0, err
	}

	out := DVCOutput{
		Path: path.Base(rel),
		MD5:  entry.ContentHash,
		Size: entry.Size,
		Hash: DVCHashMD5,
	}

	// Attach cloud provenance when we have enough information.
	if bucket != "" || entry.S3Key != "" || uploadID != "" {
		out.Meta = &DVCMeta{
			CloudBucket: bucket,
			CloudKey:    entry.S3Key,
			UploadID:    uploadID,
		}
	}

	data, err := yaml.Marshal(DVCFile{Outs: []DVCOutput{out}})
	if err != nil {
		return 0, fmt.Errorf("marshal yaml: %w", err)
	}
	if err := writeContained(root, dvcRel, data, restoreMode(root, dvcRel, 0, false)); err != nil {
		return 0, err
	}
	return 1, nil
}
