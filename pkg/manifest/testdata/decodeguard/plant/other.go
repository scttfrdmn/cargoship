package plant

import "github.com/scttfrdmn/cargoship/pkg/manifest"

// local holds a Manifest through a pointer, in another file than the decode
// into it (plant.go).
type local struct {
	m *manifest.Manifest
}

var _ = local{}.m
