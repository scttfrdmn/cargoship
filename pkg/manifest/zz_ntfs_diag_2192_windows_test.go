//go:build windows

package manifest

import (
	"fmt"
	"strings"
	"testing"
)

// TestNTFSDiag2192 is a temporary diagnostic for #2192: it records which of
// foldPairs the runner's NTFS opens as one file, against the answers the
// Windows 7 table (ntfs-3g's ntfs_upcase_table_build) predicts.
func TestNTFSDiag2192(t *testing.T) {
	one := map[string]bool{
		"alpha with ypogegrammeni": true, "Georgian Asomtavruli": true, "fullwidth A": true, "circled A": true,
		"Roman numeral one": true, "e acute": true, "y diaeresis": true, "Glagolitic": true, "turned v": true,
	}
	var all, wrong strings.Builder
	for i, p := range foldPairs {
		a, b := fmt.Sprintf("p%02d-%s.txt", i, p.a), fmt.Sprintf("p%02d-%s.txt", i, p.b)
		got := opensAsOne(t, a, b)
		fmt.Fprintf(&all, "%s=%v; ", p.name, got)
		if got != one[p.name] {
			fmt.Fprintf(&wrong, "%s (%q, %q)=%v; ", p.name, p.a, p.b, got)
		}
	}
	t.Errorf("NTFS answers: %s\nNOT AS PREDICTED: %s", all.String(), wrong.String())
}
