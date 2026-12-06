package manifest

import "time"

// ntfsTimePrecision is the unit NTFS stores times in. A nanosecond time recorded
// on Linux or macOS comes back truncated to it once the file is on NTFS.
const ntfsTimePrecision = 100 * time.Nanosecond

// exfatTimePrecision is the unit exFAT stores modification times in (#1454): a
// 2 s time plus a 10 ms increment. External drives are commonly exFAT.
const exfatTimePrecision = 10 * time.Millisecond

// fatTimePrecision is the unit FAT stores modification times in. Linux
// truncates a time to it; Windows may round it up (#1643).
const fatTimePrecision = 2 * time.Second

// FileChanged reports whether a local file with the given size and modification
// time differs from its entry in a previous manifest, by the rule sync uses
// (#918): any size difference, or any modification-time difference beyond a
// coarser filesystem's precision (sameModTime, which covers NTFS's 100 ns since
// #1004). It lets other change detectors (upload --incremental, #1002) apply the
// same rule.
func FileChanged(size int64, modTime time.Time, entry FileEntry) bool {
	return size != entry.Size || !sameModTime(modTime, entry.ModTime)
}
