package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// SourceRoot is a source directory as the user gave it and as it is read
// (#1359).
//
// upload and sync follow a source path that is a symbolic link to a directory,
// as `find -H` does: only the root is resolved, and links inside the tree are
// still skipped (#1239). Resolved is the directory the walk reads. A manifest
// records it as source_path, and sync matches earlier versions on it, so a
// dataset belongs to the directory, not to the link. Given is recorded as
// source_link when it is a link. On Windows a junction or a volume mount point
// at the source path is such a link too (#2235 item 3, isRootLink).
type SourceRoot struct {
	// Given is the source path as the user gave it, made absolute.
	Given string
	// Resolved is the directory the files are read from: Given itself, or the
	// directory Given links to, with every link in its path resolved
	// (filepath.EvalSymlinks, and on Windows each junction followed).
	Resolved string
}

// IsLink reports whether the source path was a link.
func (r SourceRoot) IsLink() bool { return r.Given != r.Resolved }

// Link returns the path the source was given as when it was a link, and ""
// when it was not: what a manifest records as source_link.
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
// directory it points to (#1359). Only the path itself is followed; the scan
// still skips every link inside the tree.
//
// #2235 item 3: on Windows a junction or a volume mount point there is
// followed too (isRootLink). Since Go 1.23 Lstat gives one ModeIrregular, not
// ModeSymlink, and filepath.EvalSymlinks doesn't follow it, so such a source
// path came back as it was: no source_link was recorded, and the scan, which
// reads the root by Lstat, found a root that isn't a directory. Each link on
// the path is replaced by its target in turn, as ghostship resolves a watch
// path through one (#2205).
//
// A path that isn't a link comes back as it is, made absolute, whatever it is
// or whether it exists: the caller checks it is a directory, as before. A link
// that doesn't resolve, or resolves to something other than a directory, is an
// error that names where it points. It is never treated as an empty tree.
func ResolveSourceRoot(path string) (SourceRoot, error) {
	return resolveSourceRoot(path, osRootLinks)
}

// resolveSourceRoot is ResolveSourceRoot, with the links read by links.
func resolveSourceRoot(path string, links rootLinks) (SourceRoot, error) {
	root, err := DirectoryRoot(path)
	if err != nil {
		return SourceRoot{}, err
	}
	info, err := links.lstat(root.Given)
	if err != nil || !isRootLink(info.Mode()) {
		return root, nil
	}
	mode := info.Mode().Type()
	resolved, err := resolveLinks(root.Given, links)
	if err != nil {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: links.target(root.Given), Mode: mode, Err: err}
	}
	target, err := os.Stat(resolved)
	if err != nil {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: resolved, Mode: mode, Err: err}
	}
	if !target.IsDir() {
		return SourceRoot{}, &SourceLinkError{Path: root.Given, Target: resolved, Mode: mode, Err: errNotADirectory}
	}
	root.Resolved = resolved
	return root, nil
}

// errNotADirectory is the SourceLinkError of a link to something other than a
// directory.
var errNotADirectory = errors.New("not a directory")

// SourceLinkError reports a source path that is a link the command can't
// follow: it doesn't resolve, or it doesn't resolve to a directory (#1359).
type SourceLinkError struct {
	// Path is the source path, the link.
	Path string
	// Target is where the link points: the resolved path, or for a link that
	// doesn't resolve, the link's own target.
	Target string
	// Mode is the link's type bits, as Lstat gives them: ModeSymlink, or on
	// Windows ModeIrregular for a junction or a mount point (#2235 item 3).
	// Zero is taken for a symbolic link.
	Mode fs.FileMode
	// Err is why it can't be followed.
	Err error
}

func (e *SourceLinkError) Error() string {
	kind := "a symbolic link"
	if e.Mode&fs.ModeSymlink == 0 && e.Mode&fs.ModeIrregular != 0 {
		kind = "a junction, mount point or other reparse point"
	}
	if errors.Is(e.Err, errNotADirectory) {
		return fmt.Sprintf("source path %s is %s to %s, which is not a directory", e.Path, kind, e.Target)
	}
	return fmt.Sprintf("source path %s is %s to %s, which doesn't resolve to a directory: %v", e.Path, kind, e.Target, e.Err)
}

// Unwrap returns why the link can't be followed: fs.ErrNotExist for a link
// that doesn't resolve, for example.
func (e *SourceLinkError) Unwrap() error { return e.Err }

// linkTarget is where the link path points, made absolute against the link's
// directory, or path itself when it can't be read.
func linkTarget(path string) string { return osRootLinks.target(path) }

// RootLinkTarget returns where path points when it is a link, a symbolic link
// or on Windows a junction or a mount point (isRootLink): the resolved path
// when it resolves, and "" when path isn't a link. A scan that refuses a
// linked root names it (#1359).
func RootLinkTarget(path string) string {
	info, err := os.Lstat(path)
	if err != nil || !isRootLink(info.Mode()) {
		return ""
	}
	if resolved, err := resolveLinks(path, osRootLinks); err == nil {
		return resolved
	}
	return linkTarget(path)
}

// isRootLink reports whether mode, the type bits Lstat gives a component of a
// source path, is a link the path is followed through (#2235 item 3): a
// symbolic link, or ModeIrregular without ModeDir, which Go's Lstat gives a
// junction or a volume mount point on Windows since Go 1.23. The two have
// one reparse tag, so Lstat can't tell them apart. A OneDrive folder,
// ModeDir with ModeIrregular, is a directory. This is the rule ghostship's
// watch path (#2205) and dvc status (#1829) read links by.
func isRootLink(mode fs.FileMode) bool {
	return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0 && !mode.IsDir()
}

// rootLinks reads the links on a source path: os.Lstat and os.Readlink, which
// reads a junction or a mount point on Windows, but in a test.
type rootLinks struct {
	lstat    func(string) (fs.FileInfo, error)
	readlink func(string) (string, error)
}

// osRootLinks reads links with package os.
var osRootLinks = rootLinks{lstat: os.Lstat, readlink: os.Readlink}

// target is where the link path points, made absolute against the link's
// directory, or path itself when it can't be read.
func (l rootLinks) target(path string) string {
	t, err := l.readlink(path)
	if err != nil {
		return path
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(path), t)
	}
	return t
}

// maxRootLinks is how many links followRootLinks follows on one path before
// it gives up, as filepath.EvalSymlinks does.
const maxRootLinks = 255

// resolveLinks is the path path resolves to through every link on it:
// filepath.EvalSymlinks' result, when no link is left in that. On Windows
// EvalSymlinks follows a symbolic link, but not a junction or a mount point:
// it fails at one in a parent, and leaves one at the end of the path as it is
// (#2205). Then each link is replaced by its target in turn
// (followRootLinks). A path neither resolves gives EvalSymlinks' error.
func resolveLinks(path string, links rootLinks) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil && firstRootLink(resolved, links.lstat).path == "" {
		return resolved, nil
	}
	abs, aerr := filepath.Abs(path)
	if aerr != nil {
		return "", aerr
	}
	followed, ferr := followRootLinks(abs, links)
	switch {
	case ferr == nil:
		return followed, nil
	case err != nil:
		return "", err
	}
	return "", ferr
}

// followRootLinks is p, an absolute path, with the first link on it
// (firstRootLink) replaced by its target, again until no link is left, and
// then given to filepath.EvalSymlinks, which cleans it and, on Windows, gives
// each name its case and the long form of a short (8.3) one. A relative target
// is read from the link's directory, and one rooted on a drive (\data) from
// the link's drive.
func followRootLinks(p string, links rootLinks) (string, error) {
	sep := string(filepath.Separator)
	for range maxRootLinks {
		l := firstRootLink(p, links.lstat)
		if l.path == "" {
			return filepath.EvalSymlinks(p)
		}
		target, err := links.readlink(l.path)
		if err != nil {
			return "", err
		}
		switch {
		case filepath.IsAbs(target):
		case filepath.VolumeName(target) == "" && target != "" && os.IsPathSeparator(target[0]):
			target = filepath.VolumeName(l.path) + target
		default:
			target = filepath.Dir(l.path) + sep + target
		}
		p = target
		if l.rest != "" {
			p += sep + l.rest
		}
	}
	return "", fmt.Errorf("more than %d links on the path", maxRootLinks)
}

// pathLink is the first link on a path (firstRootLink): the component that is
// one, made absolute, and what of the path follows it, as written. Its path
// is "" when there is none.
type pathLink struct {
	path, rest string
}

// firstRootLink is the first component of path, an absolute path, that is a
// link (isRootLink), each component read by lstat, and what follows it. A
// path that isn't absolute, or a component that can't be read, gives none.
func firstRootLink(path string, lstat func(string) (fs.FileInfo, error)) pathLink {
	if !filepath.IsAbs(path) {
		return pathLink{}
	}
	vol := filepath.VolumeName(path)
	cur := vol + string(filepath.Separator)
	// A separator is a byte below utf8.RuneSelf; a rune's low byte isn't one.
	isSep := func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(byte(r)) }
	parts := strings.FieldsFunc(path[len(vol):], isSep)
	for i, part := range parts {
		switch part {
		case ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := lstat(cur)
		if err != nil {
			return pathLink{}
		}
		if isRootLink(info.Mode()) {
			return pathLink{path: cur, rest: strings.Join(parts[i+1:], string(filepath.Separator))}
		}
	}
	return pathLink{}
}
