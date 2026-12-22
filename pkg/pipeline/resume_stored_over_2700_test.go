package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestDirectFileStored_AnObjectStoredOverAtItsSize pins #2700 at the unit
// level. A resume skipped a direct file whose object S3 listed at its
// recorded size, whatever bytes it held, so one stored over at that size
// kept the other bytes. A file is skipped now only while S3 lists, or HEADs,
// its object at the ETag its entry records the PUT returned; an entry that
// records none, written before v0.55.0, is judged by its size, as before. A
// file whose object is stored over is warned of, once a resume.
func TestDirectFileStored_AnObjectStoredOverAtItsSize(t *testing.T) {
	const key, keyB = "pfx/uploads/u/files/a", "pfx/uploads/u/files/b"
	a := chunking.File{Path: "/src/a", Size: 1, ModTime: t0}
	b := chunking.File{Path: "/src/b", Size: 2, ModTime: t0}
	for _, tc := range []struct {
		name     string
		recorded string            // the ETag a's entry records
		etags    map[string]string // the ETags S3 gives
		want     bool
	}{
		{"the ETag recorded", `"e1"`, map[string]string{key: `"e1"`}, true},
		{"the ETag recorded, unquoted", `"e1"`, map[string]string{key: "e1"}, true},
		{"another ETag", `"e1"`, map[string]string{key: `"e2"`}, false},
		{"no ETag", `"e1"`, nil, false},
		{"an empty ETag", `"e1"`, map[string]string{key: ""}, false},
		{"none recorded, as before v0.55.0", "", map[string]string{key: `"e2"`}, true},
	} {
		for _, head := range []bool{false, true} {
			name := tc.name
			if head {
				name += ", HEADed"
			}
			t.Run(name, func(t *testing.T) {
				st := directStoredState()
				st.Files[0].ObjectETag = tc.recorded
				s3 := &writeOnlyS3{sizes: map[string]int64{key: 1, keyB: 2}, etags: tc.etags}
				if head {
					s3.listErr, s3.readable = errors.New("cargoship-test 2700: listing refused"), true
				}
				p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
					resumeIdx: quickRelists(newResumeIndex(st))}
				var got bool
				warned := captureStderr(t, func() {
					var err error
					got, err = p.directFileStored(context.Background(), a, key, s3, "bkt")
					require.NoError(t, err)
					// b records no ETag, and is skipped, as before.
					gotB, err := p.directFileStored(context.Background(), b, keyB, s3, "bkt")
					require.NoError(t, err)
					assert.True(t, gotB, "a file whose entry records no ETag is judged by its size")
				})
				assert.Equal(t, tc.want, got)
				if tc.want {
					assert.NotContains(t, warned, "#2700")
					return
				}
				assert.Equal(t, 1, strings.Count(warned, "something stored over it since"), warned)
				assert.Contains(t, warned, `"/src/a"`, "the warning names the file")
				assert.Contains(t, warned, `not the ETag "e1" that run recorded`)
				switch tc.etags[key] {
				case "":
					assert.Contains(t, warned, "has no ETag, not")
				default:
					assert.Contains(t, warned, `has the ETag "e2", not`)
				}
			})
		}
	}
}

// TestDirectFileStored_WarnsOnceOfObjectsStoredOver: the warning of #2700 is
// given for the first object stored over, and names it; the rest are sent
// again without another.
func TestDirectFileStored_WarnsOnceOfObjectsStoredOver(t *testing.T) {
	const key, keyB = "pfx/uploads/u/files/a", "pfx/uploads/u/files/b"
	st := directStoredState()
	st.Files[0].ObjectETag, st.Files[1].ObjectETag = `"a1"`, `"b1"`
	s3 := &writeOnlyS3{sizes: map[string]int64{key: 1, keyB: 2}, etags: map[string]string{key: `"a2"`, keyB: `"b2"`}}
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
		resumeIdx: quickRelists(newResumeIndex(st))}
	warned := captureStderr(t, func() {
		for _, f := range []struct {
			file chunking.File
			key  string
		}{{chunking.File{Path: "/src/a", Size: 1, ModTime: t0}, key}, {chunking.File{Path: "/src/b", Size: 2, ModTime: t0}, keyB}} {
			got, err := p.directFileStored(context.Background(), f.file, f.key, s3, "bkt")
			require.NoError(t, err)
			assert.False(t, got, "%s is sent again", f.file.Path)
		}
	})
	assert.Equal(t, 1, strings.Count(warned, "(#2700)"), warned)
	assert.Contains(t, warned, `"/src/a"`)
	assert.Contains(t, warned, "and any other it finds stored over")
}

// TestDirectFileStored_QuotesTheETagsItWarnsOf: the #2700 warning prints both
// ETags, one from S3 and one from the partial manifest, quoted as the path is
// (#2720 review), so neither writes a control character to the terminal.
func TestDirectFileStored_QuotesTheETagsItWarnsOf(t *testing.T) {
	const key = "pfx/uploads/u/files/a"
	st := directStoredState()
	st.Files[0].ObjectETag = "\"e1\x1b]0;recorded\a\""
	s3 := &writeOnlyS3{sizes: map[string]int64{key: 1}, etags: map[string]string{key: "\"e2\x1b[2J\""}}
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
		resumeIdx: quickRelists(newResumeIndex(st))}
	warned := captureStderr(t, func() {
		got, err := p.directFileStored(context.Background(), chunking.File{Path: "/src/a", Size: 1, ModTime: t0}, key, s3, "bkt")
		require.NoError(t, err)
		assert.False(t, got)
	})
	assert.NotContains(t, warned, "\x1b", "no escape sequence reaches the terminal: %q", warned)
	assert.NotContains(t, warned, "\a")
	assert.Contains(t, warned, `has the ETag "e2\x1b[2J", not the ETag "e1\x1b]0;recorded\a" that run recorded`)
}
