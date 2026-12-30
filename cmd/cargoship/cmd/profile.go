package cmd

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	runtimetrace "runtime/trace"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// profileCollectOptions are the flags of `profile collect`. Each profile
// subcommand owns its flag variables (#1318): `collect --output-dir` and `list
// --dir` were bound to one package-level variable, the #1297 shape.
type profileCollectOptions struct {
	outputDir string
	duration  int
	memory    bool
	cpu       bool
	goroutine bool
	block     bool
	mutex     bool
	trace     bool
	allocs    bool
}

// NewProfileCmd creates a command for performance profiling operations
func NewProfileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Performance profiling and diagnostics tools",
		Long: `Performance profiling and diagnostics tools for CargoShip.

This command provides comprehensive profiling capabilities to help diagnose
performance issues and optimize CargoShip operations.

Available profile types:
  • CPU: CPU usage profiling (--cpu)
  • Memory: Memory allocation profiling (--memory)
  • Goroutine: Goroutine stack traces (--goroutine)
  • Block: Blocking operations profiling (--block)
  • Mutex: Mutex contention profiling (--mutex)
  • Trace: Execution trace for detailed analysis (--trace)
  • Allocs: Memory allocation profiling (--allocs)

Examples:
  # Capture CPU profile for 30 seconds
  cargoship profile collect --cpu --duration 30

  # Capture memory profile
  cargoship profile collect --memory

  # Capture all profiles
  cargoship profile collect --cpu --memory --goroutine --duration 60

  # List available profile files
  cargoship profile list

  # Show current runtime statistics
  cargoship profile stats`,
	}

	cmd.AddCommand(
		newProfileCollectCmd(),
		newProfileListCmd(),
		newProfileStatsCmd(),
	)

	return cmd
}

func newProfileCollectCmd() *cobra.Command {
	var o profileCollectOptions
	cmd := &cobra.Command{
		Use:   "collect",
		Args:  cobra.NoArgs,
		Short: "Collect performance profiles",
		Long: `Collect various performance profiles for analysis.

By default, profiles are saved to a temporary directory. Use --output-dir
to specify a custom location.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// #1651: 0 or less wrote an empty CPU profile or trace. Only
			// those two read it.
			if !o.cpu && !o.trace {
				if err := flagsApplyOnly(cmd, "with --cpu or --trace", "duration"); err != nil {
					return err
				}
			} else if o.duration < 1 {
				return fmt.Errorf("%w: --duration must be 1 or more seconds, got %d", ErrUsage, o.duration)
			}
			return runProfileCollect(&o)
		},
	}

	cmd.Flags().StringVarP(&o.outputDir, "output-dir", "o", "", "Output directory for profile files (default: temp dir)")
	cmd.Flags().IntVarP(&o.duration, "duration", "d", 30, "Seconds to collect a CPU profile (--cpu) or an execution trace (--trace) for, 1 or more")
	cmd.Flags().BoolVar(&o.cpu, "cpu", false, "Collect CPU profile")
	cmd.Flags().BoolVar(&o.memory, "memory", false, "Collect memory profile")
	cmd.Flags().BoolVar(&o.goroutine, "goroutine", false, "Collect goroutine profile")
	cmd.Flags().BoolVar(&o.block, "block", false, "Collect blocking operations profile")
	cmd.Flags().BoolVar(&o.mutex, "mutex", false, "Collect mutex contention profile")
	cmd.Flags().BoolVarP(&o.trace, "trace", "t", false, "Collect execution trace")
	cmd.Flags().BoolVar(&o.allocs, "allocs", false, "Collect allocation profile")

	return cmd
}

func newProfileListCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "list",
		Args:  cobra.NoArgs,
		Short: "List available profile files",
		Long:  `List all profile files in the default profile directory.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProfileList(dir)
		},
	}

	cmd.Flags().StringVarP(&dir, "dir", "d", "", "Directory to list profiles from (default: temp dir)")

	return cmd
}

func newProfileStatsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stats",
		Args:  cobra.NoArgs,
		Short: "Show current runtime statistics",
		Long: `Show current runtime statistics including memory usage,
goroutines, and GC statistics.`,
		RunE: runProfileStats,
	}

	return cmd
}

func runProfileCollect(o *profileCollectOptions) error {
	slog.Info("Starting profile collection")

	// Determine output directory
	outDir := o.outputDir
	if outDir == "" {
		var err error
		outDir, err = os.MkdirTemp("", "cargoship-profile-*")
		if err != nil {
			return fmt.Errorf("failed to create temp directory: %w", err)
		}
	}

	// Ensure directory exists with restricted permissions: profile data is
	// for the owner only (may contain memory layout / performance data).
	if err := os.MkdirAll(outDir, 0700); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	slog.Info("Profile output directory", "path", outDir)

	// #3024: a profile that fails is an error, exit 1, named. Each was
	// logged and the command went on to exit 0, and with all of them failed
	// said "No profile types selected".
	collectors := []struct {
		on      bool
		name    string
		collect func() error
	}{
		{o.cpu, "CPU", func() error { return collectCPUProfile(outDir, o.duration) }},
		{o.memory, "Memory", func() error { return collectMemoryProfile(outDir) }},
		{o.goroutine, "Goroutine", func() error { return collectGoroutineProfile(outDir) }},
		{o.block, "Block", func() error { return collectBlockProfile(outDir) }},
		{o.mutex, "Mutex", func() error { return collectMutexProfile(outDir) }},
		{o.trace, "Trace", func() error { return collectExecutionTrace(outDir, o.duration) }},
		{o.allocs, "Allocs", func() error { return collectAllocProfile(outDir) }},
	}
	var collected, failed []string
	for _, c := range collectors {
		if !c.on {
			continue
		}
		if err := c.collect(); err != nil {
			slog.Error("Failed to collect a profile", "profile", c.name, "error", err)
			failed = append(failed, fmt.Sprintf("%s (%v)", c.name, err))
			continue
		}
		collected = append(collected, c.name)
	}

	if len(collected) == 0 && len(failed) == 0 {
		termsafe.Println("No profile types selected. Use --cpu, --memory, --goroutine, etc.")
		termsafe.Println("Run 'cargoship profile collect --help' for more information.")
		return nil
	}

	if len(collected) > 0 {
		termsafe.Println("\n╔══════════════════════════════════════════════════════════════╗")
		termsafe.Println("║           Profile Collection Complete                       ║")
		termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
		termsafe.Printf("\nCollected profiles: %v\n", collected)
		termsafe.Printf("Output directory: %s\n", outDir)
		termsafe.Println("\nAnalyze with:")
		termsafe.Printf("  go tool pprof %s/<profile-file>\n", outDir)
		termsafe.Printf("  go tool trace %s/<trace-file>\n", outDir)
		termsafe.Println()
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of the %d profiles asked for couldn't be collected: %s", len(failed),
			len(failed)+len(collected), strings.Join(failed, "; "))
	}
	return nil
}

// writeProfile creates filename, for its owner alone, and writes a profile
// into it with write, then closes it. On any error, a failed write or close
// included, it removes the file, so a profile that failed leaves no empty or
// partial file to be taken for one (#3024).
//
// #3024 review: the file is 0600. A profile holds what the process held (a
// heap profile, its allocations' stacks; a trace, its goroutines), and
// os.Create made it 0666 less the umask, 0644 under the usual 022.
func writeProfile(filename string, write func(w io.Writer) error) error {
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	return finishProfile(filename, f, write)
}

// finishProfile writes a profile into f, the file filename it created, with
// write, then closes f; on any error it removes filename.
//
// #3024 review: write goes through a firstErrWriter, and its first write
// error fails the profile. pprof.StopCPUProfile and trace.Stop return
// nothing, and the runtime drops the errors of the writes they make, so a
// CPU profile or trace cut short by a full disk was kept, and the command
// exited 0. Each returns once its last write is made.
func finishProfile(filename string, f io.WriteCloser, write func(w io.Writer) error) (err error) {
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("close %s: %w", filename, cerr)
		}
		if err != nil {
			_ = os.Remove(filename)
		}
	}()
	w := &firstErrWriter{w: f}
	if err := write(w); err != nil {
		return err
	}
	if err := w.Err(); err != nil {
		return fmt.Errorf("write %s: %w", filename, err)
	}
	return nil
}

// firstErrWriter is a writer that keeps the first error a write to w
// returns, and once it has one, writes nothing more and returns it. It is
// safe to use from several goroutines, as the runtime's profile writers do.
type firstErrWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

// Write writes p to w, unless an earlier write failed.
func (e *firstErrWriter) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	e.err = err
	return n, err
}

// Err is the first write error, or nil.
func (e *firstErrWriter) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// cpuProfileWrite is the write of a CPU profile of the next d.
func cpuProfileWrite(d time.Duration) func(w io.Writer) error {
	return func(w io.Writer) error {
		if err := pprof.StartCPUProfile(w); err != nil {
			return fmt.Errorf("failed to start CPU profile: %w", err)
		}
		time.Sleep(d)
		pprof.StopCPUProfile()
		return nil
	}
}

// executionTraceWrite is the write of an execution trace of the next d.
func executionTraceWrite(d time.Duration) func(w io.Writer) error {
	return func(w io.Writer) error {
		if err := runtimetrace.Start(w); err != nil {
			return fmt.Errorf("failed to start trace: %w", err)
		}
		time.Sleep(d)
		runtimetrace.Stop()
		return nil
	}
}

func collectCPUProfile(outDir string, duration int) error {
	filename := filepath.Join(outDir, fmt.Sprintf("cpu-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting CPU profile", "duration", duration, "file", filename)
	termsafe.Printf("Collecting CPU profile for %d seconds...\n", duration)

	if err := writeProfile(filename, cpuProfileWrite(time.Duration(duration)*time.Second)); err != nil {
		return fmt.Errorf("CPU profile: %w", err)
	}

	slog.Info("CPU profile collected", "file", filename)
	termsafe.Printf("✅ CPU profile saved: %s\n", filename)
	return nil
}

func collectMemoryProfile(outDir string) error {
	filename := filepath.Join(outDir, fmt.Sprintf("memory-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting memory profile", "file", filename)
	termsafe.Println("Collecting memory profile...")

	// Force GC to get accurate stats
	runtime.GC()

	if err := writeProfile(filename, pprof.WriteHeapProfile); err != nil {
		return fmt.Errorf("memory profile: %w", err)
	}

	slog.Info("Memory profile collected", "file", filename)
	termsafe.Printf("✅ Memory profile saved: %s\n", filename)
	return nil
}

func collectGoroutineProfile(outDir string) error {
	filename := filepath.Join(outDir, fmt.Sprintf("goroutine-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting goroutine profile", "file", filename)
	termsafe.Println("Collecting goroutine profile...")

	if err := writeProfile(filename, func(w io.Writer) error { return pprof.Lookup("goroutine").WriteTo(w, 0) }); err != nil {
		return fmt.Errorf("goroutine profile: %w", err)
	}

	slog.Info("Goroutine profile collected", "file", filename)
	termsafe.Printf("✅ Goroutine profile saved: %s\n", filename)
	return nil
}

func collectBlockProfile(outDir string) error {
	filename := filepath.Join(outDir, fmt.Sprintf("block-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting block profile", "file", filename)
	termsafe.Println("Collecting block profile...")

	// Enable block profiling
	runtime.SetBlockProfileRate(1)
	defer runtime.SetBlockProfileRate(0)

	if err := writeProfile(filename, func(w io.Writer) error { return pprof.Lookup("block").WriteTo(w, 0) }); err != nil {
		return fmt.Errorf("block profile: %w", err)
	}

	slog.Info("Block profile collected", "file", filename)
	termsafe.Printf("✅ Block profile saved: %s\n", filename)
	return nil
}

func collectMutexProfile(outDir string) error {
	filename := filepath.Join(outDir, fmt.Sprintf("mutex-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting mutex profile", "file", filename)
	termsafe.Println("Collecting mutex profile...")

	// Enable mutex profiling
	runtime.SetMutexProfileFraction(1)
	defer runtime.SetMutexProfileFraction(0)

	if err := writeProfile(filename, func(w io.Writer) error { return pprof.Lookup("mutex").WriteTo(w, 0) }); err != nil {
		return fmt.Errorf("mutex profile: %w", err)
	}

	slog.Info("Mutex profile collected", "file", filename)
	termsafe.Printf("✅ Mutex profile saved: %s\n", filename)
	return nil
}

func collectExecutionTrace(outDir string, duration int) error {
	filename := filepath.Join(outDir, fmt.Sprintf("trace-%s.out", time.Now().Format("20060102-150405")))

	slog.Info("Collecting execution trace", "duration", duration, "file", filename)
	termsafe.Printf("Collecting execution trace for %d seconds...\n", duration)

	if err := writeProfile(filename, executionTraceWrite(time.Duration(duration)*time.Second)); err != nil {
		return fmt.Errorf("execution trace: %w", err)
	}

	slog.Info("Execution trace collected", "file", filename)
	termsafe.Printf("✅ Execution trace saved: %s\n", filename)
	return nil
}

func collectAllocProfile(outDir string) error {
	filename := filepath.Join(outDir, fmt.Sprintf("allocs-%s.prof", time.Now().Format("20060102-150405")))

	slog.Info("Collecting allocation profile", "file", filename)
	termsafe.Println("Collecting allocation profile...")

	// Force GC to get accurate stats
	runtime.GC()

	if err := writeProfile(filename, func(w io.Writer) error { return pprof.Lookup("allocs").WriteTo(w, 0) }); err != nil {
		return fmt.Errorf("allocation profile: %w", err)
	}

	slog.Info("Allocation profile collected", "file", filename)
	termsafe.Printf("✅ Allocation profile saved: %s\n", filename)
	return nil
}

// runProfileList lists the profile files in dir (`profile list --dir`), or in
// the temp dir when dir is empty.
func runProfileList(dir string) error {
	if dir == "" {
		dir = os.TempDir()
	}

	slog.Debug("Listing profile files", "directory", dir)

	// Find profile files
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to read directory: %w", err)
	}

	var profileFiles []os.DirEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			name := entry.Name()
			if filepath.Ext(name) == ".prof" || filepath.Ext(name) == ".out" {
				profileFiles = append(profileFiles, entry)
			}
		}
	}

	if len(profileFiles) == 0 {
		termsafe.Printf("No profile files found in: %s\n", dir)
		return nil
	}

	termsafe.Println("╔══════════════════════════════════════════════════════════════╗")
	termsafe.Println("║                 Available Profile Files                     ║")
	termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
	termsafe.Printf("\nDirectory: %s\n\n", dir)

	for _, entry := range profileFiles {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		termsafe.Printf("  • %s (%s, modified: %s)\n",
			entry.Name(),
			formatSize(info.Size()),
			info.ModTime().Format("2006-01-02 15:04:05"))
	}

	termsafe.Println()
	return nil
}

func runProfileStats(cmd *cobra.Command, args []string) error {
	slog.Debug("Collecting runtime statistics")

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	termsafe.Println("╔══════════════════════════════════════════════════════════════╗")
	termsafe.Println("║              Runtime Statistics                              ║")
	termsafe.Println("╚══════════════════════════════════════════════════════════════╝")
	termsafe.Println()

	// Memory statistics
	termsafe.Println("Memory Statistics:")
	termsafe.Printf("  • Allocated:     %s\n", formatSize(int64(m.Alloc)))
	termsafe.Printf("  • Total Alloc:   %s\n", formatSize(int64(m.TotalAlloc)))
	termsafe.Printf("  • Sys:           %s\n", formatSize(int64(m.Sys)))
	termsafe.Printf("  • Heap Alloc:    %s\n", formatSize(int64(m.HeapAlloc)))
	termsafe.Printf("  • Heap Sys:      %s\n", formatSize(int64(m.HeapSys)))
	termsafe.Printf("  • Heap Idle:     %s\n", formatSize(int64(m.HeapIdle)))
	termsafe.Printf("  • Heap In Use:   %s\n", formatSize(int64(m.HeapInuse)))
	termsafe.Printf("  • Heap Released: %s\n", formatSize(int64(m.HeapReleased)))
	termsafe.Printf("  • Heap Objects:  %d\n", m.HeapObjects)
	termsafe.Println()

	// GC statistics
	termsafe.Println("Garbage Collection:")
	termsafe.Printf("  • Num GC:        %d\n", m.NumGC)
	termsafe.Printf("  • Pause Total:   %v\n", time.Duration(m.PauseTotalNs))
	termsafe.Printf("  • Last Pause:    %v\n", time.Duration(m.PauseNs[(m.NumGC+255)%256]))
	termsafe.Printf("  • GC CPU %%:      %.2f%%\n", m.GCCPUFraction*100)
	termsafe.Println()

	// Goroutine statistics
	termsafe.Println("Goroutines:")
	termsafe.Printf("  • Active:        %d\n", runtime.NumGoroutine())
	termsafe.Printf("  • Threads:       %d\n", runtime.GOMAXPROCS(0))
	termsafe.Println()

	// System statistics
	termsafe.Println("System:")
	termsafe.Printf("  • NumCPU:        %d\n", runtime.NumCPU())
	termsafe.Printf("  • GOMAXPROCS:    %d\n", runtime.GOMAXPROCS(0))
	termsafe.Printf("  • Go Version:    %s\n", runtime.Version())
	termsafe.Printf("  • OS/Arch:       %s/%s\n", runtime.GOOS, runtime.GOARCH)
	termsafe.Println()

	return nil
}

func formatSize(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
	)

	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(GB))
	case bytes >= MB:
		return fmt.Sprintf("%.2f MB", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.2f KB", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}
