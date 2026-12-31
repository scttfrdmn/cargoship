package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDeleteAndPruneHelp_SayWhatTheCheckAfterTheirDeletesDoes pins #3156:
// since #3139, delete and dataset prune list the manifests under the prefix
// again once their deletes are done, and exit 1 naming each version stored
// meanwhile that needs what they removed, or saying they couldn't confirm
// that none does. Their help described only the checks before the deletes.
// It says what the check names, what its exit 1 means, what it can't see
// until the fence of #3112, and where the recovery steps are.
func TestDeleteAndPruneHelp_SayWhatTheCheckAfterTheirDeletesDoes(t *testing.T) {
	for name, long := range map[string]string{"delete": NewDeleteCmd().Long, "dataset prune": newDatasetPruneCmd().Long} {
		flat := strings.Join(strings.Fields(long), " ")
		for _, want := range []string{
			"Once its deletes are done, whether each succeeded or not, it lists the manifests under the prefix " +
				"again, final and partial,",
			"and exits 1 naming each version or interrupted upload stored, or stored again, since its last " +
				"check before the deletes that builds on a version whose manifest it removed, or reads an object " +
				"it sent a delete of",
			"It exits 1 too, with \"couldn't confirm that no version needs what it removed\", when it can't read " +
				"one, or a version its chain names, or the listing fails, or when anything is left of an " +
				"interrupted upload whose partial manifest went meanwhile, or what is left can't be listed.",
			"It can't see one stored after that listing: nothing keeps one from being stored while it runs until " +
				"the fence of https://github.com/scttfrdmn/cargoship/issues/3112, so until then don't run it on a " +
				"dataset while a sync, an upload, a resume or a balance writes to it.",
			"https://cargoship.app/reference/recovery#delete-or-prune-a-version-stored-while-it-ran-may-not-restore",
		} {
			assert.Contains(t, flat, want, name)
		}
	}
}
