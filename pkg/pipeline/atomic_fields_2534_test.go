package pipeline

// sized returns j with its archived size set to n, as the archiver stores it
// (Job.ArchiveSize, an atomic.Int64 since #2534, which a literal can't set).
func sized(j *Job, n int64) *Job {
	j.ArchiveSize.Store(n)
	return j
}
