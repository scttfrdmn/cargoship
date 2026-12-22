//go:build integration

package cmd

import (
	"net/http"
	"path"
	"sync"
	"sync/atomic"
)

// bodyFoldingStore plays, in front of next, a store that keeps each object's
// body at its cleaned key, as the emulator did before v0.136.0 (#2715,
// #2142). There "p//uploads/<id>/manifest.json.gz", the key a release before
// v0.44.0 stored a manifest at (#1012), and "p/uploads/<id>/manifest.json.gz"
// shared one body. Deleting the legacy copy took the manifest's body too, so
// a GET of the manifest found none until it was stored again. S3 keeps each
// key's body apart, and so does the emulator now, so a test of what a command
// does on such a store, as the restore pipeline.RemoveLegacyManifests stores
// there, has this play it. It plays only that: once a DELETE of a key whose
// path cleans to another is stored, a GET of the other finds no body, until a
// PUT of it is stored.
type bodyFoldingStore struct {
	next   http.RoundTripper
	mu     sync.Mutex
	gone   map[string]bool // the paths whose body a DELETE of their twin took
	folded atomic.Bool     // a GET found its body gone
}

func (f *bodyFoldingStore) RoundTrip(r *http.Request) (*http.Response, error) {
	p := r.URL.Path
	f.mu.Lock()
	gone := f.gone[p]
	f.mu.Unlock()
	if gone && r.Method == http.MethodGet {
		f.folded.Store(true)
		return s3Reply(r, http.StatusNotFound, s3Codes[http.StatusNotFound]), nil
	}
	resp, err := f.next.RoundTrip(r)
	if err != nil || resp.StatusCode >= http.StatusMultipleChoices {
		return resp, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodDelete:
		if twin := path.Clean(p); twin != p {
			if f.gone == nil {
				f.gone = map[string]bool{}
			}
			f.gone[twin] = true
		}
	case http.MethodPut:
		delete(f.gone, p)
	}
	return resp, nil
}

// foldingSteps are the raceProxy steps that play bodyFoldingStore's store
// for a command run through the proxy: once the DELETE of upload id's legacy
// manifest copy is stored (removed), the GET of its manifest that follows
// finds no body (folded). Only that GET does: it is the read-back
// pipeline.RemoveLegacyManifests makes, whose restore stores the body again.
func foldingSteps(id string) (removed, folded *raceStep) {
	removed = &raceStep{match: isLegacyManifestDelete(id), after: true, run: func(*http.Request) {}}
	folded = &raceStep{match: afterStep(removed, isManifestGet(id)),
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code>` +
				`<Message>cargoship-test 2715: the body went with the legacy copy's</Message></Error>`))
		}}
	return removed, folded
}
