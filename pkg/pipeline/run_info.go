package pipeline

// UsedDirectUpload reports whether the run stored each file as its own object
// (direct mode) rather than packing files into chunks (#1279).
func (p *Pipeline) UsedDirectUpload() bool {
	return p.directUploader != nil
}

// SkippedEntries returns how many symbolic links and special files (FIFOs,
// sockets, device nodes) the run's scan left out (#1279). Both are zero before
// the run starts.
func (p *Pipeline) SkippedEntries() (symlinks, special int64) {
	if p.scanner == nil {
		return 0, 0
	}
	return p.scanner.SkippedSymlinks(), p.scanner.SkippedNonRegular()
}

// SkippedRestoreTemps returns how many regular files the run's scan left out
// for their names, those of a stopped restore's temporary files, which it
// named (#2660). Zero before the run starts.
func (p *Pipeline) SkippedRestoreTemps() int64 {
	if p.scanner == nil {
		return 0
	}
	return p.scanner.SkippedRestoreTemps()
}
