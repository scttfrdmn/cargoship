package cmd

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// rootSums is, by upload root under a prefix (manifest.UploadKey(prefix,
// id, "")), a digest of the objects a listing found there, in the order S3
// listed them: each one's key, size and storage class (#2793). Two listings
// that found the same objects in a root, at the same sizes and in the same
// classes, have the same digest there, and two that didn't, a different one.
type rootSums map[string][sha256.Size]byte

// proves reports whether s and other, the digests of two listings, prove
// they found the same objects in root: each has a digest of it, and they are
// the same. A nil one proves nothing.
func (s rootSums) proves(other rootSums, root string) bool {
	a, ok := s[root]
	b, also := other[root]
	return ok && also && a == b
}

// rootSummer makes a listing's rootSums, root by root (#2793). S3 lists keys
// in order, and a root's keys share a prefix, so a root's objects come
// together; one whose objects come apart, as a store that lists out of order
// may give them, gets no digest, which proves nothing. A nil rootSummer
// makes none.
type rootSummer struct {
	sums   rootSums
	broken map[string]bool // roots whose objects came apart
	root   string          // the root being summed, or a broken one's
	h      hash.Hash       // its digest so far, nil for a broken one's
}

// newRootSummer is a rootSummer with no digest yet.
func newRootSummer() *rootSummer {
	return &rootSummer{sums: rootSums{}, broken: map[string]bool{}}
}

// add sums o, an object a listing found in root.
func (s *rootSummer) add(root string, o s3types.Object) {
	if s == nil {
		return
	}
	if root != s.root {
		s.end()
		s.root = root
		if _, seen := s.sums[root]; seen || s.broken[root] {
			delete(s.sums, root)
			s.broken[root] = true
			return
		}
		s.h = sha256.New()
	}
	if s.h == nil {
		return
	}
	key, class := aws.ToString(o.Key), listedClassOf(o)
	var n [binary.MaxVarintLen64]byte
	_, _ = s.h.Write(n[:binary.PutUvarint(n[:], uint64(len(key)))])
	_, _ = s.h.Write([]byte(key))
	_, _ = s.h.Write(n[:binary.PutVarint(n[:], aws.ToInt64(o.Size))])
	_, _ = s.h.Write(n[:binary.PutUvarint(n[:], uint64(len(class)))])
	_, _ = s.h.Write([]byte(class))
}

// addUnder sums o, an object a listing of lp, a prefix's uploads/, found,
// in the root of the upload its key is under, if any.
func (s *rootSummer) addUnder(lp string, o s3types.Object) {
	if s == nil {
		return
	}
	rest, ok := strings.CutPrefix(aws.ToString(o.Key), lp)
	if !ok {
		return
	}
	if id, _, found := strings.Cut(rest, "/"); found && id != "" {
		s.add(lp+id+"/", o)
	}
}

// end ends the root being summed: its digest is taken.
func (s *rootSummer) end() {
	if s == nil {
		return
	}
	if s.h != nil {
		s.sums[s.root] = [sha256.Size]byte(s.h.Sum(nil))
	}
	s.root, s.h = "", nil
}

// done ends the root being summed, and returns the listing's digests, nil
// for a nil rootSummer.
func (s *rootSummer) done() rootSums {
	if s == nil {
		return nil
	}
	s.end()
	return s.sums
}
