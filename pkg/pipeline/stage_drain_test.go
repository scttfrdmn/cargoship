package pipeline

import (
	"testing"
	"time"
)

// drainUntilClosed reads output until the stage that writes it closes it,
// which it does once it has done all it will, and returns what it read
// (#2805). The tests slept a fixed 500 ms and stopped the stage, which
// cancelled it: on a loaded runner its walk hadn't finished, so it emitted
// nothing. It fails the test if output isn't closed within a minute.
func drainUntilClosed(t *testing.T, output <-chan *Job) []*Job {
	t.Helper()
	var jobs []*Job
	deadline := time.After(time.Minute)
	for {
		select {
		case job, ok := <-output:
			if !ok {
				return jobs
			}
			jobs = append(jobs, job)
		case <-deadline:
			t.Fatalf("the stage didn't close its output within a minute; %d job(s) read", len(jobs))
			return jobs
		}
	}
}
