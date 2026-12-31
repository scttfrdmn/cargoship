//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package resume

// writable is nil here: on Windows, whether this user may make an entry in
// dir is its access control list's to say, which can't be told without
// making one (#3155 review, round 9). A dry run of a delete then says the
// delete would make a state directory that the delete may yet be refused.
func writable(string) error {
	return nil
}
