package manifest

import (
	"context"
	"time"
)

// JudgeStored judges data object key, stored as enc on date stored, as a read
// of it judges it (GetObject), without reading it (#2148). A restore's
// pre-flight judges this way each archived object it would pay to retrieve,
// and each in GLACIER_IR or an IA class, whose read S3 bills (#2458), with
// what the object's HEAD found: it had requested, paid for and waited on the
// retrieval of objects whose reads the guard then refused, and priced and
// read the others.
//
// It records the refusal, or the note, the read would, and returns the
// refusal, nil when there is none. With FailReads, a later read of key fails
// with that refusal and sends no request, as the object it refused isn't
// retrieved: the files it holds fail with the guard's reason, not with S3's
// for an archived object.
func (g *ManifestStorageGuard) JudgeStored(ctx context.Context, key string, enc ObjectEncryption, stored time.Time) error {
	err := g.readCheck(enc)(ctx, key, enc, stored)
	if err != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.prejudged == nil {
			g.prejudged = map[string]error{}
		}
		g.prejudged[key] = err
	}
	return err
}

// Withhold makes a later read of data object key fail with err, and send no
// request, when the guard fails reads (FailReads), as a read of one
// JudgeStored refused does. It isn't a refusal of a manifest: Err doesn't
// report it. A job's download withholds a read S3 bills that its restore
// didn't price (#2465 review, N1): the read would spend past the
// --max-restore-cost the restore applied.
func (g *ManifestStorageGuard) Withhold(key string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.prejudged == nil {
		g.prejudged = map[string]error{}
	}
	g.prejudged[key] = err
}

// readCheck is the check a read of a data object stored as enc takes:
// check for data under a KMS key, checkSealed for data outside KMS. GetObject
// and JudgeStored both take it, so the pre-flight judges an object as its
// read would (#2454 review, N4).
func (g *ManifestStorageGuard) readCheck(enc ObjectEncryption) func(context.Context, string, ObjectEncryption, time.Time) error {
	if enc.KMS() {
		return g.check
	}
	return g.checkSealed
}

// prejudgedRefusal is what JudgeStored refused for key, when the guard fails
// reads (FailReads), and nil otherwise.
func (g *ManifestStorageGuard) prejudgedRefusal(key string) error {
	if !g.failReads {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.prejudged[key]
}
