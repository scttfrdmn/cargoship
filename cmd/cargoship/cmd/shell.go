package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/repl"
)

// NewShellCmd creates the interactive shell command. When called with an S3 URL
// it opens an archive filesystem shell for navigating a CargoShip archive
// without extraction. When called without arguments it starts the generic
// CargoShip REPL.
func NewShellCmd() *cobra.Command {
	var (
		region         string
		cacheGB        int64
		trustPlaintext bool         // #1581
		trustKeys      manifestKeys // #2300
		allowRelocated bool         // #1715
	)

	cmd := &cobra.Command{
		Use:     "shell [S3_URL]",
		Aliases: []string{"repl", "interactive"},
		Short:   "Navigate a CargoShip archive or start an interactive shell",
		Long: `When called with an S3 URL, opens an interactive filesystem shell for
browsing and inspecting a CargoShip archive without downloading files.

  cargoship shell s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718

When called without arguments, starts the generic CargoShip REPL.

Archive shell commands:
  ls [path]         List files and directories
  cd <dir>          Change current directory
  pwd               Print current directory
  cat <file>        Stream file content to stdout
  head <file> [n]   Print first n lines (default 10)
  stat <file>       Show file metadata (size, hash, chunk, DVC stage, git commit)
  find <pattern>    Find files by glob pattern (e.g. *.csv, data/*.parquet)
  stage list        List all DVC pipeline stages and their file counts
  stage <name>      List files belonging to a DVC stage
  get [-f] <file> [dst]  Extract file to a local path (default: current directory; -f replaces an existing file)
  help              Show this help
  exit / quit       Exit the shell

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so cat, head and
get read nothing through it; --trust-plaintext-manifest accepts one you know
is genuine. One written before v0.44.0 gets a warning.

An upload copied or moved here, whose manifest records another upload ID, is
refused unless --allow-relocated is given; then it is read from its own
objects, as restore, browse and download read it.

A version whose chain's versions were uploaded from different source
directories, or a compacted chain of them, lists the older directories' files
under their whole path, with a file a newer version replaced among them. get
refuses such a file, as download does, unless it is given
--allow-mixed-roots: get --allow-mixed-roots <file> [dst]. So do cat and head
(cat --allow-mixed-roots <file>).

A command line, in the archive shell and the generic REPL, is split into
words as a POSIX shell splits it: quote a path that holds a space
("my file.txt" or 'my file.txt'), or put a backslash before the space
(my\ file.txt). A name that begins or ends with a space is named quoted too
(" lead.txt"). Inside double quotes, \" and \\ stand for " and \; inside
single quotes, nothing is special. Nothing is expanded: no variables, ~ or
globs (find matches its pattern itself). Any Unicode space separates words.

On Windows a backslash is a path separator, kept as written outside quotes
and in them (get a.txt C:\dest, upload \\nas\share\data ...), so put a
path with a space in quotes. It escapes only a double quote, as Windows
programs read their arguments: \" is a quote in the word, so a quoted path
that ends with a backslash is written with two, "C:\my dir\\".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// #1651, and the #1767 review: checked with or without a URL, so
			// a bad value isn't taken without a word by the generic REPL.
			if err := checkCacheGB(cmd, cacheGB); err != nil {
				return err
			}
			if len(args) == 1 {
				return runArchiveShell(cmd.Context(), args[0], region, cacheGB, shellTrust{trustPlaintext, trustKeys}, allowRelocated)
			}
			// No S3 URL provided — fall back to the generic CargoShip REPL.
			logger := slog.Default()
			sh := repl.NewShell(cmd.Root(), logger)
			logger.Info("Starting CargoShip interactive shell")
			return sh.Start()
		},
	}

	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().Int64Var(&cacheGB, "cache-gb", 10, cacheGBUsage)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)
	addTrustManifestKeyFlag(cmd, &trustKeys)
	addAllowRelocatedFlag(cmd, &allowRelocated)
	return cmd
}

// shellCacheBytes is the size of shell's chunk cache for --cache-gb gb: 0 is
// the default, manifest.DefaultChunkCacheSize (10 GB).
func shellCacheBytes(gb int64) int64 {
	if gb == 0 {
		return manifest.DefaultChunkCacheSize
	}
	return gb << 30
}

// shellExtractor is shell's extractor, with a chunk cache of --cache-gb gb.
// Shell restores one file a command from one extractor, so a later command
// reads the chunk an earlier one kept. #2008: an extractor made with 0 keeps
// none, so shell's default, 0, becomes 10 GB instead of passing through.
func shellExtractor(m *manifest.Manifest, storage manifest.S3Downloader, gb int64) *manifest.SelectiveExtractor {
	return manifest.NewSelectiveExtractor(m, storage, shellCacheBytes(gb))
}

// shellTrust is what the shell's reads trust: --trust-plaintext-manifest
// (#1581) and --trust-manifest-key (#2300).
type shellTrust struct {
	plaintext bool
	keys      []string
}

// runArchiveShell loads the manifest from s3URL and starts the filesystem REPL.
// trust is what its reads trust, and allowRelocated is --allow-relocated
// (#1715; shell passed false, so it couldn't open a copy).
func runArchiveShell(ctx context.Context, s3URL, region string, cacheGB int64, trust shellTrust, allowRelocated bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sh, err := openArchiveShell(ctx, s3URL, region, cacheGB, trust, allowRelocated)
	if err != nil {
		return err
	}
	sh.writef("CargoShip Archive Shell  —  type 'help' for commands, 'exit' to quit.\n\n")
	return sh.run(ctx)
}

// openArchiveShell loads the manifest from s3URL and returns the filesystem
// REPL over it, reading stdin and writing stdout, as runArchiveShell runs it.
// trust is what its reads trust.
func openArchiveShell(ctx context.Context, s3URL, region string, cacheGB int64, trust shellTrust,
	allowRelocated bool) (*archiveShell, error) {
	// #1238: the upload's URL, parsed as info parses it.
	bucket, actualPrefix, uploadID, err := parseUploadURL(s3URL)
	if err != nil {
		return nil, err
	}

	cfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	s3Client := newS3Client(cfg)
	kmsClient := newKMSClient(cfg, s3Client, bucket)

	// The whole dataset of an incremental version, not its delta (#975).
	m, es, err := loadEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID, allowRelocated)
	if err != nil {
		return nil, err
	}

	// SetBucket/SetPrefix: fetch from where the manifest was read, not the
	// location baked into it at upload time (#335, #1032).
	// #1581: as restore (#1560), a read of data whose plaintext manifest
	// isn't stored under the data's KMS key fails; #1615: and so does one
	// through a plaintext manifest of its chain.
	storage := es.readGuard(s3Client, kmsClient, bucket, actualPrefix, uploadID, trust.plaintext, trust.keys)
	se := shellExtractor(m, storage, cacheGB).SetBucket(bucket).SetPrefix(actualPrefix)
	view, paths := shellView(m)

	return &archiveShell{
		vfs:      archivefs.New(view),
		paths:    paths,
		se:       se,
		storage:  storage,
		eff:      m,
		mixed:    es.mixedRoots,
		uploadID: uploadID,
		s3URL:    s3URL,
		cwd:      "",
		in:       bufio.NewScanner(os.Stdin),
		out:      termsafe.Stdout(),
	}, nil
}

// shellView returns a copy of m whose file paths are dataset-relative, the tree
// the shell browses and a restore writes, and a map from each of those paths
// back to the path m records, which is what a restore is asked for.
//
// A real upload records each file's absolute source path, and the archive
// filesystem resolves every path the user types without its leading slash, so
// browsing m itself matched nothing: ls at the root panicked, and stat, cat,
// head and get found no file (#983).
//
// Each path is the one a restore writes the file at, so cat, head and get
// find what they restored. On Unix, `\` is an ordinary filename character, so
// a Windows archive's `\`-separated paths showed as flat names that cat and
// head couldn't open and get misreported (#1620); restore reads them as the
// separators they were (#1047), and so does the shell now.
func shellView(m *manifest.Manifest) (*manifest.Manifest, map[string]string) {
	view := *m
	view.Files = make([]manifest.FileEntry, len(m.Files))
	paths := make(map[string]string, len(m.Files))
	restorePath := manifest.RestoreRelativePathFunc(m)
	for i, f := range m.Files {
		rel, err := restorePath(f.Path)
		if err != nil {
			// No safe name to restore to: shown as recorded, and get says
			// why a restore refuses it.
			rel = strings.TrimLeft(filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, f.Path)), "/")
		}
		paths[rel] = f.Path
		f.Path = rel
		view.Files[i] = f
	}
	return &view, paths
}

// archiveShell holds the state for one interactive archive filesystem session.
type archiveShell struct {
	vfs   *archivefs.VirtualFS
	paths map[string]string // shell path -> manifest path (see shellView); nil means the same
	se    *manifest.SelectiveExtractor
	// storage is the guard se reads through (#1581); nil reads unchecked.
	storage    manifestStorageVerdict
	notesShown int // how many of storage's notes were printed
	// eff is the dataset se restores from, upload uploadID's, and mixed how
	// its files don't share one source root (#1713): get refuses a file
	// outside the root eff records unless asked (#2302). A shell without eff
	// (a test's) doesn't check.
	eff      *manifest.Manifest
	mixed    mixedRoots
	uploadID string
	s3URL    string
	cwd      string // current virtual directory ("" = root)
	in       *bufio.Scanner
	out      io.Writer
	// ended is set when SIGINT or SIGTERM reached a get, which ends the
	// shell once the get returns (#2661), and endErr is what the shell's
	// run then returns: the get's outcome, as restore's would be.
	ended  bool
	endErr error
}

// reportStorage prints the notes storage made since the last command, and
// after a failure, the opt-out when it refused a manifest: the refusal
// itself is among the failure's reasons (#1581).
func (sh *archiveShell) reportStorage(failed bool) {
	if sh.storage == nil {
		return
	}
	notes := sh.storage.Notes()
	for _, n := range notes[min(sh.notesShown, len(notes)):] {
		sh.writef("⚠️  %s\n", n)
	}
	sh.notesShown = len(notes)
	if failed && sh.storage.Err() != nil {
		sh.writef("   💡 %s\n", manifestTrustHint(sh.storage.Err()))
	}
}

// manifestPath returns the path the manifest records for the shell path p.
func (sh *archiveShell) manifestPath(p string) string {
	if orig, ok := sh.paths[p]; ok {
		return orig
	}
	return p
}

// writef writes a formatted string to the shell's output, discarding the error
// (output is always to an in-process writer or stdout where errors are fatal).
func (sh *archiveShell) writef(format string, a ...any) {
	_, _ = fmt.Fprintf(sh.out, format, a...)
}

// row is s, a name or key the manifest records, as the shell's output shows
// it in a row: on one line, escaped, on a terminal (termsafe.LineFor,
// #2879), where a newline it holds would start a row of its own.
func (sh *archiveShell) row(s string) string {
	return termsafe.LineFor(sh.out, s)
}

// writeln writes a line to the shell's output.
func (sh *archiveShell) writeln(s string) {
	_, _ = fmt.Fprintln(sh.out, s)
}

func (sh *archiveShell) prompt() string {
	if sh.cwd == "" {
		return "archive:/> "
	}
	return fmt.Sprintf("archive:/%s> ", sh.cwd)
}

func (sh *archiveShell) run(ctx context.Context) error {
	for {
		_, _ = fmt.Fprint(sh.out, sh.prompt())
		if !sh.in.Scan() {
			sh.writeln("") // newline after Ctrl+D
			return nil
		}
		// #2366: repl.SplitLine drops the white space around a line itself.
		// Trimming it first took an escaped space from its end (`trail.txt\ `).
		line := sh.in.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		if done := sh.dispatch(ctx, line); done {
			return sh.endErr
		}
	}
}

func (sh *archiveShell) dispatch(ctx context.Context, line string) (exit bool) {
	// #2366: split as a shell splits words, so a path can hold a space.
	fields, err := repl.SplitLine(line)
	if err != nil {
		sh.writef("%v\n", err)
		return false
	}
	if len(fields) == 0 {
		return false
	}
	verb := fields[0]
	args := fields[1:]

	switch verb {
	case "exit", "quit":
		sh.writeln("Goodbye.")
		return true
	case "help", "?":
		sh.cmdHelp()
	case "pwd":
		sh.cmdPwd()
	case "ls":
		sh.cmdLs(args)
	case "cd":
		sh.cmdCd(args)
	case "stat":
		sh.cmdStat(args)
	case "cat":
		sh.cmdCat(ctx, args)
		return sh.ended
	case "head":
		sh.cmdHead(ctx, args)
		return sh.ended
	case "find":
		sh.cmdFind(args)
	case "stage":
		sh.cmdStage(args)
	case "get":
		sh.cmdGet(ctx, args)
		return sh.ended
	default:
		sh.writef("unknown command %q — type 'help' for available commands\n", verb)
	}
	return false
}

// ---------------------------------------------------------------------------
// Command implementations
// ---------------------------------------------------------------------------

func (sh *archiveShell) cmdHelp() {
	sh.writeln(`Archive filesystem commands:

  ls [path]         List files and directories
  cd <dir>          Change current directory (supports ..)
  pwd               Print current directory
  cat <file>        Stream file content to stdout
  head <file> [n]   Print first n lines of a file (default: 10)
                    (cat and head take --allow-mixed-roots, as get does)
  stat <file>       Show file metadata
  find <pattern>    Find files by glob (e.g. *.csv, data/*.parquet)
  stage list        List all DVC pipeline stages
  stage <name>      List files in a DVC stage
  get [-f] <file> [dst]  Extract file to local path (default: .; -f replaces an existing file)
                    (--allow-mixed-roots: get a file outside the version's source root)
  help              Show this help
  exit / quit       Exit the shell

Quote a path with a space: cat "my file.txt", cat 'my file.txt' or cat my\ file.txt
(on Windows a backslash is kept as written: get a.txt C:\dest).`)
}

func (sh *archiveShell) cmdPwd() {
	if sh.cwd == "" {
		sh.writeln("/")
	} else {
		sh.writef("/%s\n", sh.cwd)
	}
}

func (sh *archiveShell) cmdLs(args []string) {
	target := sh.cwd
	if len(args) > 0 {
		target = sh.vfs.Resolve(sh.cwd, args[0])
	}

	// Allow ls on a file path — just stat it.
	if fe := sh.vfs.Stat(target); fe != nil {
		sh.printFileEntry(fe.Path, fe)
		return
	}

	entries := sh.vfs.List(target)
	if entries == nil {
		sh.writef("ls: /%s: no such file or directory\n", target)
		return
	}
	if len(entries) == 0 {
		return
	}
	for _, e := range entries {
		if e.IsDir {
			sh.writef("  %s/\n", sh.row(e.Name))
		} else {
			sh.printFileEntry(e.Name, e.File)
		}
	}
}

func (sh *archiveShell) cmdCd(args []string) {
	if len(args) == 0 {
		sh.cwd = ""
		return
	}
	target := sh.vfs.Resolve(sh.cwd, args[0])
	if !sh.vfs.IsDir(target) {
		if sh.vfs.Stat(target) != nil {
			sh.writef("cd: %s: not a directory\n", args[0])
		} else {
			sh.writef("cd: %s: no such file or directory\n", args[0])
		}
		return
	}
	sh.cwd = target
}

func (sh *archiveShell) cmdStat(args []string) {
	if len(args) == 0 {
		sh.writeln("usage: stat <file>")
		return
	}
	p := sh.vfs.Resolve(sh.cwd, args[0])
	fe := sh.vfs.Stat(p)
	if fe == nil {
		if sh.vfs.IsDir(p) {
			sh.writef("stat: %s: is a directory\n", args[0])
		} else {
			sh.writef("stat: %s: no such file\n", args[0])
		}
		return
	}
	sh.writef("  Path:      %s\n", sh.row(fe.Path))
	sh.writef("  Size:      %s\n", humanize.Bytes(uint64(fe.Size)))
	if !fe.ModTime.IsZero() {
		sh.writef("  Modified:  %s\n", fe.ModTime.Format(time.DateTime))
	}
	if fe.ContentHash != "" {
		sh.writef("  Hash:      %s\n", fe.ContentHash)
	}
	sh.writef("  Chunk:     %s\n", sh.row(fe.S3Key))
	if fe.DVCMetadata != nil && fe.DVCMetadata.Stage != "" {
		sh.writef("  DVC stage: %s\n", sh.row(fe.DVCMetadata.Stage))
	}
	m := sh.vfs.Manifest()
	if m.GitMetadata != nil && m.GitMetadata.Commit != "" {
		sh.writef("  Commit:    %s\n", m.GitMetadata.Commit)
	}
}

func (sh *archiveShell) cmdCat(ctx context.Context, args []string) {
	allowMixed, args := mixedRootsArg(args)
	if len(args) == 0 {
		sh.writeln("usage: cat [--allow-mixed-roots] <file>")
		return
	}
	p := sh.vfs.Resolve(sh.cwd, args[0])
	if sh.vfs.Stat(p) == nil {
		sh.writef("cat: %s: no such file\n", args[0])
		return
	}
	if sh.refuseOutsideRoot("cat", "read", p, allowMixed) {
		return
	}
	// #2815: sh.out is terminal-safe on a terminal, so a file anyone who may
	// store objects under the prefix planted can't clear the screen, set the
	// clipboard or draw a prompt; its control characters show as escapes.
	// Piped, sh.out is stdout itself, and cat writes the file's bytes.
	sh.streamFile(ctx, "cat", p, func(r io.Reader) error {
		_, err := io.Copy(sh.out, r)
		return err
	})
}

func (sh *archiveShell) cmdHead(ctx context.Context, args []string) {
	allowMixed, args := mixedRootsArg(args)
	if len(args) == 0 {
		sh.writeln("usage: head [--allow-mixed-roots] <file> [n]")
		return
	}
	n := 10
	if len(args) > 1 {
		if v, err := strconv.Atoi(args[1]); err == nil && v > 0 {
			n = v
		}
	}
	p := sh.vfs.Resolve(sh.cwd, args[0])
	if sh.vfs.Stat(p) == nil {
		sh.writef("head: %s: no such file\n", args[0])
		return
	}
	if sh.refuseOutsideRoot("head", "read", p, allowMixed) {
		return
	}
	// #2815: as cat's, escaped on a terminal and the file's lines piped.
	// #2878: read in pieces of the reader's buffer, so a line of any length
	// is shown, holding no more than the buffer: a bufio.Scanner refuses a
	// line over 64 KiB. As the Scanner did, a CR before the newline is
	// dropped, and a last line without a newline is ended with one.
	sh.streamFile(ctx, "head", p, func(r io.Reader) error {
		br := bufio.NewReader(r)
		open := false // a line is written in part: the file may end in it
		for i := 0; i < n; {
			piece, more, err := br.ReadLine()
			switch {
			case errors.Is(err, io.EOF) && open:
				_, err = io.WriteString(sh.out, "\n")
				return err
			case errors.Is(err, io.EOF):
				return nil
			case err != nil:
				return err
			}
			if _, err := sh.out.Write(piece); err != nil {
				return err
			}
			open = more
			if !more {
				if _, err := io.WriteString(sh.out, "\n"); err != nil {
					return err
				}
				i++
			}
		}
		return nil
	})
}

func (sh *archiveShell) cmdFind(args []string) {
	if len(args) == 0 {
		sh.writeln("usage: find <pattern>")
		return
	}
	results := sh.vfs.FindGlob(args[0])
	if len(results) == 0 {
		sh.writef("find: no files matching %q\n", args[0])
		return
	}
	for _, fe := range results {
		sh.printFileEntry(fe.Path, fe)
	}
}

func (sh *archiveShell) cmdStage(args []string) {
	if len(args) == 0 || args[0] == "list" {
		stages := sh.vfs.Stages()
		if len(stages) == 0 {
			sh.writeln("  (no DVC stage metadata in this archive)")
			return
		}
		// Sort stage names for consistent output.
		names := make([]string, 0, len(stages))
		for n := range stages {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			sh.writef("  %-24s  %d file(s)\n", sh.row(n), stages[n])
		}
		return
	}
	// List files for named stage.
	files := sh.vfs.FilesForStage(args[0])
	if len(files) == 0 {
		sh.writef("stage: %q: no files found\n", args[0])
		return
	}
	for _, fe := range files {
		sh.printFileEntry(fe.Path, fe)
	}
}

func (sh *archiveShell) cmdGet(ctx context.Context, args []string) {
	// #915: an existing local file is kept unless asked otherwise (the default
	// destination is ".", so a get used to replace a same-named local file).
	policy := manifest.ExistingRefuse
	allowMixed := false
	var rest []string
	for _, a := range args {
		switch a {
		case "-f", "--overwrite":
			policy = manifest.ExistingOverwrite
		case "--skip-existing":
			policy = manifest.ExistingSkip
		case "--allow-mixed-roots": // #2302
			allowMixed = true
		default:
			rest = append(rest, a)
		}
	}
	args = rest
	if len(args) == 0 {
		sh.writeln("usage: get [--overwrite|-f|--skip-existing] [--allow-mixed-roots] <file> [dest]")
		return
	}
	sh.se.SetExisting(policy)
	defer sh.se.SetExisting(manifest.ExistingRefuse)
	p := sh.vfs.Resolve(sh.cwd, args[0])
	if sh.vfs.Stat(p) == nil {
		sh.writef("get: %s: no such file\n", args[0])
		return
	}
	dest := "."
	if len(args) > 1 {
		dest = args[1]
	}
	target := sh.manifestPath(p)
	if sh.refuseOutsideRoot("get", "get", p, allowMixed) {
		return
	}
	// #2689 review round 2: as restore refuses it, before it reads anything.
	if err := sh.se.CompactedRootErr([]string{target}); err != nil {
		sh.writef("get: restore refused: %v\n", err)
		return
	}
	// #2661: SIGINT and SIGTERM stop the get, as they stop restore (#2619),
	// which removes the temporary file of the file it was writing. A Ctrl-C
	// killed the shell as it wrote it, and left that file at dest. The shell
	// ends once the get returns, exiting as restore would: 130 or 143 when
	// the signal stopped it.
	gctx, signals := catchReadSignalsFrom(ctx, "get", "restored")
	const again = "open the shell again and run the same get"
	signals.finishBy(dest, again, again)
	stats, err := sh.se.BatchRestore(gctx, []string{target}, dest)
	signals.read(stats)
	failed := sh.reportGet(args[0], p, dest, stats, err)
	if out := signals.outcome(sh.out, failed); signals.caught() != nil {
		sh.ended, sh.endErr = true, out
	}
}

// reportGet says what a get of the file the shell names name, at shell path
// p, to dest did: stats, or err, BatchRestore's. It returns the get's
// failure, nil when it restored or kept the file: the read's outcome error
// (readOutcome) when the file failed, which a signal that stopped the read
// replaces (readSignals.interrupts).
func (sh *archiveShell) reportGet(name, p, dest string, stats *manifest.RestoreStats, err error) error {
	if err != nil {
		sh.writef("get: restore failed: %v\n", err)
		return fmt.Errorf("get: restore failed: %w", err)
	}
	// #983: a file that failed to restore used to print nothing at all.
	switch {
	case stats.Failed > 0:
		sh.writef("get: %s: failed to restore: %s\n", name, failureReasons(stats))
	case stats.Skipped > 0:
		sh.writef("get: %s: kept the existing local file (get -f replaces it)\n", name)
	case stats.Restored > 0:
		local := filepath.Join(dest, filepath.FromSlash(p))
		sh.writef("✅ Restored → %s\n", local)
	}
	sh.reportStorage(stats.Failed > 0)
	if stats.Failed > 0 {
		return &readOutcome{fmt.Errorf("get: %s: failed to restore: %s", name, failureReasons(stats))}
	}
	return nil
}

// refuseOutsideRoot reports, after saying why, that cmdName refuses the shell
// path p: a file outside the version's source root, a copy a newer version
// may have replaced, which download refuses (#1713 review), unless
// allowMixed. get refuses it since #2302; cat and head, which write nothing
// but show the copy as the file, since #2366. verb is what the hint says the
// command does with it.
func (sh *archiveShell) refuseOutsideRoot(cmdName, verb, p string, allowMixed bool) bool {
	if sh.eff == nil || allowMixed {
		return false
	}
	// #2411 review: get restores the file, and cat and head only read it, so
	// their refusal says "read", and not where the file would be placed.
	refused, writes := "read", cmdName == "get"
	if writes {
		refused = "restore"
	}
	err := outsideRootRefusal(sh.se, sh.eff, sh.mixed, sh.uploadID, []string{sh.manifestPath(p)}, refused, "the files asked for", writes,
		func(root string) string {
			return fmt.Sprintf("run %s --allow-mixed-roots to %s it anyway, or %s only files under %s", cmdName, verb, verb, root)
		})
	if err == nil {
		return false
	}
	sh.writef("%s: %v\n", cmdName, err)
	return true
}

// mixedRootsArg takes --allow-mixed-roots out of cat's or head's args.
func mixedRootsArg(args []string) (bool, []string) {
	allow := false
	rest := make([]string, 0, len(args))
	for _, a := range args {
		if a == "--allow-mixed-roots" {
			allow = true
			continue
		}
		rest = append(rest, a)
	}
	return allow, rest
}

// failureReasons joins a restore's recorded failure reasons for one line.
func failureReasons(stats *manifest.RestoreStats) string {
	if len(stats.Errors) == 0 {
		return "no reason was recorded"
	}
	return strings.Join(stats.Errors, "; ")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// streamFile extracts p to a temp directory, opens it, calls fn with a
// reader of it, then cleans up.
//
// #2661: SIGINT and SIGTERM stop a cat or a head as they stop a get: the
// read stops, or fn's, the temporary directory is removed, and the shell
// ends there, exiting 130 or 143. A Ctrl-C killed the shell, and left the
// directory, cargoship-cat-* or cargoship-head-*, in the system's temporary
// directory, with the file whole or part-written in it.
func (sh *archiveShell) streamFile(ctx context.Context, cmdName, p string, fn func(io.Reader) error) {
	// #2689 review round 2: as restore refuses it, before it reads anything.
	if err := sh.se.CompactedRootErr([]string{sh.manifestPath(p)}); err != nil {
		sh.writef("%s: restore refused: %v\n", cmdName, err)
		return
	}
	sctx, signals := catchReadSignalsFrom(ctx, cmdName, "read")
	signals.scratch("open the shell again and run the same " + cmdName)
	// failed is the outcome a caught signal reports. unsaid is fn's error,
	// which nothing has printed: #2878, a cat or a head whose read or write
	// failed with no signal said nothing.
	var failed, unsaid error
	defer func() {
		if out := signals.outcome(sh.out, failed); signals.caught() != nil {
			sh.ended, sh.endErr = true, out
		} else if unsaid != nil {
			sh.writef("%v\n", unsaid)
		}
	}()

	tmpDir, err := os.MkdirTemp("", "cargoship-"+cmdName+"-*")
	if err != nil {
		sh.writef("%s: failed to create temp dir: %v\n", cmdName, err)
		failed = fmt.Errorf("%s: failed to create temp dir: %w", cmdName, err)
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	stats, err := sh.se.BatchRestore(sctx, []string{sh.manifestPath(p)}, tmpDir)
	signals.read(stats)
	if err != nil {
		sh.writef("%s: restore failed: %v\n", cmdName, err)
		failed = fmt.Errorf("%s: restore failed: %w", cmdName, err)
		return
	}
	if stats.Failed > 0 {
		sh.writef("%s: %s: failed to restore: %s\n", cmdName, p, failureReasons(stats))
		sh.reportStorage(true)
		failed = &readOutcome{fmt.Errorf("%s: %s: failed to restore: %s", cmdName, p, failureReasons(stats))}
		return
	}
	sh.reportStorage(false)
	f, err := os.Open(filepath.Join(tmpDir, filepath.FromSlash(p)))
	if err != nil {
		sh.writef("%s: open failed: %v\n", cmdName, err)
		failed = fmt.Errorf("%s: open failed: %w", cmdName, err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := fn(&untilDone{ctx: sctx, r: f}); err != nil {
		failed = fmt.Errorf("%s: %s: %w", cmdName, p, err)
		unsaid = failed
	}
}

// untilDone reads r until ctx is done, and then fails with ctx's error: a
// cat or a head of a large file stops at the signal (#2661).
type untilDone struct {
	ctx context.Context
	r   io.Reader
}

// Read implements io.Reader.
func (u *untilDone) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.r.Read(p)
}

// printFileEntry prints a formatted line for a file entry.
func (sh *archiveShell) printFileEntry(displayName string, fe *manifest.FileEntry) {
	size := humanize.Bytes(uint64(fe.Size))
	var meta []string
	if fe.DVCMetadata != nil && fe.DVCMetadata.Stage != "" {
		meta = append(meta, "stage:"+sh.row(fe.DVCMetadata.Stage))
	}
	if h := fe.ContentHash; h != "" {
		// #1433: a crafted or damaged manifest can record a hash shorter than
		// the eight characters shown; slicing it panicked the shell.
		if len(h) > 8 {
			h = h[:8] + "…"
		}
		meta = append(meta, "hash:"+h)
	}
	if len(meta) > 0 {
		sh.writef("  %-40s  %10s  [%s]\n", sh.row(displayName), size, strings.Join(meta, "  "))
	} else {
		sh.writef("  %-40s  %10s\n", sh.row(displayName), size)
	}
}
