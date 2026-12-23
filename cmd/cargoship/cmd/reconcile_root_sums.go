package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// rootKey is what a run's rootSums hash each object under: random, and the
// same for each listing the run makes, so no one who may store objects in
// a root can choose, ahead of a run, objects whose sum is another set's.
type rootKey [32]byte

// newRootKey is a random rootKey.
func newRootKey() (*rootKey, error) {
	k := new(rootKey)
	if _, err := rand.Read(k[:]); err != nil {
		return nil, fmt.Errorf("make the key reconcile's listings sum their objects under: %w", err)
	}
	return k, nil
}

// rootSums is, by upload root under a prefix (manifest.UploadKey(prefix,
// id, "")), the sum of the objects a listing found there (#2793): of each
// one's SHA-256, under key, of its key, size and storage class, added mod
// 2^256. A sum doesn't depend on the order a listing gives the objects in
// (the #2858 review): a store that orders a broad prefix otherwise than a
// narrow one gives a root's objects in another order, or apart. Two
// listings that found the same objects in a root, at the same sizes and in
// the same classes, have the same sum there, and two that didn't, but by
// chance, another. A nil one sums nothing.
type rootSums struct {
	key  *rootKey
	sums map[string][sha256.Size]byte
}

// newRootSums is a listing's rootSums under key, with no object summed yet.
func newRootSums(key *rootKey) *rootSums {
	return &rootSums{key: key, sums: map[string][sha256.Size]byte{}}
}

// add sums o, an object a listing found in root.
func (s *rootSums) add(root string, o s3types.Object) {
	if s == nil {
		return
	}
	h := sha256.New()
	_, _ = h.Write(s.key[:])
	key, class := aws.ToString(o.Key), listedClassOf(o)
	var n [binary.MaxVarintLen64]byte
	_, _ = h.Write(n[:binary.PutUvarint(n[:], uint64(len(key)))])
	_, _ = h.Write([]byte(key))
	_, _ = h.Write(n[:binary.PutVarint(n[:], aws.ToInt64(o.Size))])
	_, _ = h.Write(n[:binary.PutUvarint(n[:], uint64(len(class)))])
	_, _ = h.Write([]byte(class))
	var d [sha256.Size]byte
	h.Sum(d[:0])
	sum := s.sums[root]
	var carry uint64
	for i := sha256.Size - 8; i >= 0; i -= 8 { // big-endian, mod 2^256
		var w uint64
		w, carry = bits.Add64(binary.BigEndian.Uint64(sum[i:]), binary.BigEndian.Uint64(d[i:]), carry)
		binary.BigEndian.PutUint64(sum[i:], w)
	}
	s.sums[root] = sum
}

// addUnder sums o, an object a listing of lp, a prefix's uploads/, found,
// in the root of the upload its key is under, if any.
func (s *rootSums) addUnder(lp string, o s3types.Object) {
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

// proves reports whether s and other, the sums of two listings of a run,
// prove they found the same objects in root: each summed it, under the
// same key, and the two sums are the same. A nil one proves nothing.
func (s *rootSums) proves(other *rootSums, root string) bool {
	if s == nil || other == nil || s.key != other.key {
		return false
	}
	a, ok := s.sums[root]
	b, also := other.sums[root]
	return ok && also && a == b
}
