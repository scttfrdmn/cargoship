package manifest

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// DeleteAPI is the DeleteObjects call, and the HEAD by which DeleteConfirmed
// checks a key its answer doesn't confirm; *s3.Client satisfies it.
type DeleteAPI interface {
	DeleteObjects(ctx context.Context, in *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// DeleteBatch is the most keys one DeleteObjects request takes.
const DeleteBatch = 1000

// NotConfirmed is the code of a per-key error DeleteConfirmed reports for a
// key the DeleteObjects answer lists neither as deleted nor as refused, and
// that S3 still stores, or whose HEAD failed (#2015).
const NotConfirmed = "NotConfirmed"

// DeleteConfirmed deletes keys with DeleteObjects, DeleteBatch per request,
// and returns the keys it confirmed deleted, in order, and the per-key
// errors: those the answers listed, and a NotConfirmed one of its own for
// each key it couldn't confirm. A request that fails outright stops it with
// err, and what the batches before it confirmed and failed; DeleteCause is
// that request's error. progress, when set, is called after each batch with
// the count confirmed so far. Of failed, Unconfirmed is the error of each
// key sent that isn't confirmed.
//
// #2015: each key's result is asked for, and a key counts as deleted only
// when the answer lists it so. In Quiet mode the answer listed only the keys
// S3 couldn't delete, so a key in neither list read as deleted: an endpoint
// that answered 200 with nothing, and deleted nothing, read as one that
// deleted every key.
//
// #2035 review, M1: and the answer's keys aren't always the keys sent. XML
// reads a raw CR as an LF, so a direct upload's "Icon\r" came back as
// "Icon\n", and an answer with a character XML can't carry, such as U+0001,
// can't be read at all; each such delete failed every run, of keys S3 had
// deleted. So a key the answer lists neither as deleted nor as refused is
// HEADed (keyGone), and one S3 no longer stores is deleted; a 2xx answer
// that can't be read HEADs each key of its batch. A key still stored, or
// whose HEAD fails, is a per-key error (NotConfirmed), as a refused one is.
// A key may then have two errors in failed (UnconfirmedCount).
//
// #2035 review round 3: the keys confirmed are returned as each is, not
// inferred from the count after: a refusal XML misread can name a key of
// another batch, and that key read as refused, and another as confirmed.
func DeleteConfirmed(ctx context.Context, client DeleteAPI, bucket string, keys []string,
	progress func(confirmed int)) (confirmed []string, failed []types.Error, err error) {
	for i := 0; i < len(keys); i += DeleteBatch {
		end := min(i+DeleteBatch, len(keys))
		objects := make([]types.ObjectIdentifier, 0, end-i)
		for _, key := range keys[i:end] {
			objects = append(objects, types.ObjectIdentifier{Key: aws.String(key)})
		}
		out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(false)}, // each key's result comes back
		})
		// The SDK gives a DeserializationError for an answer it can't read,
		// of a 2xx status or an error one alike: one of a 500 cut short is
		// one too. Only a 2xx one's keys are HEADed (#2035 review round 2,
		// L1); an error answer, read or not, stops the batch, as a failed
		// request does, so a throttled batch isn't HEADed key by key. A 2xx
		// answer cut short inside its root element is a DeserializationError,
		// so its keys are HEADed; one cut short before its root element is
		// read is a failed request to the SDK (unexpected EOF), so it stops
		// the batch (#2035 review round 3).
		unread := ""
		var undecoded *smithy.DeserializationError
		switch {
		case errors.As(err, &undecoded) && answered2xx(err):
			unread = fmt.Sprintf("the answer to its DeleteObjects couldn't be read (%v)", undecoded.Err)
			out = &s3.DeleteObjectsOutput{}
		case err != nil:
			return confirmed, failed, fmt.Errorf("delete batch %d-%d: %w", i, end, err)
		}
		gone := make(map[string]bool, len(out.Deleted))
		for _, d := range out.Deleted {
			gone[aws.ToString(d.Key)] = true
		}
		refused := make(map[string]types.Error, len(out.Errors))
		for _, e := range out.Errors {
			refused[aws.ToString(e.Key)] = e
		}
		for _, key := range keys[i:end] {
			if e, ok := refused[key]; ok {
				failed = append(failed, e)
				delete(refused, key)
				continue
			}
			if gone[key] {
				confirmed = append(confirmed, key)
				continue
			}
			why := unread
			if why == "" {
				why = "the answer to its DeleteObjects doesn't list it as deleted"
			}
			ok, err := keyGone(ctx, client, bucket, key)
			switch {
			case ok:
				confirmed = append(confirmed, key)
				continue
			case err != nil:
				why += fmt.Sprintf(", and a HEAD of it failed (%v), so its delete isn't confirmed", err)
			default:
				why += ", and it is still stored, so its delete isn't confirmed"
			}
			failed = append(failed, types.Error{Key: aws.String(key), Code: aws.String(NotConfirmed), Message: aws.String(why)})
		}
		// An error whose key isn't one sent, as XML read it, is the error of
		// a key the loop above HEADed: reported as it came, it is named too.
		for _, e := range out.Errors {
			if _, left := refused[aws.ToString(e.Key)]; left {
				failed = append(failed, e)
			}
		}
		if progress != nil {
			progress(len(confirmed))
		}
	}
	return confirmed, failed, nil
}

// answered2xx reports whether err, a request's error, came with an answer of
// a 2xx status.
func answered2xx(err error) bool {
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() >= 200 && re.HTTPStatusCode() < 300
}

// keyGone reports, with a HEAD, whether S3 no longer stores key in bucket.
func keyGone(ctx context.Context, client DeleteAPI, bucket, key string) (bool, error) {
	_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case err == nil:
		return false, nil
	case isNotFound(err):
		return true, nil
	}
	return false, err
}

// UnconfirmedCount is how many of keys, the keys sent to DeleteConfirmed,
// it didn't confirm deleted (confirmed) and failed holds an error of, each
// counted once: len(Unconfirmed(keys, confirmed, failed)).
func UnconfirmedCount(keys, confirmed []string, failed []types.Error) int {
	return len(Unconfirmed(keys, confirmed, failed))
}

// Unconfirmed is, of failed, the first error of each of keys, the keys sent
// to DeleteConfirmed, that it didn't confirm deleted (confirmed), in the
// order failed holds them. failed may hold two errors of one key: a refusal
// whose key XML misread, "Icon\n" for "Icon\r", is no key sent, and the key
// sent has its own (#2035 review round 2, L2). That refusal may name a key
// sent in another batch, a real "Icon\n", deleted, which is confirmed; and
// one whose key sent is gone names no key left, so a delete with no key left
// isn't a failure (round 3, Low 2).
func Unconfirmed(keys, confirmed []string, failed []types.Error) []types.Error {
	left := make(map[string]bool, len(keys))
	for _, k := range keys {
		left[k] = true
	}
	for _, k := range confirmed {
		delete(left, k)
	}
	var errs []types.Error
	for _, e := range failed {
		if k := aws.ToString(e.Key); left[k] {
			errs = append(errs, e)
			delete(left, k)
		}
	}
	return errs
}

// DeleteCause is the error of the request a DeleteConfirmed err names its
// batch for, or err itself when it wraps none.
func DeleteCause(err error) error {
	if cause := errors.Unwrap(err); cause != nil {
		return cause
	}
	return err
}

// FailedOf indexes failed, the per-key errors DeleteConfirmed reported, by
// key: each key's errors, as "Code: Message", joined with "; ".
func FailedOf(failed []types.Error) map[string]string {
	why := make(map[string]string, len(failed))
	for _, e := range failed {
		k, w := aws.ToString(e.Key), aws.ToString(e.Code)+": "+aws.ToString(e.Message)
		if prev, ok := why[k]; ok {
			w = prev + "; " + w
		}
		why[k] = w
	}
	return why
}
