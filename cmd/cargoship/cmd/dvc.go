package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// NewDVCCmd returns the 'dvc' parent command with subcommands for interacting
// with DVC stage metadata embedded in CargoShip manifests (v0.13.0).
func NewDVCCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dvc",
		Short: "Inspect and export DVC stage metadata from a CargoShip archive",
		Long: `Commands for working with DVC (Data Version Control) stage metadata
embedded in CargoShip manifests.

Use 'cargoship upload --dvc-auto' to annotate uploads with per-file stage
information from dvc.yaml before using these commands.`,
	}

	cmd.AddCommand(newDVCStagesCmd())
	cmd.AddCommand(newDVCStatusCmd())
	cmd.AddCommand(newDVCExportCmd())

	return cmd
}

// ---------------------------------------------------------------------------
// dvc stages
// ---------------------------------------------------------------------------

// newDVCStagesCmd returns the 'dvc stages' subcommand.
func newDVCStagesCmd() *cobra.Command {
	var (
		region     string
		jsonOutput bool
	)

	cmd := &cobra.Command{
		Use:   "stages S3_URL",
		Short: "List DVC pipeline stages and their file counts from a manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			m, _, err := loadManifestFromS3URL(ctx, args[0], region, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			vfs := archivefs.New(m)
			stages := vfs.Stages()

			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(stages)
			}

			if len(stages) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "(no DVC stage metadata)")
				return nil
			}

			// Sort stage names for deterministic output.
			names := make([]string, 0, len(stages))
			for n := range stages {
				names = append(names, n)
			}
			sort.Strings(names)

			for _, name := range names {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %-20s %d file(s)\n", name, stages[name])
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&region, "region", "", regionFlagUsage)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

// ---------------------------------------------------------------------------
// dvc status
// ---------------------------------------------------------------------------

// newDVCStatusCmd returns the 'dvc status' subcommand.
func newDVCStatusCmd() *cobra.Command {
	var (
		region      string
		stageFilter string
		jsonOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "status LOCAL_PATH S3_URL",
		Short: "Compare local files against a manifest (unchanged / modified / missing)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			localPath := args[0]
			s3URL := args[1]

			absLocal, err := filepath.Abs(localPath)
			if err != nil {
				return fmt.Errorf("resolve local path: %w", err)
			}

			m, _, err := loadManifestFromS3URL(ctx, s3URL, region, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			q := manifest.NewManifestQuery(m)
			files := q.ListFiles("")
			if stageFilter != "" {
				files = filterByStage(files, stageFilter)
				if len(files) == 0 {
					return fmt.Errorf("no files found for DVC stage %q", stageFilter)
				}
			}

			// Path is the path the manifest records (the uploading host's
			// absolute source path); LocalPath is the file compared, relative to
			// LOCAL_PATH (#1254).
			type fileStatus struct {
				Path      string `json:"path"`
				LocalPath string `json:"local_path"`
				Status    string `json:"status"`
			}
			results := make([]fileStatus, 0, len(files))

			localCopy := manifest.DVCLocalPathFunc(m, absLocal)
			notRegular := 0
			for _, fe := range files {
				// #984: by the path relative to the upload's source, as dvc
				// export lays out its .dvc files.
				localFile, err := localCopy(fe.Path)
				if err != nil {
					return fmt.Errorf("dvc status: %w", err)
				}
				status := computeFileStatus(cmd.ErrOrStderr(), absLocal, localFile, fe.ContentHash)
				rel, rerr := filepath.Rel(absLocal, localFile)
				if rerr != nil {
					rel = localFile
				}
				results = append(results, fileStatus{Path: fe.Path, LocalPath: rel, Status: status})
				if status == statusNotRegular {
					notRegular++
				}
			}
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), notRegularSummary(notRegular))

			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(results)
			}

			// #1254: the file compared, not the uploading host's recorded path.
			for _, r := range results {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %-12s %s\n", r.Status, r.LocalPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&region, "region", "", regionFlagUsage)
	cmd.Flags().StringVar(&stageFilter, "stage", "", "Filter to files from a specific DVC stage")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

// ---------------------------------------------------------------------------
// dvc export
// ---------------------------------------------------------------------------

// newDVCExportCmd returns the 'dvc export' subcommand.
func newDVCExportCmd() *cobra.Command {
	var (
		region     string
		outputDir  string
		force      bool
		allowMixed bool // #1735 review
	)

	cmd := &cobra.Command{
		Use:   "export S3_URL [OUTPUT_DIR]",
		Short: "Download a manifest and generate .dvc sidecar files",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			out := outputDir
			if len(args) == 2 {
				out = args[1]
			}
			if out == "" {
				out = "dvc-files"
			}

			m, mr, err := loadManifestFromS3URL(ctx, args[0], region, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			// #1735 review: as download refuses them, the .dvc files of a
			// version's files outside its source root, which may be copies
			// a newer version replaced.
			if sel := manifest.OutsideSourceRoot(m); sel.Files > 0 && !allowMixed {
				return mr.outsideRefusal("export", m.UploadID, "its files", sel,
					"re-run with --allow-mixed-roots to write .dvc files for them anyway")
			}

			skipped := 0
			opts := &manifest.DVCGenerateOptions{Overwrite: force, OnSkip: func(string) { skipped++ }}
			n, err := m.GenerateDVCFiles(out, opts)
			if err != nil {
				return fmt.Errorf("generate DVC files: %w", err)
			}

			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "📄 %d .dvc file(s) written to %s\n", n, out)
			if skipped > 0 {
				// #916: existing .dvc files are kept, not replaced.
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   %d existing .dvc file(s) kept; use --force to replace them\n", skipped)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&region, "region", "", regionFlagUsage)
	cmd.Flags().String("cache-dir", "", "Has no effect (deprecated)")
	_ = cmd.Flags().MarkDeprecated("cache-dir", dvcCacheDirDeprecation)
	cmd.Flags().StringVar(&outputDir, "output-dir", "", "Directory to write .dvc files (default: dvc-files)")
	cmd.Flags().BoolVar(&force, "force", false, "Replace existing .dvc files (by default they are kept)")
	cmd.Flags().BoolVar(&allowMixed, "allow-mixed-roots", false,
		"Write .dvc files for a version whose files aren't all under its source root (a chain uploaded from different "+
			"directories, or one a prune compacted): a file a newer version replaced gets one too, at its whole path")
	return cmd
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// dvcCacheDirDeprecation is the deprecation notice of `dvc export --cache-dir`
// and `upload --dvc-cache-dir` (#1188). Both only set dvc_compatibility.cache_dir
// on the in-memory manifest, which neither command writes back and nothing
// reads, so they never had an effect.
const dvcCacheDirDeprecation = "it has no effect: the .dvc files don't use the DVC cache directory, " +
	"and it was never stored in the manifest (#1188)"

// loadManifestFromS3URL parses an s3://bucket/prefix/uploads/<id> URL, creates
// an S3 client, and loads the version's effective manifest: for an incremental
// version, the whole dataset rather than its delta (#975). It prints nothing on
// stdout, since the dvc commands can print JSON there. When the dataset's
// files don't share one source root it says so on warn, as restore does, and
// returns how (#1735 review).
func loadManifestFromS3URL(ctx context.Context, s3URL, region string, warn io.Writer) (*manifest.Manifest, mixedRoots, error) {
	// #1238: the upload's URL, parsed as info parses it.
	bucket, actualPrefix, uploadID, err := parseUploadURL(s3URL)
	if err != nil {
		return nil, mixedRoots{}, err
	}

	cfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return nil, mixedRoots{}, fmt.Errorf("load AWS config: %w", err)
	}
	s3Client := newS3Client(cfg)
	kmsClient := newKMSClient(cfg, s3Client, bucket)

	// Decryption-aware: handles --encrypt-manifest uploads (#479).
	m, es, err := resolveEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID, false)
	if err != nil {
		return nil, mixedRoots{}, err
	}
	_, _ = fmt.Fprint(warn, es.mixedRoots.warning(uploadID))
	return m, es.mixedRoots, nil
}

// filterByStage returns only files whose DVCMetadata.Stage matches stage.
func filterByStage(files []manifest.FileEntry, stage string) []manifest.FileEntry {
	out := make([]manifest.FileEntry, 0, len(files))
	for _, f := range files {
		if f.DVCMetadata != nil && f.DVCMetadata.Stage == stage {
			out = append(out, f)
		}
	}
	return out
}

// Statuses computeFileStatus returns for a file it can't compare (#1821).
const (
	statusNotRegular = "cannot compare (not a regular file)"
	statusUnreadable = "cannot compare (unreadable)"
)

// computeFileStatus returns "unchanged", "modified", "missing", "cannot
// compare (no checksum)", statusNotRegular or statusUnreadable for the local
// file at localPath, below root, compared to the manifest's ContentHash.
//
// #1821: the file is opened as an upload opens a source file
// (pipeline.OpenSourceFile), following no link below root and refusing a
// FIFO, socket or device without opening it. It was hashed by path, so a
// FIFO hung the command, and a link to a device such as /dev/zero (which a
// git checkout can hold) was read without end. Why a file can't be read is
// said on w, in dvc status's words (#1829), but not for a file that isn't
// regular: its status says so, and the command sums them up in one line
// (notRegularSummary).
func computeFileStatus(w io.Writer, root, localPath, contentHash string) string {
	f, err := pipeline.OpenSourceFile(root, localPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "missing"
		}
		status, linked := unopenedStatus(root, localPath)
		switch {
		case linked != "":
			_, _ = fmt.Fprintf(w, "warning: dvc status: %s wasn't compared: %s on its path is a symbolic link, "+
				"and dvc status follows no link, as an upload doesn't\n", relToRoot(root, localPath), linked)
		case status == statusUnreadable:
			_, _ = fmt.Fprintf(w, "warning: dvc status: can't read %s: %v\n", relToRoot(root, localPath), err)
		}
		return status
	}
	defer func() { _ = f.Close() }()
	return openedFileStatus(w, relToRoot(root, localPath), f, contentHash)
}

// openedFileStatus is computeFileStatus for the opened file r, at rel below
// the checkout.
func openedFileStatus(w io.Writer, rel string, r io.Reader, contentHash string) string {
	if contentHash == "" {
		// #984: no MD5 in the manifest (--no-file-checksums, or an upload from
		// before #987), so there is nothing to compare with. Presence alone
		// isn't "unchanged".
		return "cannot compare (no checksum)"
	}
	h, err := manifest.ContentHashOf(r)
	if err != nil {
		_, _ = fmt.Fprintf(w, "warning: dvc status: can't read %s: %v\n", rel, err)
		return statusUnreadable
	}
	if h == contentHash {
		return "unchanged"
	}
	return "modified"
}

// unopenedStatus is the status of localPath, below root, that
// pipeline.OpenSourceFile didn't open, by what an lstat of each component of
// its path finds, as the open follows no link below root. linked is a
// directory on the path that is a symbolic link, relative to root, if one is.
//
// #1829: a file where a directory of the path would be, as a parent that is
// a regular file, leaves nothing at the path, so it is "missing", as when the
// directory is missing. It was statusUnreadable, with a warning.
func unopenedStatus(root, localPath string) (status, linked string) {
	rel, err := filepath.Rel(root, localPath)
	if err != nil {
		return statusUnreadable, ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		last := i == len(parts)-1
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return "missing", ""
		case err != nil:
			return statusUnreadable, ""
		case fi.Mode()&fs.ModeSymlink != 0 && !last:
			return statusUnreadable, filepath.Join(parts[:i+1]...)
		case !last && !fi.IsDir():
			return "missing", ""
		case last && !fi.Mode().IsRegular():
			return statusNotRegular, ""
		}
	}
	return statusUnreadable, ""
}

// relToRoot is localPath relative to root, as the status lines print it, or
// localPath when it isn't below root.
func relToRoot(root, localPath string) string {
	rel, err := filepath.Rel(root, localPath)
	if err != nil {
		return localPath
	}
	return rel
}

// notRegularSummary is dvc status's one line about the n files it didn't
// compare because they aren't regular files, or "" for none (#1829). Each
// one's status says it too. A checkout from a DVC symlink cache is all
// links, and a line per file said the upload's "source-file TOCTOU".
func notRegularSummary(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("warning: dvc status: %d file(s) aren't regular files, so they weren't compared. dvc status "+
		"follows no symbolic link, as an upload doesn't, and a checkout from DVC's symlink cache type is all "+
		"links: check one made with the copy, reflink or hardlink type.\n", n)
}
