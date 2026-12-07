package manifest

import (
	"crypto/md5"
	"encoding/hex"
	"io"
)

// ContentHashOf returns the content hash of r's content: the MD5 hex digest
// ComputeContentHash takes of a file, which DVC records (#1821). It is for a
// file the caller opened itself, as `dvc status` opens a checkout's files
// without following a link.
func ContentHashOf(r io.Reader) (string, error) {
	h := md5.New() //nolint:gosec // MD5 required for DVC protocol compatibility, not used for security // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- DVC protocol hash, not security
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
