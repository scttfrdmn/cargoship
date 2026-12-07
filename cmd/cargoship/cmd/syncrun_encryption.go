package cmd

import (
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// droppedEncryptionWarning is the heartbeat warning of a cycle that started a
// new dataset because drop_encryption is set (#1641), in place of the one
// prev names.
func droppedEncryptionWarning(prev previousManifestResolution) string {
	m := prev.manifest
	if m == nil {
		m = prev.identity
	}
	return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle started a new dataset with a full "+
		"version, with weaker encryption than upload %s, the newest version of %s. That dataset stays as it is, and "+
		"the new one doesn't build on it", m.UploadID, datasetOf(m))
}

// datasetOf names m's dataset.
func datasetOf(m *manifest.Manifest) string {
	if m.DatasetID != "" {
		return "dataset " + m.DatasetID
	}
	return "its dataset"
}
