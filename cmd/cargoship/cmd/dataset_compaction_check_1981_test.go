package cmd

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompactionUnchecked_GivesTheCompactionsSHA256WithoutAnETag pins the
// #1981 review's F5, its second half. Without an ETag, the error said to
// compare the manifest's LastModified with the backup's, as the compaction's
// is just after it: so is the manifest a balance of the compaction stores
// later. The SHA-256 of what the compaction stored tells them apart.
func TestCompactionUnchecked_GivesTheCompactionsSHA256WithoutAnETag(t *testing.T) {
	body := []byte("cargoship-test #1981 compaction")
	sent := &manifest.SentObject{Bucket: "bk", Key: "p/uploads/u1/manifest.json.gz", Body: body}
	err := compactionUnchecked("u1", "run-1", "bk", "p/uploads/u1/manifest.json.gz"+preCompactBackupSuffix, sent, errors.New("cause"))
	assert.Contains(t, err.Error(), "S3 gave no ETag for the compaction's write")
	assert.Contains(t, err.Error(), fmt.Sprintf("%x", sha256.Sum256(body)))
	// The #3146 review, round 4: a download and the platform's hash of the
	// file, not a pipe to shasum, which Windows doesn't have.
	assert.Contains(t, err.Error(), "`aws s3 cp s3://bk/p/uploads/u1/manifest.json.gz "+compactionCheckFile("u1", "run-1")+"`")
	assert.Contains(t, err.Error(), "`"+fileSHA256CommandFor(runtime.GOOS, compactionCheckFile("u1", "run-1"))+"`")
	assert.NotContains(t, err.Error(), "LastModified")

	sent.ETag = `"abc"`
	err = compactionUnchecked("u1", "run-1", "bk", "p/uploads/u1/manifest.json.gz"+preCompactBackupSuffix, sent, errors.New("cause"))
	assert.Contains(t, err.Error(), "read its ETag (`aws s3api head-object --bucket bk --key p/uploads/u1/manifest.json.gz "+
		`--query ETag --output text`+"`), and compare it to \"abc\"")
}
