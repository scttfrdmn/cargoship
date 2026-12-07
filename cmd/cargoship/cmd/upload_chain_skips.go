package cmd

import (
	"context"
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainSkipsStored returns an error when a data object of a file plan skipped
// on the word of a version before prev (plan.fromChain) isn't stored under
// bucket/prefix, at the key a read of the merged chain finds it at or one of
// its alternates, and nil when every one is (#1805 review round 2). The
// objects are found as delete finds them (existingObjects): one listing of
// each upload root they are under.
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
	found, _, err := existingObjects(ctx, client, bucket, prefix, keys, nil)
	if err != nil {
		return fmt.Errorf("the data objects of the files they hold can't be listed: %w", err)
	}
	for _, o := range objects {
		stored := false
		for _, k := range append([]string{o.key}, o.alts...) {
			_, ok := found[k]
			stored = stored || ok
		}
		if !stored {
			return fmt.Errorf("s3://%s/%s, the data object of %s, isn't stored, as a `cargoship delete` interrupted "+
				"before it removed the manifest leaves it", bucket, o.key, o.file)
		}
	}
	return nil
}
