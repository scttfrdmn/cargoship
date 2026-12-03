package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// SourceRoot is a source directory as the user gave it and as it is read
// (#1359).
//
// upload and sync follow a source path that is a symbolic link to a directory,
// as `find -H` does: only the root is resolved, and links inside the tree are
// still skipped (#1239). Resolved is the directory the walk reads. A manifest
// records it as source_path, and sync matches earlier versions on it, so a
// dataset belongs to the directory, not to the link. Given is recorded as
// source_link when it is a link.
type SourceRoot struct {
	// Given is the source path as the user gave it, made absolute.
	Given string
	// Resolved is the directory the files are read from: Given itself, or the
	// directory Given links to, with every link in its path resolved
	// (filepath.EvalSymlinks).
	Resolved string
}

// IsLink reports whether the source path was a symbolic link.
func (r SourceRoot) IsLink() bool { return r.Given != r.Resolved }

// Link returns the path the source was given as when it was a symbolic link,
// and "" when it was not: what a manifest records as source_link.
func (r SourceRoot) Link() string {
	if !r.IsLink() {
		return ""
	}
	return r.Given
}

// DirectoryRoot is the SourceRoot of a path that is used as it is, without
// resolving it: Given and Resolved are both path, made absolute.
func DirectoryRoot(path string) (SourceRoot, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return SourceRoot{}, fmt.Errorf("resolve source path %s: %w", path, err)
	}
	return SourceRoot{Given: abs, Resolved: abs}, nil
}

// ResolveSourceRoot resolves a source path that is a symbolic link to the
// directory it points to (#1359), with filepath.EvalSymlinks. Only the path
// itself is followed; the scan still skips every link inside the tree.
//
// A path that isn't a symbolic link comes back as it is, made absolute,
// whatever it is or whether it exists: the caller checks it is a directory,
// as before. A link that doesn't resolve, or resolves to something other than
// a directory, is an error that names where it points. It is never treated as
// an empty tree.
func ResolveSourceRoot(path string) (SourceRoot, error) {
	root, err := DirectoryRoot(path)
	if err != nil {
		return SourceRoot{}, err
	}
	info, err := os.Lstat(root.Given)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return root, nil
	}
	resolved, err := filepath.EvalSymlinks(root.Given)
	if err != nil {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: linkTarget(root.Given), Err: err}
	}
	target, err := os.Stat(resolved)
	if err != nil {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: resolved, Err: err}
	}
	if !target.IsDir() {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: resolved, Err: errNotADirectory}
	}
	root.Resolved = resolved
	return root, nil
}

// errNotADirectory is the SourceLinkError of a link to something other than a
// directory.
var errNotADirectory = errors.New("not a directory")

// SourceLinkError reports a source path that is a symbolic link the command
// can't follow: it doesn't resolve, or it doesn't resolve to a directory
// (#1359).
type SourceLinkError struct {
	// Path is the source path, the link.
	Path string
	// Target is where the link points: the resolved path, or for a link that
	// doesn't resolve, the link's own target.
	Target string
	// Err is why it can't be followed.
	Err error
}

func (e *SourceLinkError) Error() string {
	if errors.Is(e.Err, errNotADirectory) {
		return fmt.Sprintf("source path %s is a symbolic link to %s, which is not a directory", e.Path, e.Target)
	}
	return fmt.Sprintf("source path %s is a symbolic link to %s, which doesn't resolve to a directory: %v", e.Path, e.Target, e.Err)
}

// Unwrap returns why the link can't be followed: fs.ErrNotExist for a link
// that doesn't resolve, for example.
func (e *SourceLinkError) Unwrap() error { return e.Err }

// linkTarget is where the symbolic link path points, made absolute against
// the link's directory, or path itself when it can't be read.
func linkTarget(path string) string {
	t, err := os.Readlink(path)
	if err != nil {
		return path
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(path), t)
	}
	return t
}

// RootLinkTarget returns where path points when it is a symbolic link, the
// resolved path when it resolves, and "" when path isn't a link. A scan that
// refuses a symlinked root names it (#1359).
func RootLinkTarget(path string) string {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return linkTarget(path)
}
