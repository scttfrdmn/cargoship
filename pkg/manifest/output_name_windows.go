//go:build windows

package manifest

import (
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SupersededDifference is how an older version's name and a newer one can
// differ and still be one file on a destination: the reason ErrSupersededNames
// and the restore summary give (#1043). On Windows a name's trailing dots and
// spaces are dropped too (#1621 item 1).
const SupersededDifference = "case, Unicode normalization, or trailing dots and spaces"

// rootName is the path the destination's os.Root opens for out, a path
// under destDir (#1621 item 1). os.Root cleans each path it opens with
// GetFullPathName, behind the prefix \\?\?\ (os.rootCleanPath), and so does
// rootName. That drops a name's trailing dots and spaces, so report.txt and
// report.txt., two files on a Linux or macOS source, are one file here, and
// d./f.txt is d/f.txt. A path rootName can't clean as os.Root does is out.
func rootName(destDir, out string) string {
	rel, err := filepath.Rel(destDir, out)
	if err != nil || strings.ContainsRune(rel, '?') {
		return out
	}
	const prefix = `\\?\?\`
	cleaned, err := syscall.FullPath(prefix + rel)
	if err != nil {
		return out
	}
	name, ok := strings.CutPrefix(cleaned, prefix)
	if !ok || name == "" {
		return out
	}
	return filepath.Join(destDir, name)
}

// procLCMapStringEx is kernel32's LCMapStringEx, which upcase asks.
var procLCMapStringEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("LCMapStringEx")

// lcmapUppercase is LCMapStringEx's LCMAP_UPPERCASE: without
// LCMAP_LINGUISTIC_CASING, by "file system rules" (winnls.h).
const lcmapUppercase = 0x00000200

// upcase is name as a destination that ignores case but not Unicode
// normalization compares it (upcases, #2192): on Windows, an NTFS, ReFS or
// exFAT volume. NTFS upcases each UTF-16 code unit of a name by its volume's
// $UpCase table, which format copies from the system's table, so it is that
// table, which LCMapStringEx upcases by for LOCALE_NAME_INVARIANT without
// LCMAP_LINGUISTIC_CASING ("file system rules", Microsoft's LCMapStringEx
// reference). It isn't Unicode's mapping. The table, unchanged since Windows
// 8.1 (dfir.ru, "Playing with case-insensitive file names", 2021), leaves
// letters as they are that Unicode upcases (212 in the BMP, per that
// source), and Windows 7 stopped upcasing ς (ntfs-3g's
// ntfs_upcase_table_build). A volume formatted by Vista or earlier keeps its
// older table, which this doesn't know. Where the system can't be asked,
// it is Unicode's simple uppercase mapping (simpleUpcase).
//
// Measured on windows-latest's NTFS (#2192): ſ and s, ς and σ, µ and μ, ı
// and I, İ and i, the Kelvin sign and k, ẞ and ß, ǅ and ǆ, and 𐐨 and 𐐀 are
// two names; é and É, ᾳ and ᾼ, and ⓐ and Ⓐ are one. LCMapStringEx gave
// the same answer for every pair but the last, a pair outside the BMP.
// TestOutputKey_FoldsAsTheDestinationDoes measures foldPairs on the volume
// the test runs on, and TestCheckOutputCollisions_UpcasesAsNTFS pins them.
func upcase(name string) string {
	src, err := windows.UTF16FromString(name)
	if err != nil || len(src) < 2 || procLCMapStringEx.Find() != nil {
		return simpleUpcase(name)
	}
	invariant := []uint16{0} // LOCALE_NAME_INVARIANT, ""
	dst := make([]uint16, len(src))
	n, _, _ := procLCMapStringEx.Call(uintptr(unsafe.Pointer(&invariant[0])), lcmapUppercase,
		uintptr(unsafe.Pointer(&src[0])), uintptr(len(src)), uintptr(unsafe.Pointer(&dst[0])), uintptr(len(dst)), 0, 0, 0)
	if n != uintptr(len(src)) {
		return simpleUpcase(name)
	}
	// NTFS maps each code unit by its table, which maps no surrogate, so a
	// character outside the BMP keeps its case there, though LCMapStringEx
	// upcases it (𐐨 to 𐐀): two names on windows-latest's NTFS.
	for i, u := range src {
		if utf16.IsSurrogate(rune(u)) {
			dst[i] = u
		}
	}
	return windows.UTF16ToString(dst)
}

// unwritableName is why Windows can't create out, the path under destDir a
// restore writes entryPath at, or nil (#2072). Such a file failed partway,
// with an error that didn't say why. A directory whose name ends in a space
// was made without it, and the open of the file's temporary name under it,
// which kept it, wasn't found; a device name (CON, and on Windows before 11
// aux.c) or a colon failed with os.Root's "path escapes from parent". Each
// is refused now before anything is written for it, with the rule it breaks
// and a way to restore it, which offers --flatten when flatten is set
// (windowsUnwritable).
//
// #2092 review, L3: the rules are pure functions of a name (windowsCharRule,
// windowsDeviceName, windowsDirTrailRule), tested on every OS. What this
// Windows says, by filepath.IsLocal and rootName, is asked after them, for a
// rule that depends on its version: a device name with an extension.
func unwritableName(destDir, out, entryPath string, flatten bool) error {
	rel, err := filepath.Rel(destDir, out)
	if err != nil {
		return nil
	}
	names := strings.Split(rel, `\`)
	for i, name := range names {
		dir := i < len(names)-1
		if rule := windowsCharRule(name); rule != "" {
			return windowsUnwritable(entryPath, name, rule, dir, flatten)
		}
		// A device name, by its rule, or as os.Root and this Windows read one.
		if always, _ := windowsDeviceName(name); always || !filepath.IsLocal(name) {
			return windowsUnwritable(entryPath, name, windowsDeviceRule, dir, flatten)
		}
		if rule := windowsDirTrailRule(name); dir && rule != "" {
			return windowsUnwritable(entryPath, name, rule, true, flatten)
		}
	}
	// A directory os.Root names one way when it makes it, at the end of a
	// path, and another when it opens a path under it (rootName).
	whole := rootName(destDir, out)
	for i := 1; i < len(names); i++ {
		made := rootName(destDir, filepath.Join(append([]string{destDir}, names[:i]...)...))
		if !strings.HasPrefix(whole, made+`\`) {
			return windowsUnwritable(entryPath, names[i-1], windowsDirRule, true, flatten)
		}
	}
	return nil
}

// windowsDirRule is the clause windowsUnwritable gives a directory name
// Windows opens otherwise than it makes it, for a reason windowsDirTrailRule
// doesn't know.
const windowsDirRule = "is one Windows names one way when it makes the directory and another when it opens a " +
	"file under it"

// backslashUnwritable is the refusal of entryPath, a path a Linux or macOS
// source recorded, when a name a restore writes it under (the last restored
// of its names) holds a backslash, or nil (#2092 review, L1). Windows reads
// a backslash as a separator, so a\b.txt was restored as a/b.txt, and
// merged with an a/b.txt the source also held.
func backslashUnwritable(entryPath string, restored int, flatten bool) error {
	if name, dir := backslashName(entryPath, restored); name != "" {
		return windowsUnwritable(entryPath, name, windowsCharRule(name), dir, flatten)
	}
	return nil
}
