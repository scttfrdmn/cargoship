package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestRefusePulledConfig_AdoptsAConfigThatTurnsOnDeleteAfterArchive pins
// #2699's review: a pulled config that turns on delete_after_archive, and
// doesn't set allow_scope_expansion, is adopted. Nothing reads the key, so
// it widens nothing; the agent refused such a config as one that widens
// scope, and kept the last-good one.
func TestRefusePulledConfig_AdoptsAConfigThatTurnsOnDeleteAfterArchive(t *testing.T) {
	mk := func(version int, deleteAfter bool) *adoptedConfig {
		c := &launch.GhostShipConfig{ID: "box", Version: version, S3Config: cargoshipconfig.S3Config{Bucket: "b"},
			WatchPaths:    []launch.WatchPath{{Path: "/a"}},
			ArchivalRules: []launch.ArchivalRule{{Name: "all", FilePattern: "*", DeleteAfterArchive: deleteAfter}}}
		return &adoptedConfig{cfg: c, signature: fleet.ConfigSignature{Format: fleet.ConfigSigFormatBound},
			raw: []byte{byte(version)}}
	}
	require.NoError(t, refusePulledConfig(mk(3, false).reference(), mk(4, true)))
}
