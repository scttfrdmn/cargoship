package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// foldingStore is a bucket whose keys can be folded: with foldKeys, "p//k" and
// "p/k" are one object (as on stores that collapse "//"); with foldBodies, the
// keys are distinct but share one body (as the Substrate emulator stored them
// before v0.136.0, #2142).
type foldingStore struct {
	mu         sync.Mutex
	etags      map[string]string
	bodies     map[string][]byte
	foldKeys   bool
	foldBodies bool
	deleted    []string
	modified   map[string]time.Time // each key's LastModified, when S3 gives one
}

func (f *foldingStore) fold(key string) string {
	for strings.Contains(key, "//") {
		key = strings.ReplaceAll(key, "//", "/")
	}
	return strings.TrimPrefix(key, "/")
}

func (f *foldingStore) metaKey(key string) string {
	if f.foldKeys {
		return f.fold(key)
	}
	return key
}

func (f *foldingStore) bodyKey(key string) string {
	if f.foldKeys || f.foldBodies {
		return f.fold(key)
	}
	return key
}

func (f *foldingStore) put(key, etag string, body []byte) {
	f.etags[f.metaKey(key)] = etag
	f.bodies[f.bodyKey(key)] = body
}

func (f *foldingStore) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	etag, ok := f.etags[f.metaKey(aws.ToString(in.Key))]
	if !ok {
		return nil, &types.NotFound{}
	}
	out := &s3.HeadObjectOutput{ETag: aws.String(etag), ContentLength: aws.Int64(int64(len(f.bodies[f.bodyKey(aws.ToString(in.Key))])))}
	if at, ok := f.modified[f.metaKey(aws.ToString(in.Key))]; ok {
		out.LastModified = aws.Time(at)
	}
	return out, nil
}

func (f *foldingStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.etags[f.metaKey(aws.ToString(in.Key))]; !ok {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(f.bodies[f.bodyKey(aws.ToString(in.Key))]))}, nil
}

func (f *foldingStore) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := aws.ToString(in.Key)
	f.deleted = append(f.deleted, key)
	delete(f.etags, f.metaKey(key))
	delete(f.bodies, f.bodyKey(key))
	return &s3.DeleteObjectOutput{}, nil
}

// TestRemoveLegacyManifests pins #1171: balance --execute on a pre-#1012
// archive left the old manifest at "p//uploads/<id>/", naming the chunks it
// had just deleted.
func TestRemoveLegacyManifests(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	newBody, oldBody := []byte("the rebalanced manifest"), []byte("the old manifest")

	t.Run("S3 keeps the keys apart", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(legacy, "old", oldBody)
		f.put(current, "new", newBody)
		restored := false
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { restored = true; return nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 1 || removed[0] != legacy {
			t.Errorf("removed = %v, want [%s]", removed, legacy)
		}
		if restored {
			t.Error("the stored manifest was intact, yet it was stored again")
		}
		if _, ok := f.etags[current]; !ok {
			t.Error("the current manifest is gone")
		}
	})

	t.Run("a store that folds the keys into one object", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: true}
		f.put(current, "new", newBody)
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { t.Error("restore called"); return nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 0 || len(f.deleted) != 0 {
			t.Errorf("deleted %v: the legacy key IS the current manifest on this store", f.deleted)
		}
	})

	t.Run("a store that shares the bodies", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldBodies: true}
		f.put(legacy, "old", oldBody)
		f.put(current, "new", newBody)
		restored := false
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error {
				restored = true
				f.put(current, "new", newBody)
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 1 {
			t.Errorf("removed = %v", removed)
		}
		if !restored {
			t.Error("deleting the legacy key emptied the stored manifest, and it was not stored again")
		}
	})

	t.Run("no legacy copy", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(current, "new", newBody)
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups", "u1", current,
			func(context.Context) error { t.Error("restore called"); return nil })
		if err != nil || len(removed) != 0 || len(f.deleted) != 0 {
			t.Errorf("removed %v, deleted %v, err %v", removed, f.deleted, err)
		}
	})

	t.Run("the stored manifest is missing", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(legacy, "old", oldBody)
		if _, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { return nil }); err == nil {
			t.Error("removed the legacy manifest with no current one to replace it")
		}
		if len(f.deleted) != 0 {
			t.Errorf("deleted %v", f.deleted)
		}
	})
}

// TestRemoveLegacyManifests_UnlessRestorable pins the #3184 review, round
// 1: with UnlessRestorable(err), a legacy copy is kept, and err returned,
// naming it, before anything is deleted, as the restore that stores the
// manifest again, should the delete take it too, can't run. On a store that
// shares the bodies the delete took it, and the restore, on condition of an
// ETag the caller didn't hold, failed after: the version had no manifest.
// With no legacy copy, nothing is deleted anyway, and err isn't returned.
func TestRemoveLegacyManifests_UnlessRestorable(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	why := errors.New("the write's response gave no ETag")
	for _, copied := range []bool{true, false} {
		t.Run(fmt.Sprintf("a legacy copy %v", copied), func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldBodies: true}
			if copied {
				f.put(legacy, "old", []byte("the old manifest"))
			}
			f.put(current, "new", []byte("the rebalanced manifest"))
			removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
				func(context.Context) error { t.Error("restore called"); return nil }, UnlessRestorable(why))
			if len(removed) != 0 || len(f.deleted) != 0 {
				t.Errorf("removed %v, deleted %v", removed, f.deleted)
			}
			if !copied {
				if err != nil {
					t.Errorf("err = %v, want nil: there is nothing to delete", err)
				}
				return
			}
			if !errors.Is(err, why) {
				t.Fatalf("err = %v, want one wrapping %v", err, why)
			}
			if want := "the legacy manifest " + legacy + " isn't deleted"; !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to say %q", err, want)
			}
			if string(f.bodies[f.bodyKey(current)]) != "the rebalanced manifest" {
				t.Error("the manifest isn't as it was stored")
			}
		})
	}
}

// TestRemoveLegacyManifests_KeepsACopyStoredAfterTheManifest pins #2063
// review round 2, R4: with KeepLegacyCopiesStoredAfter, a legacy copy S3
// stored after the current manifest, or gave no LastModified for, is kept,
// as a release before v0.44.0 may have stored it since, naming chunks no
// other manifest names. One stored before it, or in the same second, is
// removed. Without the option, each is removed, as before.
func TestRemoveLegacyManifests_KeepsACopyStoredAfterTheManifest(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	stored := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		copyAt   *time.Time // nil: S3 gives no LastModified for the copy
		keepOpt  bool
		wantKept bool
	}{
		{name: "stored after the manifest: kept", copyAt: aws.Time(stored.Add(time.Second)), keepOpt: true, wantKept: true},
		{name: "stored in the same second: removed", copyAt: aws.Time(stored), keepOpt: true},
		{name: "stored before the manifest: removed", copyAt: aws.Time(stored.Add(-time.Hour)), keepOpt: true},
		{name: "no LastModified: kept", keepOpt: true, wantKept: true},
		{name: "stored after the manifest, without the option: removed", copyAt: aws.Time(stored.Add(time.Hour))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{},
				modified: map[string]time.Time{current: stored}}
			f.put(legacy, "old", []byte("the old manifest"))
			f.put(current, "new", []byte("the repaired manifest"))
			if tc.copyAt != nil {
				f.modified[legacy] = *tc.copyAt
			}
			var kept []KeptLegacyManifest
			var opts []LegacyRemoveOption
			if tc.keepOpt {
				opts = append(opts, KeepLegacyCopiesStoredAfter(&kept))
			}
			removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
				func(context.Context) error { return nil }, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantKept {
				want := KeptLegacyManifest{Key: legacy, CurrentStored: stored}
				if tc.copyAt != nil {
					want.Stored = *tc.copyAt
				}
				if len(removed) != 0 || len(f.deleted) != 0 {
					t.Errorf("removed %v, deleted %v: the copy is kept", removed, f.deleted)
				}
				if len(kept) != 1 || kept[0] != want {
					t.Errorf("kept = %+v, want [%+v]", kept, want)
				}
				return
			}
			if len(removed) != 1 || removed[0] != legacy {
				t.Errorf("removed = %v, want [%s]", removed, legacy)
			}
			if len(kept) != 0 {
				t.Errorf("kept = %+v, want none", kept)
			}
		})
	}
}

// TestRemoveLegacyManifests_RecordsHowTheManifestWasStored pins #2841, (3):
// with RecordCurrentHead, the HEAD of the current manifest made before
// anything is removed is recorded, so the restore, which runs once the
// removal took that manifest's body, can store it again as S3 reported it
// stored then; asked of the object at restore time, nothing is there to
// show it.
func TestRemoveLegacyManifests_RecordsHowTheManifestWasStored(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldBodies: true}
	f.put(legacy, "old", []byte("the old manifest"))
	f.put(current, "new", []byte("the repaired manifest"))
	var head *s3.HeadObjectOutput
	var atRestore string
	removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
		func(context.Context) error {
			if head != nil {
				atRestore = aws.ToString(head.ETag)
			}
			f.put(current, "new", []byte("the repaired manifest"))
			return nil
		}, RecordCurrentHead(&head))
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 {
		t.Fatalf("removed = %v, want [%s]: the test needs the restore", removed, legacy)
	}
	if atRestore != "new" {
		t.Errorf("the restore found the HEAD before the removal recorded as %q, want the manifest's ETag", atRestore)
	}
}

// TestRemoveLegacyManifests_AnEmptyETagProvesNothing pins the #3184 review,
// rounds 2 and 3. A legacy copy whose HEAD reports current's ETag is
// current, on a store that keeps both keys as one object, and is left
// alone. When a HEAD gave no ETag, "" matched "", so a copy was taken for
// current and left, unsaid (round 2), and then every such key was a copy to
// delete: on a store that folds the keys, and gives no ETag on a HEAD, the
// delete took current, and the restore's If-Match found nothing (round 3).
// An empty ETag proves nothing either way now: a key whose HEAD, or
// current's, gave none is kept, and the error says why, whether or not the
// store keeps the keys apart. With UnlessRestorable it is refused as before.
func TestRemoveLegacyManifests_AnEmptyETagProvesNothing(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	why := errors.New("cargoship-test 3184: the write's response gave no ETag")
	for _, tc := range []struct {
		name               string
		foldKeys           bool
		currentTag, oldTag string // what each HEAD gives
		unrestorable       error
	}{
		{"one object, no ETag, unrestorable", true, "", "", why},
		{"two objects, no ETag, unrestorable", false, "", "", why},
		{"one object, no ETag", true, "", "", nil},
		{"two objects, no ETag", false, "", "", nil},
		{"two objects, none for current", false, "", "old", nil},
		{"two objects, none for the copy", false, "new", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: tc.foldKeys}
			if !tc.foldKeys {
				f.put(legacy, tc.oldTag, []byte("the old manifest"))
			}
			f.put(current, tc.currentTag, []byte("the rebalanced manifest"))
			restored := false
			removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
				func(context.Context) error { restored = true; return nil }, UnlessRestorable(tc.unrestorable))
			switch {
			case tc.unrestorable != nil && !errors.Is(err, why):
				t.Errorf("err = %v, want the copy refused, wrapping %v", err, why)
			case tc.unrestorable == nil && (err == nil || !strings.Contains(err.Error(), "the store gave no ETag")):
				t.Errorf("err = %v, want the key kept, as the store gave no ETag to tell it from %s", err, current)
			}
			if len(removed) != 0 || len(f.deleted) != 0 || restored {
				t.Errorf("removed %v, deleted %v, restored %v: nothing is deleted", removed, f.deleted, restored)
			}
			if _, ok := f.etags[f.metaKey(current)]; !ok {
				t.Error("the current manifest is gone")
			}
		})
	}
}

// TestLegacyManifestCopies_DeletesNothing pins the #3184 review, round 2,
// 3: LegacyManifestCopies names the copies RemoveLegacyManifests would
// delete, by the same rules, and deletes none, so a dry run can say what a
// run keeps. A copy that is current, by ETags given and equal, isn't one; a
// copy S3 stored after current, with KeepLegacyCopiesStoredAfter, is kept.
func TestLegacyManifestCopies_DeletesNothing(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	stored := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		etag       string // the copy's, current's is "cur"
		foldKeys   bool
		copyStored time.Time
		want, kept int
	}{
		{"another object", "old", false, stored.Add(-time.Hour), 1, 0},
		{"one object", "cur", true, stored, 0, 0},
		{"no ETag", "", false, stored.Add(-time.Hour), 1, 0},
		{"stored after current", "old", false, stored.Add(time.Hour), 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: tc.foldKeys,
				modified: map[string]time.Time{}}
			f.put(legacy, tc.etag, []byte("the old manifest"))
			f.modified[f.metaKey(legacy)] = tc.copyStored
			f.put(current, "cur", []byte("the rebalanced manifest"))
			f.modified[f.metaKey(current)] = stored
			if tc.etag == "" {
				f.etags[f.metaKey(current)] = ""
			}
			var kept []KeptLegacyManifest
			copies, err := LegacyManifestCopies(context.Background(), f, "b", "backups/", "u1", current,
				KeepLegacyCopiesStoredAfter(&kept))
			if err != nil {
				t.Fatal(err)
			}
			if len(copies) != tc.want || len(kept) != tc.kept {
				t.Errorf("copies %v, kept %v; want %d and %d", copies, kept, tc.want, tc.kept)
			}
			if len(f.deleted) != 0 {
				t.Errorf("deleted %v", f.deleted)
			}
		})
	}
}
