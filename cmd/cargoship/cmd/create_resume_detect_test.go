package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// pagedLister is an S3 listing of keys (with their modification times) served
// in pages of pageSize, as S3 serves at most 1,000 keys a page.
type pagedLister struct {
	keys     map[string]time.Time
	pageSize int
	calls    int
}

func (l *pagedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.calls++
	var keys []string
	for k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	start := 0
	if tok := aws.ToString(in.ContinuationToken); tok != "" {
		start, _ = strconv.Atoi(tok)
	}
	end := min(start+l.pageSize, len(keys))
	out := &s3.ListObjectsV2Output{}
	for _, k := range keys[start:end] {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k), LastModified: aws.Time(l.keys[k])})
	}
	if end < len(keys) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

// TestAutoDetectResumeUploadID pins #1435's auto-detect: every page is listed,
// only an unfinished upload of this source to this destination is chosen, and
// an encrypted partial manifest, whose source can't be read here, is named
// rather than passed over in silence.
func TestAutoDetectResumeUploadID(t *testing.T) {
	const bucket, prefix = "b", "p"
	src, other := "/data/src", "/data/other"
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	partial := func(id string) string { return manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ) }
	encPartial := func(id string) string {
		return manifest.UploadKey(prefix, id, manifest.PartialEncryptedManifestFileNameGZ)
	}
	sources := map[string]string{"20261201-aaaa0001": src, "20261201-bbbb0002": other, "20261201-cccc0003": src}

	for _, tc := range []struct {
		name    string
		keys    map[string]time.Time
		want    string
		wantErr string
		warn    string
	}{
		{
			name: "newest of this source, not a newer one of another",
			keys: map[string]time.Time{partial("20261201-aaaa0001"): t0, partial("20261201-bbbb0002"): t0.Add(time.Hour)},
			want: "20261201-aaaa0001",
		},
		{
			name: "newest of two of this source",
			keys: map[string]time.Time{partial("20261201-aaaa0001"): t0, partial("20261201-cccc0003"): t0.Add(time.Minute)},
			want: "20261201-cccc0003",
		},
		{
			name: "a completed upload is not resumed",
			keys: map[string]time.Time{
				partial("20261201-aaaa0001"): t0, partial("20261201-cccc0003"): t0.Add(time.Minute),
				manifest.UploadKey(prefix, "20261201-cccc0003", manifest.ManifestFileNameGZ): t0.Add(time.Minute),
			},
			want: "20261201-aaaa0001",
		},
		{
			name: "a legacy-location partial manifest",
			keys: map[string]time.Time{"p//uploads/20261201-aaaa0001/" + manifest.PartialManifestFileNameGZ: t0},
			want: "20261201-aaaa0001",
		},
		{
			name: "a newer encrypted upload is named",
			keys: map[string]time.Time{partial("20261201-aaaa0001"): t0, encPartial("20261201-dddd0004"): t0.Add(time.Hour)},
			want: "20261201-aaaa0001",
			warn: "20261201-dddd0004",
		},
		{
			name:    "only another source's upload",
			keys:    map[string]time.Time{partial("20261201-bbbb0002"): t0},
			wantErr: "skipped 1 of other sources",
		},
		{
			name:    "only an encrypted upload",
			keys:    map[string]time.Time{encPartial("20261201-dddd0004"): t0},
			wantErr: "20261201-dddd0004",
		},
		{
			name:    "nothing to resume",
			keys:    map[string]time.Time{},
			wantErr: "no interrupted upload of /data/src",
		},
		{
			name:    "an unreadable partial manifest",
			keys:    map[string]time.Time{partial("20261201-eeee0005"): t0},
			wantErr: "20261201-eeee0005",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, id string) (*manifest.Manifest, error) {
				s, ok := sources[id]
				if !ok {
					return nil, errors.New("corrupt")
				}
				return &manifest.Manifest{UploadID: id, SourcePath: s, Bucket: bucket, Prefix: prefix}, nil
			}
			var warn bytes.Buffer
			got, err := autoDetectResumeUploadID(context.Background(), &pagedLister{keys: tc.keys, pageSize: 1000},
				read, bucket, prefix, src, &warn)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q (got ID %q)", err, tc.wantErr, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("autoDetectResumeUploadID = %q, %v; want %q", got, err, tc.want)
			}
			if !strings.Contains(warn.String(), tc.warn) {
				t.Errorf("warning %q does not name %q", warn.String(), tc.warn)
			}
		})
	}

	t.Run("past the first page", func(t *testing.T) {
		keys := map[string]time.Time{partial("20261201-aaaa0001"): t0}
		for i := 0; i < 2500; i++ {
			keys[manifest.UploadKey(prefix, "00000000-filler", fmt.Sprintf("obj-%05d", i))] = t0
		}
		l := &pagedLister{keys: keys, pageSize: 1000}
		got, err := autoDetectResumeUploadID(context.Background(), l, func(_ context.Context, id string) (*manifest.Manifest, error) {
			return &manifest.Manifest{UploadID: id, SourcePath: src, Bucket: bucket, Prefix: prefix}, nil
		}, bucket, prefix, src, &bytes.Buffer{})
		if err != nil || got != "20261201-aaaa0001" {
			t.Fatalf("autoDetectResumeUploadID = %q, %v; want the upload on the third page", got, err)
		}
		if l.calls < 3 {
			t.Errorf("listed %d pages, want every page", l.calls)
		}
	})
}
