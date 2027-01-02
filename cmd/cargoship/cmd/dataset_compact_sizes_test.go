package cmd

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyHeader answers HeadObject from sizes, and with errs[key] or a NotFound
// for a key it doesn't hold, recording the keys asked for.
type keyHeader struct {
	sizes map[string]int64
	errs  map[string]error
	asked []string
}

func (h *keyHeader) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	h.asked = append(h.asked, k)
	if err := h.errs[k]; err != nil {
		return nil, err
	}
	size, ok := h.sizes[k]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(size)}, nil
}

// TestHeadStoredObject: an object NotFound at its key is read at the first of
// its other keys that holds it (#1637), past one that fails otherwise. A miss
// at every key is its key's NotFound, unless another key failed otherwise.
func TestHeadStoredObject(t *testing.T) {
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	h := &keyHeader{sizes: map[string]int64{"third": 7}, errs: map[string]error{"second": slowDown}}
	out, err := headStoredObject(context.Background(), h, "b", "first", []string{"second", "third"})
	if err != nil || aws.ToInt64(out.ContentLength) != 7 {
		t.Fatalf("headStoredObject = %v, %v; want the object at third", out, err)
	}
	if fmt.Sprint(h.asked) != "[first second third]" {
		t.Errorf("asked for %v, want every key in order", h.asked)
	}

	_, err = headStoredObject(context.Background(), &keyHeader{}, "b", "first", []string{"second"})
	if !manifest.IsNotFound(err) {
		t.Errorf("a miss at every key = %v, want a NotFound", err)
	}
	_, err = headStoredObject(context.Background(), &keyHeader{errs: map[string]error{"second": slowDown}}, "b", "first", []string{"second", "third"})
	if !errors.Is(err, slowDown) {
		t.Errorf("a miss with another key failing otherwise = %v, want that error", err)
	}
}

// TestHeadStoredObject_AccessDenied: S3 answers a HEAD of a missing key 403,
// not 404, to a caller without s3:ListBucket, so a 403 at the object's key
// sends the HEAD on to its other keys too (#1637). When none holds it, the
// error is the 403 its key got.
func TestHeadStoredObject_AccessDenied(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	h := &keyHeader{sizes: map[string]int64{"third": 7}, errs: map[string]error{"first": denied, "second": denied}}
	out, err := headStoredObject(context.Background(), h, "b", "first", []string{"second", "third"})
	if err != nil || aws.ToInt64(out.ContentLength) != 7 {
		t.Fatalf("headStoredObject = %v, %v; want the object at third", out, err)
	}
	if fmt.Sprint(h.asked) != "[first second third]" {
		t.Errorf("asked for %v, want every key in order", h.asked)
	}

	_, err = headStoredObject(context.Background(), &keyHeader{errs: map[string]error{"first": denied, "second": denied}},
		"b", "first", []string{"second", "third"})
	if err != error(denied) {
		t.Errorf("a 403 at the key and a miss at every other = %v, want the key's 403 as it is", err)
	}
}
