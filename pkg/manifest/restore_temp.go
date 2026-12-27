package manifest

import (
	"encoding/hex"
	"fmt"
	"strings"
)

// restoreTempHexDigits is how many hex digits a restore's temporary file name
// carries between restoreTempPrefix and ".tmp": createAtomic and probeWrite
// draw 12 random bytes and hex-encode them. The Windows short-name probe's
// name carries as many (shortNameProbeName).
const restoreTempHexDigits = 24

// The names of the probes a restore makes in its destination (#2888), each an
// empty file it removes once it has looked: the case probe (caseInsensitive),
// the normalization probe (normalizationInsensitive) and, on Windows, the 8.3
// short-name probe (makesShortNames). A restore stopped between making one
// and removing it leaves it there. The probes name their files by
// caseProbeName, normProbeNames and shortNameProbeName, built from these, so
// IsRestoreTempName knows each name a probe makes.
const (
	// shortNameProbePrefix, restoreTempHexDigits lower-case hex digits and
	// ".tmp" are the short-name probe's name.
	shortNameProbePrefix = restoreTempPrefix + "probe-"
	// caseProbePrefix, probeHexDigits lower-case hex digits and
	// caseProbeSuffix are the case probe's name. The suffix holds an
	// upper-case letter, so that the name in lower case is another name.
	caseProbePrefix = ".cargoship-case-probe-"
	caseProbeSuffix = "-Aa"
	// normProbePrefix, probeHexDigits lower-case hex digits and normProbeNFD
	// are the normalization probe's name: a dash, then e and a combining
	// acute accent (U+0301), the decomposed é. The probe looks it up by its
	// composed form, normProbeNFC, the one character é (U+00E9).
	normProbePrefix = ".cargoship-norm-probe-"
	normProbeNFD    = "-e\u0301"
	normProbeNFC    = "-\u00e9"
	// probeHexDigits is how many hex digits the case and normalization
	// probes' names carry: they draw 6 random bytes.
	probeHexDigits = 12
)

// IsRestoreTempName reports whether name, a base name, is of the exact form a
// restore or download names the temporary file it writes a file to before it
// renames it into place: ".cargoship-restore-", 24 lower-case hex digits,
// ".tmp" (#2660). A restore stopped before it could remove it (killed, say)
// left it, full-size, in its destination, and a later upload or sync of that
// directory backed it up as a source file. The scans leave a
// regular file of this name out, and name it.
//
// #2888: so too the exact forms of the names of the probes a restore makes
// there, which #2660 missed: ".cargoship-restore-probe-", 24 lower-case hex
// digits, ".tmp" (the Windows short-name probe); ".cargoship-case-probe-", 12
// lower-case hex digits, "-Aa"; and ".cargoship-norm-probe-", 12 lower-case
// hex digits, "-" and é. That é is either the decomposed form the probe
// makes the file under (e and U+0301), or the composed one (U+00E9) a file
// system that stores names composed gives back for it.
//
// Nothing broader is left out: a name with another digit count, upper-case
// digits or another suffix is any file's, and is backed up. Renaming a file
// of one of these names backs it up.
func IsRestoreTempName(name string) bool {
	return hexBetween(name, restoreTempPrefix, ".tmp", restoreTempHexDigits) ||
		hexBetween(name, shortNameProbePrefix, ".tmp", restoreTempHexDigits) ||
		hexBetween(name, caseProbePrefix, caseProbeSuffix, probeHexDigits) ||
		hexBetween(name, normProbePrefix, normProbeNFD, probeHexDigits) ||
		hexBetween(name, normProbePrefix, normProbeNFC, probeHexDigits)
}

// hexBetween reports whether name is prefix, then exactly n lower-case hex
// digits, then suffix.
func hexBetween(name, prefix, suffix string, n int) bool {
	digits, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	digits, ok = strings.CutSuffix(digits, suffix)
	if !ok || len(digits) != n {
		return false
	}
	for i := range len(digits) {
		if c := digits[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// shortNameProbeName is the name of the Windows short-name probe whose
// random part is suffix (#2888).
func shortNameProbeName(suffix [restoreTempHexDigits / 2]byte) string {
	return shortNameProbePrefix + hex.EncodeToString(suffix[:]) + ".tmp"
}

// caseProbeName is the name of the case probe whose random part is suffix
// (#2888).
func caseProbeName(suffix [probeHexDigits / 2]byte) string {
	return caseProbePrefix + hex.EncodeToString(suffix[:]) + caseProbeSuffix
}

// normProbeNames are the names of the normalization probe whose random part
// is suffix (#2888): decomposed (nfd), the name the probe makes its file
// under, and composed (nfc), the name it looks the file up by.
func normProbeNames(suffix [probeHexDigits / 2]byte) (nfd, nfc string) {
	base := normProbePrefix + hex.EncodeToString(suffix[:])
	return base + normProbeNFD, base + normProbeNFC
}

// RestoreTempNote is the line a scan writes for path, a regular file it
// leaves out for IsRestoreTempName (#2660): the whole of what it says, so
// every command that scans says the same.
func RestoreTempNote(path string) string {
	return fmt.Sprintf("⚠️  Not backing up %q: its name is that of a temporary file a stopped restore or download left; "+
		"if it is yours, rename it to back it up (#2660)\n", path)
}
