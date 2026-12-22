//go:build !windows

package manifest

// wsaReset is whether err holds WSAECONNRESET, Windows's errno for a
// connection reset (connReset): never, off Windows, where a reset is
// ECONNRESET.
func wsaReset(error) bool {
	return false
}
