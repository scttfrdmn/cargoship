//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSync_InterruptedBeforeItStoresAnything pins #2627: a sync stopped after
// its stages started but before its first store said that "what it stored
// so far, its partial manifest and the resume state are kept", and that
// `cargoship delete` removes its objects, when S3 held nothing of it. It
// says now that only its local resume state is kept, and how to go on.
func TestSync_InterruptedBeforeItStoresAnything(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "sync-nothing-stored-2627"

	// Hold every write under the prefix, so nothing is stored before the
	// signal, and fail it once the gate closes or its client goes: it is never
	// forwarded. #2691: it was, and under -race a held PUT whose client had
	// given up mid-body still had a live request context (the server sees a
	// client go only once its body is read), so the proxy sent the emulator
	// the part that had arrived. The emulator stored it, truncated, and the
	// guard below failed.
	held := make(chan struct{}, 1)
	gate := make(chan struct{})
	var first sync.Once
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/"+prefix+"/")
	}, func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		first.Do(func() { held <- struct{}{} })
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		http.Error(w, "a write held until the sync was stopped is not forwarded", http.StatusBadRequest)
	}))

	var release sync.Once
	out, err := interruptRunWhenHeld(t, held, func() { release.Do(func() { close(gate) }) }, func() (string, error) {
		var buf bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"})
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		err := c.Execute()
		return buf.String(), err
	})
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	var stopped *InterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	id := stopped.UploadID
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	// S3 holds nothing of it, and the local state is kept.
	listed, lErr := e.s3.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(prefix + "/")})
	require.NoError(t, lErr)
	require.Empty(t, listed.Contents, "the sync must store nothing before the signal, or this tests nothing")
	require.True(t, resume.StateExists(id), "the local resume state is kept: %v", err)

	assert.ErrorContains(t, err, "sync upload "+id+" interrupted by SIGINT before it stored anything in S3: only its "+
		"local resume state is kept, so `cargoship resume "+id+"` starts the upload over, as running the sync again does")
	assert.ErrorContains(t, err, "`cargoship resume clean "+id+"` removes the state")
	for _, wrong := range []string{"what it stored so far", "partial manifest", "cargoship delete"} {
		assert.NotContains(t, err.Error(), wrong, "S3 holds nothing of the sync")
	}
}
