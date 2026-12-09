package manifest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDelete is the S3 DeleteConfirmed sees. Its answer lists each key of
// deleted as deleted and each of refused as refused, with that code; with
// err set, a request instead fails with it, from the failOn-th on (1-based;
// 0 is the first). A HEAD finds each key of stored, fails with headErr when
// that is set, and answers NotFound for any other key.
type fakeDelete struct {
	deleted, stored map[string]bool
	refused         map[string]string
	err, headErr    error
	failOn          int

	requests [][]string
	quiet    []bool
	heads    []string
}

func (f *fakeDelete) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	var keys []string
	for _, o := range in.Delete.Objects {
		keys = append(keys, aws.ToString(o.Key))
	}
	f.requests = append(f.requests, keys)
	f.quiet = append(f.quiet, aws.ToBool(in.Delete.Quiet))
	if f.err != nil && len(f.requests) >= max(f.failOn, 1) {
		return nil, f.err
	}
	out := &s3.DeleteObjectsOutput{}
	for _, k := range keys {
		switch {
		case f.refused[k] != "":
			out.Errors = append(out.Errors, types.Error{Key: aws.String(k), Code: aws.String(f.refused[k]),
				Message: aws.String("refused")})
		case f.deleted[k]:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: aws.String(k)})
		}
	}
	return out, nil
}

func (f *fakeDelete) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	f.heads = append(f.heads, k)
	switch {
	case f.headErr != nil:
		return nil, f.headErr
	case f.stored[k]:
		return &s3.HeadObjectOutput{}, nil
	}
	return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"}
}

// unreadable is the SDK's error for an answer of status it can't read.
func unreadable(status int) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: "DeleteObjects", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.DeserializationError{Err: errors.New("XML syntax error")},
		},
	}}
}

// TestDeleteConfirmed pins #2015, #2037 and #2061: a key counts as deleted
// only when the answer lists it so, or a HEAD finds it gone, and each request
// asks for each key's result.
func TestDeleteConfirmed(t *testing.T) {
	reset := errors.New("connection reset")
	serverErr := unreadable(http.StatusInternalServerError)
	for _, tc := range []struct {
		name          string
		f             *fakeDelete
		wantConfirmed []string
		wantFailed    map[string]string // key → "Code: Message"
		wantHeads     []string
		wantErr       error
	}{
		{name: "the answer lists each deleted", f: &fakeDelete{deleted: map[string]bool{"a": true, "b": true}},
			wantConfirmed: []string{"a", "b"}, wantFailed: map[string]string{}},
		{name: "an empty answer, of keys gone", f: &fakeDelete{},
			wantConfirmed: []string{"a", "b"}, wantFailed: map[string]string{}, wantHeads: []string{"a", "b"}},
		{name: "an empty answer, of a key still stored", f: &fakeDelete{deleted: map[string]bool{"a": true},
			stored: map[string]bool{"b": true}},
			wantConfirmed: []string{"a"}, wantHeads: []string{"b"}, wantFailed: map[string]string{
				"b": "NotConfirmed: the answer to its DeleteObjects doesn't list it as deleted, and it is still stored, " +
					"so its delete isn't confirmed"}},
		{name: "an empty answer, and a HEAD that fails",
			f:         &fakeDelete{headErr: &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}},
			wantHeads: []string{"a", "b"},
			wantFailed: map[string]string{"a": "NotConfirmed: the answer to its DeleteObjects doesn't list it as deleted, " +
				"and a HEAD of it failed (api error Forbidden: Forbidden), so its delete isn't confirmed",
				"b": "NotConfirmed: the answer to its DeleteObjects doesn't list it as deleted, and a HEAD of it failed " +
					"(api error Forbidden: Forbidden), so its delete isn't confirmed"}},
		{name: "a refused key isn't HEADed", f: &fakeDelete{deleted: map[string]bool{"b": true},
			refused: map[string]string{"a": "AccessDenied"}},
			wantConfirmed: []string{"b"}, wantFailed: map[string]string{"a": "AccessDenied: refused"}},
		{name: "a request that fails", f: &fakeDelete{err: reset}, wantErr: reset},
		{name: "a 2xx answer it can't read HEADs each key", f: &fakeDelete{err: unreadable(http.StatusOK),
			stored: map[string]bool{"b": true}},
			wantConfirmed: []string{"a"}, wantHeads: []string{"a", "b"}, wantFailed: map[string]string{
				"b": "NotConfirmed: the answer to its DeleteObjects couldn't be read (XML syntax error), and it is " +
					"still stored, so its delete isn't confirmed"}},
		{name: "an error answer it can't read fails", f: &fakeDelete{err: serverErr}, wantErr: serverErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confirmed, failed, err := DeleteConfirmed(context.Background(), tc.f, "bkt", []string{"a", "b"}, nil)
			assert.Equal(t, []bool{false}, tc.f.quiet, "each key's result is asked for")
			assert.Equal(t, tc.wantHeads, tc.f.heads)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.ErrorContains(t, err, "delete batch 0-2: ")
				assert.Empty(t, confirmed)
				assert.Empty(t, failed)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantConfirmed, confirmed)
			assert.Equal(t, tc.wantFailed, FailedOf(failed))
			assert.Equal(t, len(tc.wantFailed), UnconfirmedCount([]string{"a", "b"}, confirmed, failed))
		})
	}
}

// TestDeleteConfirmed_Batches pins that keys go DeleteBatch per request, with
// progress after each, and that a request that fails stops the call with
// what the batches before it confirmed.
func TestDeleteConfirmed_Batches(t *testing.T) {
	keys := make([]string, DeleteBatch+1)
	deleted := make(map[string]bool, len(keys))
	for i := range keys {
		keys[i] = fmt.Sprintf("k%04d", i)
		deleted[keys[i]] = true
	}
	t.Run("each batch", func(t *testing.T) {
		f := &fakeDelete{deleted: deleted}
		var progress []int
		confirmed, failed, err := DeleteConfirmed(context.Background(), f, "bkt", keys, func(n int) {
			progress = append(progress, n)
		})
		require.NoError(t, err)
		assert.Equal(t, keys, confirmed)
		assert.Empty(t, failed)
		require.Len(t, f.requests, 2)
		assert.Len(t, f.requests[0], DeleteBatch)
		assert.Equal(t, []string{keys[DeleteBatch]}, f.requests[1])
		assert.Equal(t, []int{DeleteBatch, DeleteBatch + 1}, progress)
	})
	t.Run("the second fails", func(t *testing.T) {
		f := &fakeDelete{deleted: deleted, err: errors.New("throttled"), failOn: 2}
		confirmed, _, err := DeleteConfirmed(context.Background(), f, "bkt", keys, nil)
		assert.ErrorContains(t, err, fmt.Sprintf("delete batch %d-%d: throttled", DeleteBatch, DeleteBatch+1))
		assert.Equal(t, keys[:DeleteBatch], confirmed, "what the first batch confirmed")
	})
}

// keyError is a per-key error of key, with code.
func keyError(key, code string) types.Error {
	return types.Error{Key: aws.String(key), Code: aws.String(code), Message: aws.String("m")}
}

// TestUnconfirmed pins that each key sent and not confirmed is counted once,
// by its first error, and that an error of a key not sent, or of one
// confirmed, isn't counted: a refusal XML misread, "Icon\n" for "Icon\r"
// (#2035 review, M1), names no key sent, or another batch's (#2089 review).
func TestUnconfirmed(t *testing.T) {
	refusedLF, unconfirmedCR := keyError("Icon\n", "AccessDenied"), keyError("Icon\r", NotConfirmed)
	for _, tc := range []struct {
		name            string
		keys, confirmed []string
		failed, want    []types.Error
	}{
		{"every key confirmed", []string{"a", "b"}, []string{"a", "b"}, nil, nil},
		{"a key refused", []string{"a", "b"}, []string{"a"}, []types.Error{keyError("b", "AccessDenied")},
			[]types.Error{keyError("b", "AccessDenied")}},
		{"a key with two errors, by its first", []string{"a", "b"}, []string{"a"},
			[]types.Error{keyError("b", "AccessDenied"), keyError("b", NotConfirmed)}, []types.Error{keyError("b", "AccessDenied")}},
		{"in the order failed holds them", []string{"a", "b", "c"}, nil,
			[]types.Error{keyError("c", "x"), keyError("a", "y"), keyError("b", "z")},
			[]types.Error{keyError("c", "x"), keyError("a", "y"), keyError("b", "z")}},
		{"a misread refusal of a key still stored", []string{"a", "Icon\r"}, []string{"a"},
			[]types.Error{unconfirmedCR, refusedLF}, []types.Error{unconfirmedCR}},
		{"a misread refusal of a key gone (round 3, Low 2)", []string{"a", "Icon\r"}, []string{"a", "Icon\r"},
			[]types.Error{refusedLF}, nil},
		{"a misread refusal naming a key confirmed", []string{"Icon\n", "Icon\r"}, []string{"Icon\n"},
			[]types.Error{unconfirmedCR, refusedLF}, []types.Error{unconfirmedCR}},
		{"an error of a key confirmed", []string{"a"}, []string{"a"}, []types.Error{keyError("a", "AccessDenied")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Unconfirmed(tc.keys, tc.confirmed, tc.failed))
			assert.Equal(t, len(tc.want), UnconfirmedCount(tc.keys, tc.confirmed, tc.failed))
		})
	}
}

// TestDeleteCause pins that DeleteCause is the error of the request a
// DeleteConfirmed err names its batch for, and err itself when it wraps
// none, so a caller's .Error() of it can't panic (#2089 review).
func TestDeleteCause(t *testing.T) {
	throttled := errors.New("throttled")
	_, _, wrapped := DeleteConfirmed(context.Background(), &fakeDelete{err: throttled}, "b", []string{"a"}, nil)
	require.ErrorContains(t, wrapped, "delete batch 0-1: throttled")
	for _, tc := range []struct {
		name      string
		err, want error
	}{
		{"DeleteConfirmed's error", wrapped, throttled},
		{"an error that wraps none", throttled, throttled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DeleteCause(tc.err)
			require.NotNil(t, got)
			assert.Same(t, tc.want, got)
			assert.Equal(t, "throttled", got.Error())
		})
	}
}

// TestFailedOf pins that FailedOf joins a key's errors.
func TestFailedOf(t *testing.T) {
	failed := []types.Error{keyError("b", "AccessDenied"), keyError("b", NotConfirmed), keyError("x", "AccessDenied"),
		keyError("a", "AccessDenied")}
	assert.Equal(t, map[string]string{"a": "AccessDenied: m", "b": "AccessDenied: m; NotConfirmed: m",
		"x": "AccessDenied: m"}, FailedOf(failed))
	assert.Empty(t, FailedOf(nil))
}
