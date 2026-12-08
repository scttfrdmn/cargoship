package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSentObject_Expected pins #1952: what a listing reports of the object a
// write of a SentObject stores, without SSE-KMS, is its key, its size, and
// the hex MD5 of its bytes, quoted, as S3 gives a one-PUT object's ETag.
func TestSentObject_Expected(t *testing.T) {
	s := &SentObject{Bucket: "b", Key: "p/uploads/v2/manifest.json.gz", Body: []byte("hello")}
	assert.Equal(t, ObjectStamp{Key: s.Key, Size: 5, ETag: `"5d41402abc4b2a76b9719d911017c592"`}, s.Expected())
	assert.True(t, s.Expected().SameObject(ObjectStamp{Key: s.Key, Size: 5, ETag: "5d41402abc4b2a76b9719d911017c592"}))
	var none *SentObject
	assert.Equal(t, ObjectStamp{}, none.Expected())
}
