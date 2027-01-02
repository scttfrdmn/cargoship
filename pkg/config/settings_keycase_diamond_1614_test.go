package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestReadFileSettings_DiamondMergesAreLinear pins the #1769 review's
// bound on the key-case fold: 40 levels of l(i): {<<: [*l(i-1), *l(i-1)]}
// merge 2^40 copies of l0's keys into aws. foldKeyCase records each
// spelling once however many merges bring it, and stops at 10,000 merged
// spellings, so the read is quick. Without both it ran for more than 20 s.
// #3171 review: the levels are under names nothing reads, so the file is
// refused for them, once the fold and the walk are done, as quickly.
func TestReadFileSettings_DiamondMergesAreLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString("x-l0: &l0\n  Region: us-west-2\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "x-l%d: &l%d\n  <<: [*l%d, *l%d]\n", i, i, i-1, i-1)
	}
	b.WriteString("aws:\n  <<: *l40\n")

	r := readSettingsBounded(t, writeSettingsFile(t, b.String()), time.Second)
	t.Logf("40 levels of diamonds: the child took %v of CPU, and the read %v", r.CPU, r.Took)
	if !strings.Contains(r.Err, "x-l0.region (line 2)") || !strings.Contains(r.Err, "are not keys CargoShip reads") {
		t.Errorf("ReadFileSettings: err %q, want the levels' keys refused", r.Err)
	}
}

// TestReadFileSettings_LinearMergeChainIsBounded pins the cap on its own
// (#1792): the diamond above stays quick with either the once-per-spelling
// rule or the 10,000-spelling cap, but a chain where each level merges the
// one before and adds a key brings every key of every level below, so only
// the cap keeps its walk from growing with the square of the levels. At
// 20,000 levels the child that reads it takes 0.6-0.9 s of CPU with -race,
// which CI runs, loaded or not, and over 20 s without the cap, so the bound
// is 3 s of CPU. (A bound on wall time failed on a loaded machine: #1799.)
func TestReadFileSettings_LinearMergeChainIsBounded(t *testing.T) {
	const levels = 20000
	var b strings.Builder
	b.WriteString("x-l0: &l0\n  Region: us-west-2\n")
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, "x-l%d: &l%d\n  <<: *l%d\n  k%d: v\n", i, i, i-1, i)
	}
	fmt.Fprintf(&b, "aws:\n  <<: *l%d\n", levels)

	r := readSettingsBounded(t, writeSettingsFile(t, b.String()), 3*time.Second)
	t.Logf("a %d-level chain: the child took %v of CPU, and the read %v", levels, r.CPU, r.Took)
	// The read that follows the fold refuses a file of that many keys.
	if !strings.Contains(r.Err, "too many keys") {
		t.Errorf("ReadFileSettings: err %q, want the too-many-keys refusal", r.Err)
	}
}

// boundedRead is what a child read of readSettingsBounded reports, and the
// CPU time the child took.
type boundedRead struct {
	Took   time.Duration
	Region string
	Err    string
	CPU    time.Duration `json:"-"`
}

// boundedReadEnv names the settings file a child of readSettingsBounded reads.
const boundedReadEnv = "CARGOSHIP_TEST_BOUNDED_READ"

// boundedReadMark starts the line a child prints its result on.
const boundedReadMark = "bounded-read: "

// readSettingsBounded reads the settings file at p with ReadFileSettings in a
// child process of this test binary, and fails t when the child takes bound
// or more of CPU time. A child still running after 10 times bound is killed
// (#1792): the read was a goroutine, which nothing can stop, so a failing
// run left it spinning through the package's later tests. The bound is on
// CPU, not wall, time (#1799): with five test binaries running for every
// core, a child that took 0.85 s of CPU took 4 s on the clock.
func readSettingsBounded(t *testing.T, p string, bound time.Duration) boundedRead {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*bound)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReadFileSettings_BoundedReadChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), boundedReadEnv+"="+p)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("ReadFileSettings is still running after %v, want under %v of CPU; the child was killed", 10*bound, bound)
	}
	if err != nil {
		t.Fatalf("the child read failed: %v\n%s", err, out)
	}
	cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	var r boundedRead
	for _, line := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(line, boundedReadMark); ok {
			if err := json.Unmarshal([]byte(rest), &r); err != nil {
				t.Fatalf("the child's result %q: %v", rest, err)
			}
			r.CPU = cpu
			if cpu >= bound {
				t.Fatalf("the child that ran ReadFileSettings took %v of CPU, want under %v (the read took %v; err %q)",
					cpu, bound, r.Took, r.Err)
			}
			return r
		}
	}
	t.Fatalf("the child printed no result:\n%s", out)
	return r
}

// TestReadFileSettings_BoundedReadChild is the child of readSettingsBounded:
// it reads the file boundedReadEnv names, and prints how long that took and
// what it read. Without boundedReadEnv it is skipped.
func TestReadFileSettings_BoundedReadChild(t *testing.T) {
	p := os.Getenv(boundedReadEnv)
	if p == "" {
		t.Skip("runs only as the child of readSettingsBounded")
	}
	start := time.Now()
	s, err := ReadFileSettings(p)
	r := boundedRead{Took: time.Since(start)}
	if err != nil {
		r.Err = err.Error()
	} else {
		r.Region = s.Region
	}
	b, merr := json.Marshal(r)
	if merr != nil {
		t.Fatal(merr)
	}
	fmt.Println(boundedReadMark + string(b))
}
