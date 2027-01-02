// Package holder declares a type that holds a Manifest, in another package
// than the decode into it, for the decode guard's fixtures
// (TestTheDecodeGuardFlagsEachForm). It is never built but by go list.
package holder

import "github.com/scttfrdmn/cargoship/pkg/manifest"

// Held holds a Manifest as a field.
type Held struct {
	M manifest.Manifest `json:"m"`
}

// Make returns a new Held.
func Make() *Held { return &Held{} }
