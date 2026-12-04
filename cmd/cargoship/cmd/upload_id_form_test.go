package cmd

import (
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUploadURL_BothUploadIDForms pins #1436's compatibility: an upload ID with
// the 64-bit random part new uploads get, and one with the 32-bit part of an
// upload made before v0.51.0, both name their upload in an S3 URL.
func TestUploadURL_BothUploadIDForms(t *testing.T) {
	fresh, err := manifest.NewUploadID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"20261201-a1b2c3d4", fresh} {
		for _, prefix := range []string{"", "team/backups"} {
			url := uploadURL("bkt", prefix, id)
			b, p, got, err := parseUploadURL(url)
			if err != nil || b != "bkt" || p != prefix || got != id {
				t.Errorf("parseUploadURL(%q) = %q, %q, %q, %v; want bkt, %q, %q", url, b, p, got, err, prefix, id)
			}
		}
	}
}
