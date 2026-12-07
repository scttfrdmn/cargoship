//go:build integration && unix

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// listFault is a proxy in front of the emulator that answers each LIST of the
// destination's uploads/ (the versions a number check reads) with status and
// code, while untilData is unset or the resume has stored no data object yet,
// and counts the data objects stored. newListFaultOn answers the LIST of
// another prefix instead (#1778: the legacy one).
type listFault struct {
	url             string
	dataWrites, hit atomic.Int32
}

func newListFault(t *testing.T, e *uploadEmulator, u interruptedIncremental, status int, code string, untilData bool) *listFault {
	t.Helper()
	return newListFaultOn(t, e, u, u.prefix+"/uploads/", status, code, untilData)
}

func newListFaultOn(t *testing.T, e *uploadEmulator, u interruptedIncremental, listPrefix string, status int, code string,
	untilData bool) *listFault {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	data := firstDataWrite(u.prefix, u.root, u.parent)
	lf := &listFault{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if data(r, key, "") {
			lf.dataWrites.Add(1)
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("prefix") == listPrefix &&
			(!untilData || lf.dataWrites.Load() == 0) {
			lf.hit.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code>`+
				`<Message>cargoship-test 1759: refused</Message></Error>`, code)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	lf.url = srv.URL
	return lf
}

// TestResume_AProvenTakenNumberWinsOverAnUncheckedOne pins #1759's review
// round 4, nit 1: at the manifest's write, a manifest that couldn't be read
// refused the write as unchecked before the versions that were read were
// looked at. With another version 3 and an unreadable manifest both stored
// while the resume ran, the first run exited 1 without naming who took the
// number, and only the next run exited 2. The number taken is said first.
func TestResume_AProvenTakenNumberWinsOverAnUncheckedOne(t *testing.T) {
	ctx := context.Background()
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r4-both-%d", i))
			taken := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
			other := fmt.Sprintf("20261206-%016x", time.Now().UnixNano()+1)
			race := newNumberRace(t, e, u, func() error {
				m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.parent)
				if err != nil {
					return err
				}
				m.UploadID, m.VersionOrdinal, m.PreviousManifestID = taken, 3, u.parent
				if err := m.UploadToS3(ctx, e.s3, true); err != nil {
					return err
				}
				_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key:  aws.String(manifest.UploadKey(u.prefix, other, manifest.ManifestFileNameGZ)),
					Body: strings.NewReader("cargoship-test 1759: not a manifest")})
				return err
			}, false)
			endpointFor1625(t, race.url)

			out, err := c.run(t, e, u, prev)
			require.True(t, race.fired.Load(), "the resume never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.err())
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "the number taken is said on the first run: %v", err)
			assert.ErrorContains(t, err, taken)
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		})
	}
}

// TestResume_AVersionListingThatIsDenied pins #1759's review round 4, nit 2:
// a role denied the listing of the destination's versions was warned before
// the resume, uploaded the rest, and was refused at the manifest's write, on
// every run: a retry could never succeed. A denial before the resume now
// refuses it before anything is uploaded, naming the permission, and keeps
// the local state.
func TestResume_AVersionListingThatIsDenied(t *testing.T) {
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r4-denied-%d", i))
			lf := newListFault(t, e, u, http.StatusForbidden, "AccessDenied", false)
			endpointFor1625(t, lf.url)

			out, err := c.run(t, e, u, prev)
			require.Positive(t, lf.hit.Load(), "the versions were never listed: %v\n%s", err, out)
			require.Error(t, err, "a resume that can't check its number must not upload the rest: %s", out)
			assert.NotEqual(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "s3:ListBucket")
			assert.ErrorContains(t, err, "local resume state is kept: "+againFor(c.name, u.id))
			assert.Zero(t, lf.dataWrites.Load(), "nothing is uploaded")
			assert.True(t, resume.StateExists(u.id), "the local state is kept")
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		})
	}
}

// TestResume_AVersionListingThatFailsOnlyBeforeTheRun pins the wording of
// nit 2: a listing that fails before the resume (here 503 SlowDown until the
// resume stores its first data object) is a warning, and the resume goes on.
// It said the number went unchecked; the check at the manifest's write runs,
// and here passes, so the version is recorded.
func TestResume_AVersionListingThatFailsOnlyBeforeTheRun(t *testing.T) {
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r4-transient-%d", i))
			lf := newListFault(t, e, u, http.StatusServiceUnavailable, "SlowDown", true)
			endpointFor1625(t, lf.url)

			out, err := c.run(t, e, u, prev)
			require.Positive(t, lf.hit.Load(), "the versions were never refused: %v\n%s", err, out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "checked again just before the manifest is written")
			assert.NotContains(t, out, "dataset unchecked")
			assert.Contains(t, versionsUnder(t, e, u.prefix), u.id, "the version is recorded")
		})
	}
}

// TestResume_AManifestUnreadableBeforeTheRunStaysAWarning pins round 4, nit
// 3: a manifest that can't be read before the resume starts is a warning, at
// the manifest's write too, so one broken manifest doesn't block every resume
// of the destination. Only one that becomes unreadable while the resume runs
// refuses the write (TestResume_AWriteTimeNumberCheckThatCantRun).
func TestResume_AManifestUnreadableBeforeTheRunStaysAWarning(t *testing.T) {
	ctx := context.Background()
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r4-broken-%d", i))
			other := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
			_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:  aws.String(manifest.UploadKey(u.prefix, other, manifest.ManifestFileNameGZ)),
				Body: strings.NewReader("cargoship-test 1759: not a manifest")})
			require.NoError(t, err)

			out, err := c.run(t, e, u, prev)
			require.NoError(t, err, "a manifest broken before the resume doesn't block it: %s", out)
			assert.Contains(t, out, "manifest(s) under the destination can't be read")
			assert.Contains(t, versionsUnder(t, e, u.prefix), u.id, "the version is recorded")
		})
	}
}
