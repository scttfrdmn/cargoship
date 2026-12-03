package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// rootLinks pins each watch path that is a followed symbolic link to the
// directory it resolved to when the writer first backed it up (#1359): watch
// path -> directory. In pull mode it is kept in the writer's baseline
// (fleet.Baseline.RootLinks), so it survives restarts.
type rootLinks map[string]string

// rootLinkHints is what a refusal of a symlinked watch path tells the operator
// to do, which depends on how the agent was started. Each is a format with
// one %s, the directory the link points to now (optIn) or was pinned to
// (repin).
type rootLinkHints struct {
	optIn string
	repin string
}

var (
	// pullRootLinkHints: --config-url, where the signed config and the
	// baseline decide.
	pullRootLinkHints = rootLinkHints{
		optIn: "Set follow_root_symlink: true on this watch path in the signed config (it widens scope, so publish " +
			"that version with allow_scope_expansion: true), or watch %s itself",
		repin: "Point the link back at %s, or publish a config version with allow_scope_expansion: true, which lets " +
			"this writer pin the link afresh",
	}
	// fileRootLinkHints: --config, which has no baseline, so pins last only
	// as long as the process.
	fileRootLinkHints = rootLinkHints{
		optIn: "Set follow_root_symlink: true on this watch path in the config, or watch %s itself",
		repin: "Point the link back at %s, or restart the agent: with a config file (--config) it keeps its pins only " +
			"while it runs",
	}
	// argRootLinkHints: SOURCE_DIR S3_URL, which can't opt in.
	argRootLinkHints = rootLinkHints{
		optIn: "Pass %s itself, or run ghostship from a config whose watch path sets follow_root_symlink: true",
	}
)

// watchRoot returns the directory a ghostship cycle backs up for watch path
// path (#1359), and whether that directory is to be pinned now. pinned is the
// directory the path is already pinned to, "" for none.
//
//   - A path that isn't a symbolic link is backed up as it is, unless it is
//     pinned: a followed link that became a directory is refused like a link
//     that moved. A path that can't be read is left to the scan, which names
//     it (#705).
//   - A link is refused unless follow is set (the config's
//     follow_root_symlink), and the refusal names where it points.
//   - A followed link must resolve to a directory, and to its pinned one once
//     it has a pin. The first time, it is pinned. Only the path itself is
//     followed: the scan still skips each link inside the tree.
func watchRoot(path string, follow bool, pinned string, hints rootLinkHints) (dir string, pin bool, err error) {
	info, lerr := os.Lstat(path)
	if lerr != nil {
		return path, false, nil
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		if follow && pinned != "" {
			return "", false, fmt.Errorf("watch path %s is no longer a symbolic link, but this writer pinned it to %s when "+
				"it first backed it up (#1359), so it refuses to back it up. "+hints.repin, path, pinned, pinned)
		}
		return path, false, nil
	}
	resolved, rerr := filepath.EvalSymlinks(path)
	if !follow {
		to := resolved
		if rerr != nil {
			to = rootLinkTarget(path)
		}
		return "", false, fmt.Errorf("watch path %s is a symbolic link to %s, and ghostship follows a symlinked watch path "+
			"only when its config sets follow_root_symlink: true on it (#1359). "+hints.optIn, path, to, to)
	}
	if rerr != nil {
		return "", false, fmt.Errorf("watch path %s is a symbolic link to %s, which doesn't resolve to a directory: %w",
			path, rootLinkTarget(path), rerr)
	}
	if st, serr := os.Stat(resolved); serr != nil || !st.IsDir() {
		return "", false, fmt.Errorf("watch path %s is a symbolic link to %s, which is not a directory", path, resolved)
	}
	switch pinned {
	case "":
		return resolved, true, nil
	case resolved:
		return resolved, false, nil
	}
	return "", false, fmt.Errorf("watch path %s is a symbolic link to %s, but this writer pinned it to %s when it first "+
		"backed it up (#1359), so it refuses to back up %s. "+hints.repin, path, resolved, pinned, resolved, pinned)
}

// rootLinkTarget is where the symbolic link path points, made absolute
// against the link's directory, for a link that doesn't resolve.
func rootLinkTarget(path string) string {
	t, err := os.Readlink(path)
	if err != nil {
		return path
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(path), t)
	}
	return t
}

// carryRootLinks returns the pins a writer keeps when it adopts next in place
// of the config whose pins are prev (#1359): those of next's watch paths that
// still follow a link. changed reports whether next is another config than
// prev's, not the same bytes again. A changed config that sets
// allow_scope_expansion keeps none, so the writer pins each link afresh: that
// is how an operator lets a writer follow a link that moved.
func carryRootLinks(prev rootLinks, changed bool, next *launch.GhostShipConfig) rootLinks {
	out := rootLinks{}
	if changed && next.AllowScopeExpansion {
		return out
	}
	for _, wp := range next.WatchPaths {
		if dir, ok := prev[wp.Path]; ok && wp.FollowRootSymlink {
			out[wp.Path] = dir
		}
	}
	return out
}
