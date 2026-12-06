package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveBucketTargets(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		bucket, prefix string
		want           []bucketTarget
		wantErr        string
	}{
		{name: "flags alone", bucket: "b", prefix: "p", want: []bucketTarget{{bucket: "b", prefix: "p"}}},
		{name: "no bucket", wantErr: "usage error: bucket is required"},
		{name: "one URL", args: []string{"s3://b/p"}, want: []bucketTarget{{"s3://b/p", "b", "p"}}},
		{name: "several", args: []string{"s3://b1", "s3://b2/q/"},
			want: []bucketTarget{{"s3://b1", "b1", ""}, {"s3://b2/q/", "b2", "q/"}}},
		{name: "a --bucket that agrees", args: []string{"s3://b/p"}, bucket: "b", want: []bucketTarget{{"s3://b/p", "b", "p"}}},
		{name: "a --prefix gives a URL with none its prefix", args: []string{"s3://b1", "s3://b2/p"}, prefix: "p/",
			want: []bucketTarget{{"s3://b1", "b1", "p/"}, {"s3://b2/p", "b2", "p"}}},
		{name: "a --bucket that disagrees", args: []string{"s3://b/p"}, bucket: "other",
			wantErr: `usage error: --bucket "other" disagrees with s3://b/p, which names "b"`},
		{name: "a --prefix that disagrees", args: []string{"s3://b1", "s3://b2/q"}, prefix: "p",
			wantErr: `usage error: --prefix "p" disagrees with s3://b2/q, which names "q"`},
		{name: "not s3, one URL", args: []string{"http://b"}, wantErr: "usage error: invalid S3 URL"},
		{name: "not s3, the second, is named", args: []string{"s3://b", "http://b"}, wantErr: "http://b: usage error: invalid S3 URL"},
		{name: "no bucket in the URL", args: []string{"s3:///p"}, wantErr: "usage error: s3:///p names no bucket"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveBucketTargets(tt.args, tt.bucket, tt.prefix)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, ExitUsage, ExitCode(err))
				assert.True(t, strings.HasPrefix(err.Error(), tt.wantErr), "%v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveUploadTargets(t *testing.T) {
	got, err := resolveUploadTargets([]string{"s3://b/p/uploads/u1", "s3://b/uploads/u2"}, "b", "", "")
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{
		{url: "s3://b/p/uploads/u1", bucket: "b", prefix: "p", uploadID: "u1"},
		{url: "s3://b/uploads/u2", bucket: "b", prefix: "", uploadID: "u2"},
	}, got)

	got, err = resolveUploadTargets(nil, "b", "p", "u1")
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{bucket: "b", prefix: "p", uploadID: "u1"}}, got)

	// A malformed second URL is named; one URL's error reads as before.
	_, err = resolveUploadTargets([]string{"s3://b/p/uploads/u1", "s3://b/p"}, "", "", "")
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.True(t, strings.HasPrefix(err.Error(), "s3://b/p: usage error: invalid upload path"), "%v", err)
	var b, p, u string
	want := resolveUploadTarget([]string{"s3://b/p"}, &b, &p, &u)
	_, err = resolveUploadTargets([]string{"s3://b/p"}, "", "", "")
	assert.Equal(t, want.Error(), err.Error())
}

func TestEachTarget(t *testing.T) {
	t.Run("one target's error is returned as it is", func(t *testing.T) {
		var errw bytes.Buffer
		want := fmt.Errorf("boom")
		err := eachTarget(&errw, []string{"a"}, "failed", func(int) error { return want })
		assert.Same(t, want, err)
		assert.Empty(t, errw.String())
	})
	t.Run("every target runs, whatever one returns", func(t *testing.T) {
		var errw bytes.Buffer
		var ran []int
		err := eachTarget(&errw, []string{"a", "b", "c", "d"}, "things failed", func(i int) error {
			ran = append(ran, i)
			switch i {
			case 0:
				return ErrSilent // reported by check itself
			case 2:
				return errors.New("boom")
			}
			return nil
		})
		assert.Equal(t, []int{0, 1, 2, 3}, ran)
		require.Error(t, err)
		assert.True(t, IsSilent(err), "the failures are written to errw, not again by main")
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Equal(t, "Error: c: boom\nError: 2 of 4 things failed: a, c\n", errw.String())
	})
	t.Run("a usage error in any keeps exit 2", func(t *testing.T) {
		err := eachTarget(&bytes.Buffer{}, []string{"a", "b"}, "failed", func(i int) error {
			if i == 1 {
				return fmt.Errorf("%w: bad", ErrUsage)
			}
			return ErrSilent
		})
		assert.Equal(t, ExitUsage, ExitCode(err))
	})
	t.Run("all pass", func(t *testing.T) {
		var errw bytes.Buffer
		require.NoError(t, eachTarget(&errw, []string{"a", "b"}, "failed", func(int) error { return nil }))
		assert.Empty(t, errw.String())
	})
}
