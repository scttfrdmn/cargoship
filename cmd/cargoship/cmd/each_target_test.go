package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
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

// bufLogger returns a logger that writes text records, without times, to a
// buffer.
func bufLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}})), &buf
}

func TestEachTarget(t *testing.T) {
	t.Run("one target's error is returned as it is", func(t *testing.T) {
		logger, errw := bufLogger()
		want := fmt.Errorf("boom")
		err := eachTarget(logger, []string{"a"}, "failed", func(int) error { return want })
		assert.Same(t, want, err)
		assert.Empty(t, errw.String())
	})
	t.Run("every target runs, whatever one returns", func(t *testing.T) {
		logger, errw := bufLogger()
		var ran []int
		err := eachTarget(logger, []string{"a", "b", "c", "d"}, "things failed", func(i int) error {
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
		assert.True(t, IsSilent(err), "the failures are logged here, not again by main")
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Equal(t, "level=ERROR msg=\"check failed\" target=c error=boom\n"+
			"level=ERROR msg=\"2 of 4 things failed\" targets=\"a, c\"\n", errw.String())
	})
	// #1774 review: dropping ErrSilent from the joined error passed every
	// case, as each had a silent failure among them. Without it, main logs
	// the joined error again.
	t.Run("every failure logged here, none silent, is silent to main", func(t *testing.T) {
		logger, errw := bufLogger()
		err := eachTarget(logger, []string{"a", "b"}, "things failed", func(i int) error {
			return fmt.Errorf("boom %d", i)
		})
		require.Error(t, err)
		assert.True(t, IsSilent(err), "main would log %q again", err)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Equal(t, 3, strings.Count(errw.String(), "level=ERROR"), errw.String())
	})
	t.Run("a usage error in any keeps exit 2", func(t *testing.T) {
		logger, _ := bufLogger()
		err := eachTarget(logger, []string{"a", "b"}, "failed", func(i int) error {
			if i == 1 {
				return fmt.Errorf("%w: bad", ErrUsage)
			}
			return ErrSilent
		})
		assert.Equal(t, ExitUsage, ExitCode(err))
	})
	t.Run("all pass", func(t *testing.T) {
		logger, errw := bufLogger()
		require.NoError(t, eachTarget(logger, []string{"a", "b"}, "failed", func(int) error { return nil }))
		assert.Empty(t, errw.String())
	})
}

// TestOnceEach pins the #1774 review: a target given more than once is
// checked once, the first time, with one warning that names each repeat.
func TestOnceEach(t *testing.T) {
	a, b := "s3://b/p/uploads/20261201-a1b2c3d4", "s3://b/q/uploads/20261201-a1b2c3d4"
	// #1792: another upload under a's prefix is another target. Without it,
	// a key that left the upload ID out passed, and verify of two uploads
	// under one prefix would check the first alone.
	c := "s3://b/p/uploads/20261202-e5f6a7b8"
	targets, err := resolveUploadTargets([]string{a, b, a, c, a, "s3://b/p/" + "/uploads/20261201-a1b2c3d4"}, "", "", "")
	require.NoError(t, err)
	logger, logs := bufLogger()
	kept := onceEach(logger, targets, uploadKey, func(t uploadTarget) string { return t.url })
	assert.Equal(t, []string{a, b, c}, uploadTargetNames(kept))
	assert.Equal(t, 1, strings.Count(logs.String(), "given more than once"), logs.String())
	assert.Equal(t, 1, strings.Count(logs.String(), a), "each repeat named once: %s", logs.String())

	buckets, err := resolveBucketTargets([]string{"s3://b/p", "s3://b/p/", "s3://b/q"}, "", "")
	require.NoError(t, err)
	logger, _ = bufLogger()
	assert.Len(t, onceEach(logger, buckets, bucketKey, func(t bucketTarget) string { return t.url }), 2,
		"s3://b/p and s3://b/p/ are one target; s3://b/q is another")
}
