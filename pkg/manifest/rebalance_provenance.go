package manifest

import "strings"

// IsRebalanceChunkKey reports whether key, as a manifest records it or a
// read re-roots it (RelocateUploadID), names a chunk balance --execute
// wrote (#1940): one whose last segments are
// uploads/<id>/shard-<n>/chunk-rebalance-<m>.tar.zst, or .tar uncompressed,
// n and m decimal. Only balance names a chunk so.
func IsRebalanceChunkKey(key string) bool {
	seg := strings.Split(key, "/")
	if len(seg) < 4 {
		return false
	}
	seg = seg[len(seg)-4:]
	if seg[0] != "uploads" || seg[1] == "" {
		return false
	}
	if n, ok := strings.CutPrefix(seg[2], "shard-"); !ok || !isDecimal(n) {
		return false
	}
	name, ok := strings.CutPrefix(seg[3], rebalancedChunkName)
	if !ok {
		return false
	}
	for _, ext := range []string{".tar.zst", ".tar"} {
		if id, cut := strings.CutSuffix(name, ext); cut {
			return isDecimal(id)
		}
	}
	return false
}

// isDecimal reports whether s is one or more ASCII digits.
func isDecimal(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
