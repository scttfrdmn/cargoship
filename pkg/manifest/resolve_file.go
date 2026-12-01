package manifest

// ResolveFile returns the manifest entry a user-given path names, by the rule
// `restore --file` uses: the recorded path, else a unique path suffix
// ("data/train.csv" for "/home/me/proj/data/train.csv"), else a unique file
// name. A suffix or name that matches more than one file is an error naming
// the candidates (#921). A path that matches nothing returns nil and no error.
//
// It is the resolver BatchRestore applies to its targets, exported so a
// command that selects files before restoring them (download --files, #1250)
// matches exactly as restore does instead of keeping its own rule.
func (se *SelectiveExtractor) ResolveFile(target string) (*FileEntry, error) {
	return se.resolveEntryErr(target)
}
