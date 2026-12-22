//go:build integration

package migration

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestMigrate_AnAppendedTarKeepsAHardLinkedFilesBytes pins #2749 at
// migrate. An appended tar of data/a.bin, data/b.bin as a hard link to it,
// then a new data/b.bin extracted the new bytes into both names, so migrate
// stored a.bin with b.bin's bytes, recorded their checksum, and
// --delete-original deleted the only copy of a.bin's own. Each name is
// stored with the bytes its last entry gives it now.
func TestMigrate_AnAppendedTarKeepsAHardLinkedFilesBytes(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	aBody, bBody := "cargoship-test 2749 a.bin's own bytes", "cargoship-test 2749 b.bin, appended"
	key := fmt.Sprintf("legacy/appended2749-%d.tar.gz", time.Now().UnixNano())
	putTarGz(t, client, key, []entry{
		{tar.Header{Name: "data/a.bin", Typeflag: tar.TypeReg, Mode: 0o644}, aBody},
		{tar.Header{Name: "data/b.bin", Typeflag: tar.TypeLink, Linkname: "data/a.bin", Mode: 0o644}, ""},
		{tar.Header{Name: "data/b.bin", Typeflag: tar.TypeReg, Mode: 0o644}, bBody},
	})
	prefix := fmt.Sprintf("migrated-2749-%d", time.Now().UnixNano())
	res, err := NewMigrator(&MigratorConfig{S3Client: client}).Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
		Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 2, SkipValidation: true, Quiet: true,
	})
	require.NoError(t, err)
	require.True(t, res.Success, "errors: %v", res.Errors)

	m, err := manifest.DownloadFromS3(ctx, client, migrateBucket, prefix, res.UploadID)
	require.NoError(t, err)
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	want := map[string]string{"data/a.bin": sum(aBody), "data/b.bin": sum(bBody)}
	got := map[string]string{} // by path in the archive: m records them under the temp dir
	for _, f := range m.Files {
		for path := range want {
			if strings.HasSuffix(filepath.ToSlash(f.Path), "/"+path) {
				got[path] = f.Checksum
			}
		}
	}
	for path, w := range want {
		assert.Equal(t, w, got[path], "%s was stored with other bytes than its last entry's (%v)", path, got)
	}
}
