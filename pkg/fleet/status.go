package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	statusObjectName = "status.json"
	// maxStatusBytes bounds an untrusted heartbeat read.
	maxStatusBytes = 1 << 20 // 1 MiB
)

// UnreadableHeartbeatsError names the writers whose heartbeat exists but could
// not be read, keyed by writer ID, with each read error. ListWriterStatuses
// returns it together with the heartbeats it did read. Since #1212 a fleet with
// a KMS key stores heartbeats SSE-KMS, so a control identity without
// kms:Decrypt on that key can't read them; skipping them silently made such a
// fleet look empty to fleet status and fleet monitor.
type UnreadableHeartbeatsError struct {
	Writers map[string]error
}

func (e *UnreadableHeartbeatsError) Error() string {
	ids := make([]string, 0, len(e.Writers))
	for id := range e.Writers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%s: %v", id, e.Writers[id]))
	}
	return fmt.Sprintf("could not read the heartbeat of %d writer(s) (a fleet with a KMS key needs kms:Decrypt on it to read them): %s",
		len(ids), strings.Join(parts, "; "))
}

// SourceStatus is the last-known state of one backed-up source directory (#615).
type SourceStatus struct {
	Path        string    `json:"path"`
	OK          bool      `json:"ok"`
	LastError   string    `json:"last_error,omitempty"`
	LastSuccess time.Time `json:"last_success,omitempty"`
	UploadID    string    `json:"upload_id,omitempty"`
	Files       int64     `json:"files"`
	Bytes       int64     `json:"bytes"`
	SyncType    string    `json:"sync_type,omitempty"`
	NoChanges   bool      `json:"no_changes"`

	// DeltaSource records where the previous manifest for this cycle's delta came
	// from: "s3" (authoritative), "cache" (the local manifest cache, used because the
	// agent could not read S3 — normal for a write-only identity), or "none" (no
	// previous manifest, so a full sync). An operator needs this to tell an
	// incremental cycle that was verified against S3 from one that trusted local
	// state, and to notice a writer silently stuck on "none" re-uploading everything.
	DeltaSource string `json:"delta_source,omitempty"`
}

// WriterStatus is a ghostship writer's heartbeat, PUT to writers/<id>/status.json each
// cycle (#615). The agent writes it (write-only); the control side reads it
// (`cargoship fleet status`, and the stale-writer monitor). InstanceID is per-boot: two
// distinct instance ids observed under one writer id indicate a cloned-VM collision.
type WriterStatus struct {
	WriterID         string `json:"writer_id"`
	Hostname         string `json:"hostname"`
	InstanceID       string `json:"instance_id"`
	CargoshipVersion string `json:"cargoship_version"`
	// ConfigVersion is the fleet config version this writer is running (#614), from the
	// config's `version` field. Zero (omitted) means unversioned or single-source/flag
	// mode. Surfacing it here makes a bad config rollout visible across the fleet.
	ConfigVersion int `json:"config_version,omitempty"`
	// ConfigError is set when the writer's last config refresh (pull mode) failed and it
	// is still running the last-good config (#614): a stale-config signal visible to the
	// control side. Empty when the running config is current.
	ConfigError string         `json:"config_error,omitempty"`
	UpdatedAt   time.Time      `json:"updated_at"`
	Sources     []SourceStatus `json:"sources"`
}

// Healthy reports whether the writer's most recent cycle succeeded for every source.
func (w WriterStatus) Healthy() bool {
	if len(w.Sources) == 0 {
		return false
	}
	for _, s := range w.Sources {
		if !s.OK {
			return false
		}
	}
	return true
}

// s3PutAPI / s3ReadAPI are the minimal S3 surfaces used here (satisfied by *s3.Client),
// narrow so tests can fake them.
type s3PutAPI interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}
type s3ReadAPI interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// StatusKey returns the S3 key of a writer's heartbeat given its (writer-folded) prefix.
func StatusKey(writerPrefix string) string {
	return path.Join(writerPrefix, statusObjectName)
}

// WriteStatus PUTs a writer's heartbeat to <writerPrefix>/status.json. writerPrefix is
// the folded prefix (writers/<id>); one small PutObject, no read (write-only-friendly).
// kmsKeyID is the fleet key the writer stores its data under: when set, the heartbeat
// is stored SSE-KMS under it too, not under the bucket default (#1212). The writer
// policy's kms:GenerateDataKey on that key already covers this PUT.
func WriteStatus(ctx context.Context, api s3PutAPI, bucket, writerPrefix string, st WriterStatus, kmsKeyID string) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal writer status: %w", err)
	}
	in := &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(StatusKey(writerPrefix)),
		Body:        bytes.NewReader(data),
		ContentType: aws.String("application/json"),
	}
	if kmsKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(kmsKeyID)
	}
	if _, err := api.PutObject(ctx, in); err != nil {
		return fmt.Errorf("put writer status: %w", err)
	}
	return nil
}

// ListWriterStatuses enumerates writers under <basePrefix>/writers/ and returns each
// one's heartbeat. basePrefix is the fleet's shared base prefix (NOT writer-folded).
// A writer with no status.json yet, or an unparseable (untrusted) one, is skipped.
// A heartbeat that exists but can't be read (access denied, no kms:Decrypt on the
// fleet key) is reported: the heartbeats that were read come back together with an
// *UnreadableHeartbeatsError naming the rest.
func ListWriterStatuses(ctx context.Context, api s3ReadAPI, bucket, basePrefix string) ([]WriterStatus, error) {
	listPrefix := path.Join(basePrefix, "writers") + "/"
	pager := s3.NewListObjectsV2Paginator(api, &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(listPrefix),
		Delimiter: aws.String("/"),
	})
	var out []WriterStatus
	unreadable := map[string]error{}
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list writers under %s: %w", listPrefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			writerPrefix := strings.TrimSuffix(aws.ToString(cp.Prefix), "/") // <basePrefix>/writers/<id>
			st, err := getWriterStatus(ctx, api, bucket, writerPrefix)
			switch {
			case err == nil:
				out = append(out, st)
			case errors.Is(err, errSkipHeartbeat):
				// no heartbeat yet, or an unparseable one
			default:
				unreadable[path.Base(writerPrefix)] = err
			}
		}
	}
	if len(unreadable) > 0 {
		return out, &UnreadableHeartbeatsError{Writers: unreadable}
	}
	return out, nil
}

// errSkipHeartbeat marks a writer ListWriterStatuses skips: one with no
// heartbeat yet, or with one that doesn't parse.
var errSkipHeartbeat = errors.New("no usable heartbeat")

func getWriterStatus(ctx context.Context, api s3ReadAPI, bucket, writerPrefix string) (WriterStatus, error) {
	obj, err := api.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(StatusKey(writerPrefix)),
	})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) {
			return WriterStatus{}, fmt.Errorf("%w: %w", errSkipHeartbeat, err)
		}
		return WriterStatus{}, err
	}
	defer func() { _ = obj.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(obj.Body, maxStatusBytes))
	if err != nil {
		return WriterStatus{}, err
	}
	var st WriterStatus
	if err := json.Unmarshal(data, &st); err != nil {
		// An untrusted body (oversized ones are truncated so they fail here
		// too): skipped, as before, so one writer can't break the fleet view.
		return WriterStatus{}, fmt.Errorf("%w: %w", errSkipHeartbeat, err)
	}
	return st, nil
}
