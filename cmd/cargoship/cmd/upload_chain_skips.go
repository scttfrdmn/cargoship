package cmd

import (
	"context"
	"fmt"
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainSkipsStored returns an error when a data object of a file plan skipped
// on the word of a version before prev (plan.fromChain) isn't stored under
// bucket/prefix, at the key a read of the merged chain finds it at or one of
// its alternates, and nil when every one is (#1805 review round 2). The
// objects are found by a listing made now (chainObjectsStored, #2298): one
// listing of the uploads tree their roots are in, and of the legacy tree
// beside it. A *chainObjectsMissingError names every
// object that isn't stored (#1818 review round 3), so a warning can name the
// paths no stored copy of remains.
func chainSkipsStored(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, plan *incrementalPlan) error {
	type object struct {
		file, key string
		alts      []string
	}
	at := manifest.NewObjectKeys(plan.effective, prefix)
	objects := make([]object, 0, len(plan.fromChain))
	var keys []string
	for _, f := range plan.fromChain {
		if f.S3Key == "" {
			return fmt.Errorf("%s, which a version before upload %s records, names no data object", f.Path, plan.prevUploadID)
		}
		o := object{file: f.Path, key: at.Key(f.S3Key)}
		o.alts = at.Alternates(o.key)
		objects = append(objects, o)
		keys = append(keys, o.key)
		keys = append(keys, o.alts...)
	}
	found, err := chainObjectsStored(ctx, client, bucket, prefix, keys) // #2298
	if err != nil {
		return fmt.Errorf("the data objects of the files they hold can't be listed: %w", err)
	}
	missing := &chainObjectsMissingError{bucket: bucket}
	for _, o := range objects {
		stored := false
		for _, k := range append([]string{o.key}, o.alts...) {
			_, ok := found[k]
			stored = stored || ok
		}
		if !stored {
			missing.keys = append(missing.keys, o.key)
			missing.files = append(missing.files, o.file)
		}
	}
	if len(missing.files) > 0 {
		return missing
	}
	return nil
}

// chainObjectsMissingError is chainSkipsStored's error when data objects
// aren't stored: keys are those objects, and files the paths whose they are,
// in the plan's order.
type chainObjectsMissingError struct {
	bucket      string
	keys, files []string
}

// Error names the first object that isn't stored, and counts the rest.
func (e *chainObjectsMissingError) Error() string {
	s := fmt.Sprintf("s3://%s/%s, the data object of %s, isn't stored, as a `cargoship delete` interrupted "+
		"before it removed the manifest leaves it", e.bucket, e.keys[0], e.files[0])
	if n := len(e.files) - 1; n > 0 {
		s += fmt.Sprintf(", and neither are the data objects of %d more file(s)", n)
	}
	return s
}

// lacks reports whether the data object of the file at path is one that isn't stored.
func (e *chainObjectsMissingError) lacks(path string) bool {
	return slices.Contains(e.files, path)
}

// without returns e without the objects of the files paths holds, or nil
// when none is left (#1818 review round 4).
func (e *chainObjectsMissingError) without(paths map[string]bool) *chainObjectsMissingError {
	rest := &chainObjectsMissingError{bucket: e.bucket}
	for i, f := range e.files {
		if !paths[f] {
			rest.keys = append(rest.keys, e.keys[i])
			rest.files = append(rest.files, f)
		}
	}
	if len(rest.files) == 0 {
		return nil
	}
	return rest
}
