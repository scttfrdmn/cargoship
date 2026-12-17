//go:build integration

package cmd

import (
	"context"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootedListingRole2492 is fleetRoleS3's write-only role, with read nil,
// that may list "/"+writerPrefix+"/" too: where a release before v0.44.0
// stored an upload to s3://b//writerPrefix (#2132).
func rootedListingRole2492(base *s3.Client, writerPrefix string) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("rootedListingRole", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput,
		middleware.Metadata, error) {
		var denied bool
		switch params := in.Parameters.(type) {
		case *s3.ListObjectsV2Input:
			at := aws.ToString(params.Prefix)
			denied = !strings.HasPrefix(at, writerPrefix+"/") && !strings.HasPrefix(at, "/"+writerPrefix+"/")
		case *s3.GetObjectInput, *s3.HeadObjectInput:
			denied = true
		}
		if denied {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_ARootedAncestorIsNotCalledDeletedOrLost pins #2492. A
// write-only writer's cycle builds on its manifest cache entry. The dataset
// it records reads a.txt from v1, an older version, held rooted: its objects
// are under /writers/w1/uploads/<v1>/, where a release before v0.44.0, or a
// resume before v0.44.0, stored them. The cycle stores a full version, as
// #2141 decided. But it said why wrongly:
//   - with v1's manifest there too, #1643's check found nothing of v1 under
//     the prefix, and said it was deleted;
//   - with only its files there, #2233's check found its data missing, and
//     said it was lost.
//
// Its data is intact, and still billed. The cycle now looks where the
// release stored it, and says that v1 is held rooted, why a version built on
// it wouldn't restore, and that it stays stored and billed until it is
// moved or deleted. A role that can't list there gets the old reason, which
// now says the version may be held rooted there instead.
func TestRunOneSync_ARootedAncestorIsNotCalledDeletedOrLost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest bool // v1's manifest is held rooted too, not only its data
		listable bool // the role may list where the release stored it
	}{
		{"its manifest and data held rooted", true, true},
		{"its data held rooted", false, true},
		{"its manifest and data held rooted, where the role can't list", true, false},
		{"its data held rooted, where the role can't list", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test 2492 a\n", "b.txt": "cargoship-test 2492 b\n"}
			src := writeSourceTree(t, want)
			client := fleetRoleS3(e.s3, "writers/w1", nil)
			if tc.listable {
				client = rootedListingRole2492(e.s3, "writers/w1")
			}
			p := fleetCycleParams(t, e, src, client)
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := res.Result.UploadID
			want["b.txt"] = "cargoship-test 2492 b, changed\n"
			touchFile(t, src, "b.txt", want["b.txt"], time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			require.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "v2 builds on v1, and reads a.txt from it")

			e.rootUpload(t, p.prefix, v1)
			if tc.manifest {
				for _, k := range e.keys(t, p.prefix+"/uploads/"+v1) {
					e.rootObject(t, k)
				}
				require.Empty(t, e.keys(t, p.prefix+"/uploads/"+v1), "nothing of v1 is left under the prefix")
			}
			want["c.txt"] = "cargoship-test 2492 c\n"
			touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-time.Hour))

			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			var ss fleet.SourceStatus
			recordCycleResult(&ss, res, time.Now())
			t.Log(ss.Warning)
			assert.Equal(t, manifest.SyncTypeFull, ss.SyncType, "it stores a full version, as #2141 decided")
			assert.Contains(t, ss.Warning, "upload "+v1)
			assert.Contains(t, ss.Warning, "s3://"+e.bucket+"//"+p.prefix+"/uploads/"+v1+"/",
				"it names where v1 is held rooted")
			assert.Contains(t, ss.Warning, "uploads every file again as a full version")
			if !tc.listable {
				assert.Contains(t, ss.Warning, "which this writer's role can't list", "it can't tell, and says so")
				// The #2526 review, N2: held rooted, it would restore; N3:
				// that cause is a sentence of its own.
				assert.Contains(t, ss.Warning, "may not restore")
				assert.NotContains(t, ss.Warning, "doesn't restore")
				assert.NotContains(t, ss.Warning, "don't restore")
				assert.Contains(t, ss.Warning, ". Or upload "+v1+" is held rooted under s3://")
				return
			}
			for _, wrong := range []string{"(deleted, as", "no longer in s3://", "don't restore:",
				"removing a version's objects outside CargoShip"} {
				assert.NotContains(t, ss.Warning, wrong, "v1 is neither deleted nor lost")
			}
			assert.Contains(t, ss.Warning, "held rooted")
			// The #2526 review, N3: with its manifest under the prefix, only
			// its data objects are held rooted.
			if tc.manifest {
				assert.Contains(t, ss.Warning, "not deleted or lost: its objects are under s3://")
			} else {
				assert.Contains(t, ss.Warning, "not deleted or lost: its data objects are under s3://")
			}
			assert.Contains(t, ss.Warning, "#2141")
			assert.Contains(t, ss.Warning, "stays stored, and billed, until it is moved to s3://"+e.bucket+"/"+
				p.prefix+"/uploads/"+v1+"/ or deleted")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_ADeletedAncestorBesideARootedOneIsNamedApart is #2492's
// check of a dataset that reads files from two older versions: v1, held
// rooted, and v2, deleted, whole or its data only. The cycle stores a full
// version, says v2 is deleted, or its data lost, and says v1 is held rooted,
// not deleted, and stays stored and billed.
func TestRunOneSync_ADeletedAncestorBesideARootedOneIsNamedApart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest bool   // v1's manifest is held rooted, and v2's deleted, as well as their data
		v2       string // what the warning says of v2
	}{
		{"their manifests too", true, " (deleted, as"},
		{"their data only", false, "don't restore: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test 2492 a\n", "b.txt": "cargoship-test 2492 b\n"}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, rootedListingRole2492(e.s3, "writers/w1"))
			var ids []string
			for _, name := range []string{"", "b.txt", "c.txt"} {
				if name != "" {
					want[name] = "cargoship-test 2492 " + name + ", changed\n"
					touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
				}
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				require.False(t, res.NoChanges)
				ids = append(ids, res.Result.UploadID)
			}
			v1, v2 := ids[0], ids[1]
			e.rootUpload(t, p.prefix, v1)
			if tc.manifest {
				for _, k := range e.keys(t, p.prefix+"/uploads/"+v1) {
					e.rootObject(t, k)
				}
				e.deleteKeys(t, e.keys(t, p.prefix+"/uploads/"+v2)...)
			} else {
				e.deleteKeys(t, e.dataObjectsOf(t, p.prefix, v2)...)
			}
			want["d.txt"] = "cargoship-test 2492 d\n"
			touchFile(t, src, "d.txt", want["d.txt"], time.Now().Add(-time.Hour))

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Log(res.ParentWarning)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
			assert.Contains(t, res.ParentWarning, tc.v2)
			if tc.manifest {
				assert.Contains(t, res.ParentWarning, "reads files from upload "+v2+", which is no longer in")
			} else {
				assert.Contains(t, res.ParentWarning, "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2+"/")
			}
			assert.Contains(t, res.ParentWarning, "It also reads files from upload "+v1+", which is held rooted, "+
				"not deleted")
			assert.Contains(t, res.ParentWarning, "Upload "+v1+" stays stored, and billed")
			assert.NotContains(t, res.ParentWarning, "upload "+v1+", which is no longer in")
			assert.NotContains(t, res.ParentWarning, "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v1+"/files/",
				"none of v1's objects is called lost")
		})
	}
}

// TestRunOneSync_AnAncestorWithNoManifestLeftIsCalledDeleted pins the
// #2526 review's I1. The dataset a write-only writer's cycle builds on
// reads a.txt from v1, nothing of which is left under the prefix, and it
// was called held rooted, "not deleted or lost", when any object of it was
// under its rooted root: a stray one, or its data, held rooted, once its
// manifest, all of it left under the prefix, was removed (`aws s3 rm
// --recursive`, or a lifecycle rule). With no manifest of v1 anywhere, it
// doesn't restore, nor does any version that reads files from it, and
// #2472's delete takes such objects for an orphan's. It is called deleted,
// as before #2492, and the objects left are named, as billed.
func TestRunOneSync_AnAncestorWithNoManifestLeftIsCalledDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, e *uploadEmulator, prefix, v1 string)
	}{
		{"a stray object under its rooted root", func(t *testing.T, e *uploadEmulator, prefix, v1 string) {
			e.deleteKeys(t, e.keys(t, prefix+"/uploads/"+v1)...)
			e.putObject(t, "/"+prefix+"/uploads/"+v1+"/files/stray", "cargoship-test 2526 stray\n")
		}},
		{"its data held rooted, its manifest removed since", func(t *testing.T, e *uploadEmulator, prefix, v1 string) {
			e.rootUpload(t, prefix, v1)
			e.deleteKeys(t, e.keys(t, prefix+"/uploads/"+v1)...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test 2526 a\n", "b.txt": "cargoship-test 2526 b\n"}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, rootedListingRole2492(e.s3, "writers/w1"))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := res.Result.UploadID
			touchFile(t, src, "b.txt", "cargoship-test 2526 b, changed\n", time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "v2 builds on v1, and reads a.txt from it")

			tc.leave(t, e, p.prefix, v1)
			require.Empty(t, e.keys(t, p.prefix+"/uploads/"+v1), "nothing of v1 is left under the prefix")
			require.NotEmpty(t, e.keys(t, "/"+p.prefix+"/uploads/"+v1), "objects of it are under its rooted root")
			touchFile(t, src, "c.txt", "cargoship-test 2526 c\n", time.Now().Add(-time.Hour))

			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			var ss fleet.SourceStatus
			recordCycleResult(&ss, res, time.Now())
			t.Log(ss.Warning)
			assert.Equal(t, manifest.SyncTypeFull, ss.SyncType)
			assert.Contains(t, ss.Warning, "reads files from upload "+v1+", which is no longer in s3://"+e.bucket+"/"+
				p.prefix+" (deleted, as `cargoship delete --allow-dependents`")
			assert.Contains(t, ss.Warning, "so the dataset as cached doesn't restore")
			assert.NotContains(t, ss.Warning, "held rooted, not deleted or lost", "no manifest of v1 is left")
			assert.NotContains(t, ss.Warning, "until it is moved to")
			assert.Contains(t, ss.Warning, "Objects of upload "+v1+" are still under s3://"+e.bucket+"//"+p.prefix+
				"/uploads/"+v1+"/, with no manifest that names them: they restore nothing, and are billed")
		})
	}
}

// TestRunOneSync_AnAncestorPartlyLostIsntCalledHeldRooted pins the #2526
// review's N1. v1 holds a.txt, b.txt and c.txt, and v2 changes b.txt, so
// the dataset a write-only writer's cycle builds on reads a.txt and c.txt
// from v1. a.txt's object is held rooted, and c.txt's is gone from both
// spellings. The warning named c.txt's object lost, and then said v1 "is
// held rooted, not deleted or lost". It names c.txt's object lost, and
// doesn't call v1 held rooted.
func TestRunOneSync_AnAncestorPartlyLostIsntCalledHeldRooted(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"a.txt": "cargoship-test 2526 a\n", "b.txt": "cargoship-test 2526 b\n",
		"c.txt": "cargoship-test 2526 c\n"}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, rootedListingRole2492(e.s3, "writers/w1"))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	touchFile(t, src, "b.txt", "cargoship-test 2526 b, changed\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "v2 builds on v1, and reads a.txt and c.txt from it")

	var a, c string
	for _, k := range e.dataObjectsOf(t, p.prefix, v1) {
		switch path.Base(k) {
		case "a.txt":
			a = k
		case "c.txt":
			c = k
		}
	}
	require.NotEmpty(t, a, "a.txt is an object of its own")
	require.NotEmpty(t, c, "c.txt is an object of its own")
	e.rootObject(t, a)
	e.deleteKeys(t, c)
	touchFile(t, src, "d.txt", "cargoship-test 2526 d\n", time.Now().Add(-time.Hour))

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Log(res.ParentWarning)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, res.ParentWarning, "1 of those objects are no longer in s3://"+e.bucket+"/"+p.prefix+
		" (s3://"+e.bucket+"/"+c+" among them)")
	assert.Contains(t, res.ParentWarning, "don't restore: "+strconv.Quote(filepath.Join(src, "c.txt")))
	assert.NotContains(t, res.ParentWarning, "held rooted, not deleted or lost", "v1 is partly lost")
	assert.NotContains(t, res.ParentWarning, "until it is moved to")
}
