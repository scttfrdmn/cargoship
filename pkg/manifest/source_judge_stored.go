package manifest

import (
	"context"
	"time"
)

// JudgeStored judges data object key, stored as enc on date stored, as a read
// of it judges it (GetObject), without reading it (#2148). A restore's
// pre-flight judges this way each archived object it would pay to retrieve,
// with what the object's HEAD found: it had requested, paid for and waited
// on the retrieval of objects whose reads the guard then refused.
//
// It records the refusal, or the note, the read would, and returns the
// refusal, nil when there is none. With FailReads, a later read of key fails
// with that refusal and sends no request, as the object it refused isn't
// retrieved: the files it holds fail with the guard's reason, not with S3's
// for an archived object.
func (g *ManifestStorageGuard) JudgeStored(ctx context.Context, key string, enc ObjectEncryption, stored time.Time) error {
	check := g.check
	if !enc.KMS() {
		check = g.checkSealed
	}
	err := check(ctx, key, enc, stored)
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
