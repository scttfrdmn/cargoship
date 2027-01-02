/*
Package cmd is the command line utility
*/
package cmd

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"

	"math"

	"github.com/charmbracelet/lipgloss"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/spf13/viper"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/config"
	contextpkg "github.com/scttfrdmn/cargoship/pkg/context"
	"github.com/scttfrdmn/cargoship/pkg/observability/bindguard"
	"github.com/scttfrdmn/cargoship/pkg/profiling"
)

var (
	version = "dev"
	cfgFile string
	// Verbose uses lots more verbosity for output and logging and such
	Verbose bool
	trace   bool

	// Profiling data
	// cpuProfile is --cpu-profile, and profileAlias the root's --profile,
	// which it replaces (#2722): either turns on CPU profiling.
	cpuProfile     bool
	profileAlias   bool
	runtimeProfile bool
	// cpufile is the --cpu-profile CPU profile's file while it is written, and
	// cpufileMu guards it: stopCPUProfile runs after every command's
	// Execute (#2708).
	cpufile   *os.File
	cpufileMu sync.Mutex
	logger    *slog.Logger
)

// profileDeprecation is what the root's deprecated --profile says, after
// "Flag --profile has been deprecated, ", on stderr (#2722).
const profileDeprecation = "use --cpu-profile; for an AWS profile, set AWS_PROFILE or use the command's own --profile"

// awsProfileNote ends the help of each command's AWS --profile, which isn't
// the root's deprecated --profile, CPU profiling (#2722).
const awsProfileNote = " (not CPU profiling, which is --cpu-profile)"

// NewRootCmd represents the base command when called without any subcommands
func NewRootCmd(lo io.Writer) *cobra.Command {
	return NewRootCmdWithVersion(lo, version)
}

// NewTerminalRootCmd is the root command main runs, writing to stdout and
// stderr made terminal-safe (termsafe, https://github.com/scttfrdmn/cargoship/issues/2815):
// a bucket name, key or upload ID a manifest or a listing names, which
// anyone who may store objects under a prefix writes, can't act on the
// terminal. stderr, where the logger, warnings and errors go, is always
// filtered. stdout is filtered only when stdoutTerminal says it is a
// terminal: piped or redirected, its bytes are data (a YAML or JSON
// document, an export), which a filter would alter. So `| cat` to a
// terminal isn't covered. What a command prints itself goes to
// termsafe.Stdout and termsafe.Stderr, never to os.Stdout or os.Stderr
// (scripts/ci/check-raw-output.sh): main has termsafe.Filter them the same
// way, and given os.Stdout and os.Stderr, the root's writers are the very
// writers those return. A terminal-safe writer holds the start of a
// character a write ends partway through, so main calls FlushTerminal at
// the end.
func NewTerminalRootCmd(stdout, stderr io.Writer, stdoutTerminal bool, versionInfo string) *cobra.Command {
	if stdoutTerminal {
		stdout = termsafe.Writer(stdout)
	}
	cmd := NewRootCmdWithVersion(stdout, versionInfo)
	cmd.SetErr(termsafe.Writer(stderr))
	// The root's Long help holds the gradient makeGradientText styles, and
	// help is the CLI's own text, so the root's help is written as it is.
	help := cmd.HelpFunc()
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		if c == cmd {
			out := c.OutOrStdout()
			c.SetOut(termsafe.Raw(out))
			defer c.SetOut(out)
		}
		help(c, args)
	})
	return cmd
}

// FlushTerminal writes what root's terminal-safe writers, and
// termsafe.Stdout's and termsafe.Stderr's, hold of a character the output
// ended partway through, as \xNN (termsafe.Flush). main calls it once the
// command, and the error line it logs, are written.
func FlushTerminal(root *cobra.Command) error {
	return errors.Join(termsafe.Flush(root.OutOrStdout()), termsafe.Flush(root.ErrOrStderr()),
		termsafe.Flush(termsafe.Stdout()), termsafe.Flush(termsafe.Stderr()))
}

// NewRootCmdWithVersion creates the root command with custom version info
func NewRootCmdWithVersion(lo io.Writer, versionInfo string) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "cargoship",
		Short:   "Enterprise data archiving for AWS",
		Version: versionInfo,
		Long: paragraph(fmt.Sprintf(`The %s 🚢 tool ships your data to AWS with intelligence and efficiency. Built for enterprise-scale archiving with cost optimization and observability.`,
			makeGradientText(lipgloss.NewStyle(), "cargoship"),
		)),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseProfileAliasWord(cmd, os.Args[1:]); err != nil { // #3023
				return err
			}
			if err := refuseUnreadableConfig(cmd); err != nil {
				return err
			}
			// #1464: a --context that isn't one was logged and ignored.
			if _, err := newContextManager(cmd); err != nil {
				return err
			}
			if err := refuseIdleObservabilityFlags(cmd); err != nil { // #2316
				return err
			}
			return globalPersistentPreRun(cmd, args) // #2320 review: its errors, not an exit
		},
		PersistentPostRun: globalPersistentPostRun,
		SilenceUsage:      true, // Usage too heavy to print out every time this thing fails
		SilenceErrors:     true, // We have a wrapper using our logger to do this
	}
	// fmt.Fprintf(os.Stderr, "LOGTHING: %+v\n", reflect.TypeOf(lo))
	// cmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.suitcase.yaml)")
	cmd.PersistentFlags().BoolVarP(&Verbose, "verbose", "v", false, "Enable verbose output")
	cmd.PersistentFlags().BoolVarP(&trace, "trace", "t", false, "Enable trace messages in output")
	cmd.PersistentFlags().BoolVar(&cpuProfile, "cpu-profile", false, "Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one")
	// #2722: the root's --profile was CPU profiling, and nine commands have
	// an AWS --profile of their own, which shadows it there. It stays for one
	// release, hidden, as --cpu-profile, and says to use that instead.
	cmd.PersistentFlags().BoolVar(&profileAlias, "profile", false, "Deprecated: use --cpu-profile")
	_ = cmd.PersistentFlags().MarkDeprecated("profile", profileDeprecation)
	cmd.PersistentFlags().BoolVar(&runtimeProfile, "pprof", false, "Enable runtime profiling HTTP endpoint at localhost:6060")
	cmd.PersistentFlags().String("pprof-addr", "localhost:6060", "Address for runtime profiling HTTP endpoint")
	cmd.PersistentFlags().Bool("allow-public-observability", false, "Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network")
	cmd.PersistentFlags().String("memory-limit", "", "Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems")
	cmd.PersistentFlags().String("context", "", "Override execution context (local, repl)")
	cmd.SetVersionTemplate("{{ .Version }}\n")

	// Create stuff
	createCmd := NewCreateCmd()
	cmd.AddCommand(createCmd)

	cmd.AddCommand(
		NewEstimateCmd(),
		NewAnalyzeCmd(), // Issue #170: Analyze existing S3 storage costs
		NewLifecycleCmd(),
		NewMetricsCmd(),
		NewConfigCmd(),
		NewSetupCmd(),
		NewProfileCmd(),
		NewBenchmarkCmd(),
		NewContextCmd(),
		NewShellCmd(),
		NewDashboardCmd(),
		NewUploadCmd(),      // Issue #95: sharded, chunked upload
		NewSyncCmd(),        // Issue #148: Incremental sync command
		NewMigrateCmd(),     // Issue #100: Migrate command for archive conversion
		NewListCmd(),        // Issue #97: List uploaded files from manifest
		NewDownloadCmd(),    // Issue #96: Download with selective extraction
		NewInfoCmd(),        // Issue #98: Info command for upload metadata
		NewVerifyCmd(),      // Issue #99: Verify command for integrity checks
		NewAccessCheckCmd(), // Issue #529: read-only access-control posture report
		NewBalanceCmd(),     // Issue #109: Analyze shard balance and rebalancing
		NewDeleteCmd(),      // Delete specific upload
		NewScuttleCmd(),     // Nuclear option: delete everything
		NewResumeCmd(),      // Issue #119: Resume interrupted uploads with local state
		NewCostCmd(),        // Issue #145: Cost management and budget tracking
		NewBudgetCmd(),      // Issue #147: Budget management and volume quotas
		NewAlertsCmd(),      // Issue #147 Phase 4: Budget alerts and notifications
		NewDatasetCmd(),     // Issue #521: inspect dataset versions (sync history)
		NewGhostshipCmd(),   // Issue #604/#613: fleet mode (writer-isolated agents)
		NewFleetCmd(),       // Issue #615: control-side fleet observability (heartbeats)
		NewRestoreCmd(),     // Issue #189: Hash/DVC-aware selective file restore
		NewBrowseCmd(),      // Issue #190: Interactive TUI file browser
		NewDVCCmd(),         // v0.13.0: DVC pipeline auto-discovery and stage inspection
	)
	// Legacy commands removed: NewWizardCmd, NewAnalyzeCmd, NewSchemaCmd, newTravelAgentCmd
	cmd.AddCommand(NewMDDocsCmd())
	cmd.AddCommand(newManCmd())

	// cmd.SetContext(context.WithValue(context.Background(), inventory.LogWriterKey, lo))
	cmd.SetOut(lo)
	flagNoticesToStderr(cmd) // #1341

	// Mark flag-parse failures as usage errors so main can exit 2 rather than
	// lumping them in with runtime failures.
	attachUsageClassifier(cmd)
	rejectUnknownSubcommands(cmd) // #1461
	reportJSONUsageErrors(cmd)    // #2320: after rejectUnknownSubcommands, which sets Args too

	// #1651: the logger every command installs in its pre-run, installed
	// now too. An error raised before the pre-run, as a flag cobra can't
	// parse, an Args validator's, or an unknown --context, was logged by
	// slog's default handler, in the stdlib log format, and every other
	// error by this one.
	setupLogging(errWriter{cmd})

	return cmd
}

// errWriter writes to cmd's err writer as it is when written to, so the
// logger installed as the root is built writes where a SetErr after that
// points it (#1651).
type errWriter struct{ cmd *cobra.Command }

// Write writes p to the command's err writer (cobra's ErrOrStderr).
func (w errWriter) Write(p []byte) (int, error) { return w.cmd.ErrOrStderr().Write(p) }

func init() {
	cobra.OnInitialize(initConfig)
	// #2708: the CPU profile is stopped however the command ends. It was
	// stopped in the root's PersistentPostRun, which cobra runs only after a
	// RunE that succeeded, so a command that failed left the file empty.
	cobra.OnFinalize(stopCPUProfile)

	// Here you will define your flags and configuration settings.
	// Cobra supports persistent flags, which, if defined here,
	// will be global for your application.
}

// flagNoticesToStderr points the flag set of c and every command under it at
// that command's error output, so pflag's notices ("Flag --x has been
// deprecated") go to stderr (#1341). cobra collects them in a buffer and prints
// it with c.Print, which writes to the root's output, stdout: `upload --json
// --interactive` printed the notice ahead of its JSON object, and a script's
// parse of stdout failed.
func flagNoticesToStderr(c *cobra.Command) {
	c.Flags().SetOutput(errOutput{c})
	for _, sub := range c.Commands() {
		flagNoticesToStderr(sub)
	}
}

// errOutput writes to its command's error output, looked up on each write so a
// later SetErr is honoured.
type errOutput struct{ c *cobra.Command }

// Write writes p to the command's error output.
func (w errOutput) Write(p []byte) (int, error) {
	return w.c.ErrOrStderr().Write(p)
}

// initConfig reads in the config file, if there is one.
//
// #890: the file is resolved by config.ResolveConfigFile (YAML only, the same
// rule the config command applies), so both readers agree on which file is in
// use. A non-YAML .cargoship.* is reported as ignored, and a YAML file that
// exists but can't be read is reported rather than silently skipped.
//
// #1256: no config key is read from the environment. This used to call
// viper.AutomaticEnv(), which set no documented key but let a variable named
// after one (MAGIKA, for the magika: block) shadow the file.
//
// #2709: viper and the settings read the bytes config.LoadConfigFile read
// from the handle whose owner and mode it checked, not the path again.
func initConfig() {
	explicit := cfgFile
	// #2709 review round 4: every reader of the run reads this file, as
	// read now (PinConfigFile).
	cf, warning, err := config.PinConfigFile(explicit)
	if err != nil {
		_, _ = fmt.Fprintln(termsafe.Stderr(), "Warning:", err)
	}
	if warning != "" {
		_, _ = fmt.Fprintln(termsafe.Stderr(), "Warning:", warning)
	}

	if cf == nil {
		return
	}
	if err := cf.ReadInto(viper.GetViper()); err != nil {
		if floor.Refused(err) { // #3166: the refusal names the file itself
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: could not read config file %v\n", err)
			return
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: could not read config file %s: %v\n", cf.Path, err)
		return
	}
	_, _ = fmt.Fprintln(termsafe.Stderr(), "Using config file:", cf.Path)
	// #3171: no run warns of keys that have no effect: a file that sets one
	// is refused (refuseUnreadableConfig), as a file that can't be read is.
}

// #2709 review round 4: the config file initConfig pins is the run's alone.
// cobra runs its finalizers however the command ends, an error included.
func init() { cobra.OnFinalize(config.UnpinConfigFile) }

/*
type runStats struct {
	Start   time.Time
	End     time.Time
	Runtime time.Duration
}
*/

func checkErr(err error, msg string) {
	if msg == "" {
		msg = "Fatal Error"
	}
	if err != nil {
		slog.Error(msg, "error", err)
		os.Exit(2)
	}
}

func newLoggerOpts() log.Options {
	logOpts := log.Options{
		ReportTimestamp: true,
		TimeFormat:      time.Kitchen,
		Prefix:          "cargoship 🚢 ",
		Level:           log.InfoLevel,
		ReportCaller:    trace,
	}
	if Verbose {
		logOpts.Level = log.DebugLevel
	}

	return logOpts
}

func newJSONLoggerOpts() log.Options {
	logOpts := log.Options{
		ReportTimestamp: true,
		Prefix:          "cargoship",
		Level:           log.InfoLevel,
		ReportCaller:    trace,
		Formatter:       log.JSONFormatter,
	}
	if Verbose {
		logOpts.Level = log.DebugLevel
	}

	return logOpts
}

// setupLogging installs a logger over w as slog's default. w is written
// under logWrites (lockedWriter, #2129).
func setupLogging(w io.Writer) {
	if w == nil {
		panic("must set writer")
	}

	logger = slog.New(log.NewWithOptions(lockedWriter{w}, newLoggerOpts()))
	slog.SetDefault(logger)
}

// logWrites serializes the writes of every logger setupLogging installs,
// and of each logger derived from one (#2129). charmbracelet/log's With
// gives the logger it derives its own lock but the writer of the one it
// came from, so two derived loggers, as two cost Managers' are, wrote to
// it at once: harmless to stderr, an *os.File, but a data race on a
// bytes.Buffer, a command's err writer in a test. It is one lock for every
// install, not one each, since the root's logger (errWriter) and a command's
// pre-run's write to one err writer too.
var logWrites sync.Mutex

// lockedWriter is w with each Write made under logWrites (#2129).
type lockedWriter struct{ w io.Writer }

// Write writes p to w, holding logWrites.
func (l lockedWriter) Write(p []byte) (int, error) {
	logWrites.Lock()
	defer logWrites.Unlock()
	return l.w.Write(p)
}

// uint64ToInt64 converts uint64 to int64 safely, checking for overflow
func uint64ToInt64(u uint64) (int64, error) {
	if u > math.MaxInt64 {
		return 0, errors.New("value out of range for int64")
	}
	return int64(u), nil
}

// refuseUnreadableConfig refuses to run cmd when the config file exists but
// can't be read or parsed (#1349). Such a file used to be reported with a
// warning and then ignored, so every key in it was dropped for the run:
// security.require_encryption, storage.kms_key_id and the budget store among
// them, and a typo turned encryption enforcement off. A missing file still
// means defaults.
//
// The config command is let through, since its --validate and --edit are how
// the file gets fixed, and so are help and shell completion. #3171: a file
// that sets a key CargoShip doesn't read is refused too (ParseFileSettings),
// and so is a LOCALSTACK_ENDPOINT it no longer reads.
func refuseUnreadableConfig(cmd *cobra.Command) error {
	top := cmd
	for top.HasParent() && top.Parent().HasParent() {
		top = top.Parent()
	}
	switch top.Name() {
	case "config", "help", "completion", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return nil
	}
	if !top.HasParent() { // the bare root, which prints help
		return nil
	}
	if err := refuseLocalstackEndpoint(); err != nil {
		return err
	}
	if err := config.CheckConfigFile(cfgFile); err != nil {
		if floor.Refused(err) {
			return fmt.Errorf("refusing to run: %w", err) // #3166: exit 1, the format floor's refusal alone
		}
		if errors.Is(err, config.ErrUnreadKeys) { // #3171: the refusal says the way on
			return fmt.Errorf("%w: refusing to run: %w", ErrUsage, err)
		}
		return fmt.Errorf("%w: refusing to run: %w. Every setting in it would be ignored, security.require_encryption "+
			"and the budget store included; fix it ('cargoship config --validate' shows the problem, 'config --edit' opens it) "+
			"or move it aside", ErrUsage, err)
	}
	return nil
}

// refuseProfileAliasWord refuses, as a usage error, a word after the root's
// deprecated --profile on cmd, a command with no AWS --profile of its own
// (#3023). There --profile is --cpu-profile (#2722), a switch, so the word
// became one of cmd's arguments: `download s3://B/P --profile prod`
// downloaded into ./prod with the default credentials, and `create upload
// SRC ... --profile prod` uploaded ./prod as a second source. The word after
// it may still be the command it is given before (`--profile upload SRC
// DST`), a flag, or nothing.
//
// line is the command line cobra parsed: os.Args[1:], as nothing in the CLI
// calls SetArgs (TestProfileAlias_LineIsMains_3023). The parse itself can't
// tell `--profile info X` from `info --profile X`: the command's name is
// taken out of what its flags are parsed from.
func refuseProfileAliasWord(cmd *cobra.Command, line []string) error {
	f := cmd.Flags().Lookup("profile")
	if f == nil || !f.Changed || f.Value.Type() != "bool" { // not given, or the command's AWS --profile
		return nil
	}
	var path []*cobra.Command // the commands the line names, the root's first child first
	for c := cmd; c.HasParent(); c = c.Parent() {
		path = append([]*cobra.Command{c}, path...)
	}
	names := func(c *cobra.Command, w string) bool { return w == c.Name() || c.HasAlias(w) }
	next := 0 // the first command of path the line hasn't named yet
	for i, w := range line {
		switch {
		case w == "--":
			return nil
		case next < len(path) && names(path[next], w):
			next++
			continue
		case w != "--profile" || i+1 == len(line):
			continue
		}
		word := line[i+1]
		if strings.HasPrefix(word, "-") || (next < len(path) && names(path[next], word)) {
			continue
		}
		return fmt.Errorf("%w: %q after --profile: %s has no AWS --profile, so --profile is the deprecated --cpu-profile, "+
			"a switch, and %q would be one of its arguments. If %q is an AWS profile, run the command with "+
			"AWS_PROFILE=%s (or set aws.profile in the config file); for CPU profiling, use --cpu-profile",
			ErrUsage, word, cmd.CommandPath(), word, word, word)
	}
	return nil
}

// refuseLocalstackEndpoint refuses a run with LOCALSTACK_ENDPOINT set and
// AWS_ENDPOINT_URL unset (#3171). CargoShip took LOCALSTACK_ENDPOINT for the
// endpoint then, for backward compatibility, and no longer reads it: ignored,
// it would send every request to AWS rather than to the emulator it names.
func refuseLocalstackEndpoint() error {
	if os.Getenv("LOCALSTACK_ENDPOINT") == "" || os.Getenv("AWS_ENDPOINT_URL") != "" {
		return nil
	}
	return fmt.Errorf("%w: refusing to run: LOCALSTACK_ENDPOINT is set, and CargoShip no longer reads it (#3171), "+
		"so every request would go to AWS rather than to that endpoint: set AWS_ENDPOINT_URL to it instead, "+
		"or unset LOCALSTACK_ENDPOINT", ErrUsage)
}

// refuseIdleObservabilityFlags refuses, as usage errors, the root's
// observability flags that would do nothing on cmd (#2316): --pprof-addr is
// read only with --pprof, and --allow-public-observability only with --pprof
// or, on upload, a --prometheus-addr, so each was accepted and dropped without
// a word. --allow-public-observability=false asks for nothing, so it is let
// through.
func refuseIdleObservabilityFlags(cmd *cobra.Command) error {
	if runtimeProfile {
		return nil
	}
	if err := flagsApplyOnly(cmd, "with --pprof", "pprof-addr"); err != nil {
		return err
	}
	where := "with --pprof"
	if f := cmd.Flags().Lookup("prometheus-addr"); f != nil {
		if f.Value.String() != "" {
			return nil
		}
		where = "with --pprof or --prometheus-addr"
	}
	return flagsApplyOnly(cmd, where, askingFlags(cmd, "allow-public-observability")...)
}

// globalPersistentPreRun sets up what every command runs with: the logger,
// context awareness, --memory-limit, --pprof and --cpu-profile. A flag it can't
// take is a usage error, exit 2, returned (#2320 review): it called checkErr,
// which exited the process itself, so `upload --json` and `sync --json`
// printed no error object (reportJSONUsageErrors) and no deferred cleanup ran.
// --memory-limit is checked before the profiler starts, so a bad one starts
// nothing.
func globalPersistentPreRun(cmd *cobra.Command, _ []string) error {
	// #894: logs, warnings and the top-level error line go to stderr, so they
	// never mix into a command's --json output and `2>/dev/null` hides them.
	// stdout (the root's out writer) carries help, shell completion and each
	// command's results. This used to be cmd.OutOrStderr(), which on the root
	// resolves to stdout.
	//
	// #2708: download, info, list, verify and budget reconcile each have a
	// -v of their own, which shadows the root's, so `cargoship -v info …` set
	// only the command's and never turned on debug logging. Theirs turns it
	// on too, before the logger is installed.
	if f := cmd.Flags().Lookup("verbose"); f != nil && f.Changed && f.Value.Type() == "bool" && f.Value.String() == "true" {
		Verbose = true
	}
	setupLogging(cmd.ErrOrStderr())

	// Initialize context awareness
	initializeContextAwareness(cmd)

	memLimit, err := cmd.Flags().GetString("memory-limit")
	if err != nil {
		return fmt.Errorf("--memory-limit: %w", err)
	}
	var memLimitInt64 int64
	if memLimit != "" {
		memLimitB, merr := humanize.ParseBytes(memLimit)
		if merr != nil {
			return fmt.Errorf("%w: --memory-limit %q isn't a size, such as 4GiB: %w", ErrUsage, memLimit, merr)
		}
		if memLimitInt64, err = uint64ToInt64(memLimitB); err != nil {
			return fmt.Errorf("%w: --memory-limit %s is over the largest limit, %d bytes: %w", ErrUsage, memLimit,
				int64(math.MaxInt64), err)
		}
	}

	// Enable runtime profiling if requested
	if runtimeProfile {
		addr, _ := cmd.Flags().GetString("pprof-addr")
		allowPublic, _ := cmd.Flags().GetBool("allow-public-observability")
		// CSH-SEC-007: refuse to expose the unauthenticated pprof endpoint on a
		// non-loopback interface unless explicitly allowed.
		if err := bindguard.Guard("pprof", addr, allowPublic); err != nil {
			return fmt.Errorf("%w: refusing to start runtime profiler: %w", ErrUsage, err)
		}
		enableRuntimeProfiling(addr)
	}
	if memLimit != "" {
		debug.SetMemoryLimit(memLimitInt64)
		slog.Info("overriding memory handling with limit", "mem-limit", memLimit, "mem-limit-bytes", memLimitInt64)
	}
	if cpuProfile || profileAlias {
		slog.Info("enabling cpu profiling")
		f, err := os.CreateTemp("", "cpuprofile")
		if err != nil {
			return fmt.Errorf("--cpu-profile: create the CPU profile file: %w", err)
		}
		if err = pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("--cpu-profile: start the CPU profile: %w", err)
		}
		cpufileMu.Lock()
		cpufile = f
		cpufileMu.Unlock()
	}
	return nil
}

// stopCPUProfile stops the --cpu-profile CPU profile, if one is being written,
// and closes its file (#2708). It runs after every command's Execute, as a
// cobra finalizer, whether the command succeeded or failed.
func stopCPUProfile() {
	cpufileMu.Lock()
	f := cpufile
	cpufile = nil
	cpufileMu.Unlock()
	if f == nil {
		return
	}
	pprof.StopCPUProfile()
	if err := f.Close(); err != nil {
		slog.Warn("error closing cpu profiler", "cpu-profile", f.Name(), "error", err)
	}
	slog.Info("cpu profile created", "cpu-profile", f.Name())
}

func globalPersistentPostRun(_ *cobra.Command, _ []string) {
	stopCPUProfile() // and again after Execute (cobra.OnFinalize), for a command that failed

	// Empty out the outDir so multiple runs can happen
	// outDir = ""
	// cliMeta = nil
	// outDir = ""
	// logFile = ""
	// logF = nil
	// hashes = nil
	// userOverrides = nil
}

func toPTR[V any](v V) *V {
	return &v
}

// initializeContextAwareness sets up context-aware CLI behavior
func initializeContextAwareness(cmd *cobra.Command) {
	logger := slog.Default()

	// #1315: --context applies to this invocation only; it used to switch
	// and save the context, so it stuck for every later command.
	contextManager, err := newContextManager(cmd)
	if err != nil {
		logger.Error("Ignoring --context", "error", err)
		contextManager = contextpkg.NewManager(logger)
	}

	// The context never hides commands (#1298): help and shell completion list
	// every command in every context.

	// Show context info in verbose mode
	if verbose, _ := cmd.Flags().GetBool("verbose"); verbose {
		currentCtx := contextManager.Current()
		logger.Info("Current execution context",
			"context", currentCtx,
			"description", contextpkg.FormatContext(currentCtx))
	}
}

// enableRuntimeProfiling starts the HTTP pprof endpoint
func enableRuntimeProfiling(addr string) {
	_, err := profiling.StartRuntimeProfiler(addr)
	if err != nil {
		slog.Error("failed to start runtime profiler", "error", err)
	}
}
