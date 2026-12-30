package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRow3071 is an upload ID that holds a newline and the start of a row,
// as anyone who may store objects under a prefix can record one in a
// manifest: written as it is, its second half passes for a line of its own.
const fakeRow3071 = "nl\n  [2] evil\tx\x1b[2J"

// escaped3071 is fakeRow3071 on one line, as termsafe.Line writes it.
const escaped3071 = `nl\n  [2] evil\tx\x1b[2J`

// TestChainErrors_AnIDAManifestRecordsStaysOnItsLine pins #3071's second
// half. The errors of a version chain name the IDs and datasets its
// manifests record, and the ID of a version whose fetch failed, in an
// error a fetcher wrote. Each such error, whoever prints it (delete's
// judgment, restore, prune, sync), writes them on one line, escaped, and
// still unwraps to what it wraps, with the IDs as recorded in its fields.
func TestChainErrors_AnIDAManifestRecordsStaysOnItsLine(t *testing.T) {
	id := func(p string) string { return p + "-" + fakeRow3071 }
	esc := func(p string) string { return p + "-" + escaped3071 }
	ctx := context.Background()
	gone := errors.New("not stored")
	head := &Manifest{UploadID: "v2", DatasetID: "ds", PreviousManifestID: id("v1")}
	for _, tc := range []struct {
		site  string
		err   func() error
		rows  []string
		check func(t *testing.T, err error)
	}{
		{"a chain that links into another dataset", func() error {
			return &ChainDatasetMismatchError{UploadID: id("v2"), Dataset: id("ds"), Parent: id("v1"),
				ParentDataset: id("other")}
		}, []string{"upload " + esc("v2") + " names upload " + esc("v1") + " as the version before it, but " + esc("v1") +
			" records dataset " + esc("other"), "on record " + esc("ds") + ".", "of its uploads/" + esc("v2") + " URL"},
			func(t *testing.T, err error) {
				var e *ChainDatasetMismatchError
				require.ErrorAs(t, err, &e)
				assert.Equal(t, id("v1"), e.Parent, "the field keeps the ID as recorded")
			}},
		{"a version whose fetch failed", func() error {
			_, err := ResolveChain(ctx, head, func(_ context.Context, prev string) (*Manifest, error) {
				return nil, fmt.Errorf("manifest %s not found under this prefix: %w", prev, gone)
			})
			return err
		}, []string{"fetch ancestor ", ": manifest " + esc("v1") + " not found under this prefix: not stored"},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, gone, "it still wraps the fetch's error") }},
		{"a version that records another upload ID", func() error {
			_, err := ResolveChain(ctx, head, func(context.Context, string) (*Manifest, error) {
				return &Manifest{UploadID: id("copy"), DatasetID: "ds"}, nil
			})
			return err
		}, []string{"records upload ID " + esc("copy") + ", so it is a copy or a move of upload " + esc("copy")},
			func(t *testing.T, err error) {
				var e *UploadIDMismatchError
				require.ErrorAs(t, err, &e)
				assert.Equal(t, id("copy"), e.Recorded, "the field keeps the ID as recorded")
			}},
		{"a version of another dataset, through the chain", func() error {
			_, err := ResolveChain(ctx, head, func(context.Context, string) (*Manifest, error) {
				return &Manifest{UploadID: id("v1"), DatasetID: id("other")}, nil
			})
			return err
		}, []string{"names upload " + esc("v1") + " as the version before it", "records dataset " + esc("other")},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrChainDatasetMismatch) }},
		{"a manifest read as another upload", func() error {
			return &UploadIDMismatchError{Requested: id("asked"), Recorded: id("copy"), Location: "s3://b/p/uploads/" + id("asked")}
		}, []string{"refusing to read upload " + esc("asked") + ": its manifest (s3://b/p/uploads/" + esc("asked") +
			") records upload ID " + esc("copy")}, nil},
		{"a kept version whose chain can't be resolved", func() error {
			kept := &Manifest{UploadID: id("k"), PreviousManifestID: "p1"}
			_, _, err := compactions(ctx, []*Manifest{kept}, []*Manifest{{UploadID: "p1"}},
				func(context.Context, string) (*Manifest, error) { return nil, gone })
			return err
		}, []string{"resolve chain of kept version " + esc("k") + ": "},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, gone) }},
	} {
		t.Run(tc.site, func(t *testing.T) {
			err := tc.err()
			require.Error(t, err)
			msg := err.Error()
			assert.NotContains(t, msg, "\n", "one line")
			assert.NotContains(t, msg, "\x1b", "no control character reaches the terminal")
			for _, row := range tc.rows {
				assert.Contains(t, msg, row)
			}
			for _, l := range strings.Split(msg, "\n") {
				assert.False(t, strings.HasPrefix(strings.TrimSpace(l), "[2] evil"), "a line of the ID's own: %q", l)
			}
			if tc.check != nil {
				tc.check(t, err)
			}
		})
	}
}
