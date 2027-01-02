package manifestcache

import (
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// TestRecords_RequiredSetsArePinnedToTheirSchema pins #3170 review, finding
// 2: the keys every record of the cache records change only with a step of
// its schema version. A read takes a record without one for one it can't
// use, so a field a later release adds without omitempty would lose every
// pending version an earlier release recorded.
func TestRecords_RequiredSetsArePinnedToTheirSchema(t *testing.T) {
	for _, tc := range []struct {
		name, schemaName string
		v                any
		schema           int
	}{
		{"entry", "manifestcache.SchemaVersion", &Entry{}, SchemaVersion},
		{"pending", "manifestcache.PendingSchema", &pendingFile{}, PendingSchema},
		{"last_scan", "manifestcache.LastScanSchema", &lastScanFile{}, LastScanSchema},
		{"rewrites", "manifestcache.RewritesSchema", &rewritesFile{}, RewritesSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jsonkeystest.RequiredSetPinned(t, tc.v, tc.schemaName, tc.schema, "testdata/required/"+tc.name+".golden")
		})
	}
}
