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

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	errs := make([]error, len(ids))
	for i, id := range ids {
		errs[i] = e.Writers[id]
	}
	// #3166 review round 8, rule F: each way on once (floor.List).
	named, after := floor.List(errs, len(errs))
	parts := make([]string, 0, len(ids)+len(after))
	for i, text := range named {
		parts = append(parts, fmt.Sprintf("%s: %s", ids[i], text))
	}
	hint := " (a fleet with a KMS key needs kms:Decrypt on it to read them)"
	switch {
	case e.floorOnly():
		hint = "" // #3166: each was read, and is refused for what wrote it
	case e.floorAny():
		// #3166 review round 10, rule H: not of those the floor refused.
		hint = " (a fleet with a KMS key needs kms:Decrypt on it to read those the format floor didn't refuse)"
	}
	return fmt.Sprintf("could not read the heartbeat of %d writer(s)%s: %s", len(ids), hint,
		strings.Join(append(parts, after...), "; "))
}

// floorAny reports whether the format floor refused a heartbeat e names
// (#3166): floor.ErrBelow or floor.ErrNewer.
func (e *UnreadableHeartbeatsError) floorAny() bool {
	for _, err := range e.Writers {
		if floor.Refused(err) {
			return true
		}
	}
	return false
}

// floorOnly reports whether the format floor refused every heartbeat e
// names.
func (e *UnreadableHeartbeatsError) floorOnly() bool {
	for _, err := range e.Writers {
		if !floor.Refused(err) {
			return false
		}
	}
	return len(e.Writers) > 0
}

// HeartbeatWayOn is the way on from a heartbeat an agent before v0.58.0
// wrote, which the format floor refused (#3166): it goes once its writer's
// agent is upgraded, as the next heartbeat it writes carries the floor.
// #3166 review round 8, rule F: it named the writer, so a list of the
// heartbeats of many writers gave the one way on once for each; it is the
// same for every writer, and a list states it once (floor.List), each
// heartbeat, which its writer's key names, without it.
const HeartbeatWayOn = "upgrade its writer's agent to " + floor.Release + " or later, and the next heartbeat it " +
	"writes carries the floor"

// heartbeatFloorRefusal is err, the read of a writer's heartbeat, when the
// format floor refused it (#3166), with the way on from it; nil when the
// floor didn't refuse it. err names the heartbeat's object. #3166 review
// round 5: one an agent before v0.58.0 wrote (floor.ErrBelow) goes once that
// writer's agent is upgraded (HeartbeatWayOn); the floor's message alone
// said to restore it and upload it again. One a later release's agent wrote
// (floor.ErrNewer) says to upgrade cargoship, as err does. Every command
// that reads a heartbeat (ReadWriterStatus, ListWriterStatuses) names one
// so.
func heartbeatFloorRefusal(err error) error {
	switch {
	case errors.Is(err, floor.ErrNewer):
		return err
	case errors.Is(err, floor.ErrBelow):
		return floor.WithWay(err, HeartbeatWayOn)
	}
	return nil
}

// SilentWriter is a writer with objects under writers/<id>/ but no usable
// heartbeat (#1342): it never wrote a status.json, or the one there doesn't
// parse. ListWriterStatuses used to skip these, so fleet status didn't list
// them and fleet monitor never alerted on them. What is known about one comes
// from a listing of its objects.
type SilentWriter struct {
	WriterID string
	// Unparseable is set when the writer's status.json exists but doesn't
	// parse, or names another writer (WrongWriterID). Otherwise it has none.
	Unparseable bool
	// WrongWriterID is the writer_id in the writer's status.json when it
	// names a writer other than the one its key, writers/<id>/, names
	// (#1423). The heartbeat isn't used: the key decides whose it is.
	WrongWriterID string
	// LastActivity is when the writer's newest object was written, its
	// status.json included. Zero when ListErr is set.
	LastActivity time.Time
	// CompletedBackup reports whether the writer has a final manifest, so has
	// finished at least one backup.
	CompletedBackup bool
	// UnfinishedUploads is how many of the writer's uploads have objects and
	// no final manifest (#1614): each start of a backup that didn't finish.
	UnfinishedUploads int
	// ListErr is why the writer's objects couldn't be listed, which leaves
	// LastActivity, CompletedBackup and UnfinishedUploads unknown.
	ListErr error
	// PreFloor is the format floor's refusal of the first object its listing
	// found under the writer in a tree where a release before v0.58.0 stored
	// its uploads and no release since reads them (manifest.PreFloorListed,
	// #3167). Nothing there is read, and CompletedBackup and
	// UnfinishedUploads don't count it.
	PreFloor error
	// InvalidID is why the writer id its key names, writers/<id>/, is one no
	// agent can have (#2305): pipeline.SanitizeWriterID refuses it, so a
	// principal that can write elsewhere under writers/ wrote the key. Its
	// heartbeat, if any, isn't used, its objects aren't looked at, and
	// WriterID is the id made printable. ListWriterStatuses doesn't set it,
	// as pkg/pipeline's tests import this package; the CLI checks each id it
	// lists.
	InvalidID error
}

// MaxFirstBackupRestarts is how many times a writer's first backup may have
// restarted, none of its uploads finished, and the writer still count as in
// its first backup (#1614). A sync can't resume, so each restart of the agent
// starts the backup over under a new upload, and the one that was cut short
// leaves its chunks. A reboot and a container update during a long first
// backup are two restarts, so two are tolerated; a third is taken as an agent
// that crash-loops, which writes chunks and never a heartbeat and would
// otherwise be "in its first backup" for as long as it kept crashing.
//
// The upload in progress has no final manifest either, so a writer restarted
// n times has n+1 unfinished uploads (review round 2 of #1614: the limit was
// compared with the uploads, so a reboot and an update left three and a
// writer still uploading was called stale).
const MaxFirstBackupRestarts = 2

// FirstBackupCrashLoop reports whether s's first backup has restarted more
// than MaxFirstBackupRestarts times: more unfinished uploads than those
// restarts and the one in progress.
func (s SilentWriter) FirstBackupCrashLoop() bool {
	return s.UnfinishedUploads > MaxFirstBackupRestarts+1
}

// InFirstBackup reports whether s is a new writer still in its first backup
// at now. An agent writes its first heartbeat when its first cycle ends, so
// until then it has data and no heartbeat. It is in its first backup while it
// has no status.json at all, no completed backup, an object written within
// threshold, and a first backup restarted no more than MaxFirstBackupRestarts
// times. A writer whose uploads stopped for longer than threshold, or that
// completed a backup without a heartbeat, or whose heartbeat doesn't parse,
// or whose first backup restarted more often than that, or whose id no agent
// can have (InvalidID), is not; fleet monitor counts it as stale.
func (s SilentWriter) InFirstBackup(now time.Time, threshold time.Duration) bool {
	return s.InvalidID == nil && !s.Unparseable && s.ListErr == nil && !s.CompletedBackup && !s.FirstBackupCrashLoop() &&
		!s.LastActivity.IsZero() && now.Sub(s.LastActivity) <= threshold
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

	// HeadUploadID is the upload ID of the version this source's next cycle
	// builds on: the one its last cycle wrote, or found unchanged (#1561).
	// `cargoship delete` of that upload warns while the heartbeat is recent.
	HeadUploadID string `json:"head_upload_id,omitempty"`
	// Warning is a problem the last cycle worked around without failing, for
	// the operator to act on (#1561): the version it built on was gone, or
	// couldn't be confirmed; its scan found far fewer files than before
	// (#1639); or its version mixes the dataset's transfer modes, so `dataset
	// prune` refuses the dataset (#1854), which a failed cycle whose manifest
	// may be stored (#1622) says too; or its watch path, a followed symbolic
	// link, moved to another directory than before (RepinnedFrom, #2712).
	// Empty when there was none.
	Warning string `json:"warning,omitempty"`
	// RepinnedFrom is the directory the watch path, a followed symbolic link,
	// was pinned to before a changed config with allow_scope_expansion
	// dropped its pins, when the writer has since backed up another one
	// (#2712). RepinnedTo is that one: the directory it pinned the path to,
	// or the watch path itself once it is a directory, no longer a link.
	// RepinnedAt is when the writer found the move. Every heartbeat carries
	// them, and a Warning that says so, until the writer adopts a later config
	// version, so a monitor that samples any of them sees it. A re-pin to the
	// same directory, and a first pin, set none.
	RepinnedFrom string    `json:"repinned_from,omitempty"`
	RepinnedTo   string    `json:"repinned_to,omitempty"`
	RepinnedAt   time.Time `json:"repinned_at,omitzero"`
	// Note is a standing condition of the source's last cycle that the
	// operator should know of but needs no action now (#2016 review): its
	// manifest cache entry, written before v0.52.0, records no chain, which
	// a write-only writer can't read its manifests to find, so a version
	// the chain runs through that is deleted isn't seen until the entry
	// expires. It never makes the writer unhealthy, nor fleet monitor warn
	// or alert, and it is kept beside a Warning. Empty when there is none.
	Note string `json:"note,omitempty"`
	// PreFloorUnchecked are the prefixes S3 denied the source's last cycle
	// the listing of (#3167 review): trees where a release before v0.58.0
	// stored the uploads of the writer's prefix, and no release since
	// reads them, which the cycle lists one key in each of, to refuse an
	// upload stored there rather than take it for absent. Whether one holds
	// such an upload is unknown; the cycle went on, as it destroys nothing,
	// and Warning says so, with the s3:ListBucket grant that answers it,
	// and the one statement of the writer policy v0.58.0 emits that grants
	// it, to add to the writer's policy with nothing else in it changed
	// (PreFloorListStatement). Omitted when S3 denied none.
	PreFloorUnchecked []string `json:"pre_floor_unchecked,omitempty"`
}

// WriterStatus is a ghostship writer's heartbeat, PUT to writers/<id>/status.json each
// cycle (#615). The agent writes it (write-only); the control side reads it
// (`cargoship fleet status`, and the stale-writer monitor). InstanceID is per-boot: two
// distinct instance ids observed under one writer id indicate a cloned-VM collision.
type WriterStatus struct {
	// Floor is the format floor the heartbeat meets (#3166): floor.Mark,
	// which WriteStatus writes. A heartbeat without it, as an agent before
	// v0.58.0 wrote one, is refused with floor.Message.
	Floor            string `json:"format_floor,omitempty"`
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
	ConfigError string `json:"config_error,omitempty"`
	// ConfigWarning says why the writer doesn't cycle on its scan_interval or
	// --interval as given (#1612): with a config, --interval overrides its
	// scan_interval, or the scan_interval is negative or below the minimum,
	// which the agent runs anyway; in any mode, --interval is below the
	// minimum, which the agent raises it to. It is the writer's, not a
	// source's, and it doesn't make the writer unhealthy. Omitted when empty.
	ConfigWarning string `json:"config_warning,omitempty"`
	// ScanIntervalSeconds is the scan_interval of the signed config the
	// writer runs (#1663 review), which fleet monitor allows twice of
	// (StaleThreshold). Set only by an agent run with --config-url, when the
	// config sets one. Zero (omitted) under --once.
	ScanIntervalSeconds int64 `json:"scan_interval_seconds,omitempty"`
	// CycleIntervalSeconds is how often a writer with no signed config runs a
	// cycle, and so writes this heartbeat (#1612): its --config's
	// scan_interval, or --interval. An agent run with --config-url doesn't set
	// it, so a local --interval can't widen what fleet monitor allows a writer
	// whose operator signed its config (#1663 review). Zero (omitted) under
	// --once.
	CycleIntervalSeconds int64 `json:"cycle_interval_seconds,omitempty"`
	// UpdatedAt is when the writer wrote the heartbeat, on its clock. Omitted
	// when zero: fleet status --json's row for a writer with no usable
	// heartbeat has none, and used to report 0001-01-01 (#1592).
	UpdatedAt time.Time      `json:"updated_at,omitzero"`
	Sources   []SourceStatus `json:"sources"`

	// UnfinishedUploads are the uploads of this writer's failed cycles whose
	// resume states the agent retired (#1907), newest first, at most
	// MaxUnfinishedUploads of them. A cycle that fails keeps what it stored,
	// since the writer can't delete, and its resume state; the agent never
	// resumes it, and once a later cycle completes, or more than a few
	// failed in a row, it removes the state. Each upload has no final
	// manifest, and its objects stay billed until `cargoship delete
	// s3://…/uploads/<id>` removes them. The agent drops an upload from the
	// list once nothing is left under it, or it has a final manifest.
	UnfinishedUploads []string `json:"unfinished_uploads,omitempty"`
	// UnfinishedUploadCount is how many such uploads the agent holds, which
	// may be more than UnfinishedUploads names. Every agent the format floor
	// lets through reports it, 0 included (#3171).
	UnfinishedUploadCount int `json:"unfinished_upload_count"`
	// FailedCycleStates is how many resume states of this writer's failed
	// cycles the agent holds (#1924 review round 2): the newest few of each
	// watch path whose cycles keep failing, each with its upload's snapshot
	// of the version it builds on. They are what `cargoship resume` can finish, and
	// once a later cycle completes the agent retires them, and their uploads
	// are unfinished. nil, and omitted, when the agent's listing of the
	// states failed, so it isn't shown as holding none (#1924 review round 2).
	FailedCycleStates *int `json:"failed_cycle_states,omitempty"`

	// StoredAt is when S3 stored the heartbeat, its LastModified, on the
	// server's clock (#1418). ListWriterStatuses sets it. It isn't part of the
	// heartbeat a writer writes, so a writer can't set it.
	StoredAt time.Time `json:"-"`
}

// MaxUnfinishedUploads is how many unfinished uploads a heartbeat names
// (WriterStatus.UnfinishedUploads); UnfinishedUploadCount counts them all.
const MaxUnfinishedUploads = 100

// Unfinished is how many unfinished uploads the heartbeat reports: its
// count, or how many it names when that is more.
func (s WriterStatus) Unfinished() int {
	return max(s.UnfinishedUploadCount, len(s.UnfinishedUploads))
}

// HeldStates is how many failed cycles' resume states the heartbeat reports
// the agent holds (FailedCycleStates). reported is false for a heartbeat
// that doesn't say, as when the agent's listing of the states failed.
func (s WriterStatus) HeldStates() (n int, reported bool) {
	if s.FailedCycleStates == nil {
		return 0, false
	}
	return *s.FailedCycleStates, true
}

// DefaultStaleThreshold is how long since a writer last checked in before
// `fleet monitor` counts it stale, unless --threshold says otherwise. A
// heartbeat younger than this is a writer that is running: `cargoship delete`
// warns when one is building on the upload it deletes (#1561).
const DefaultStaleThreshold = 2 * time.Hour

// MaxClockSkew is how far a writer's clock may run ahead of S3's before fleet
// status and fleet monitor count the writer unhealthy (#1418). A heartbeat's
// updated_at is taken on the writer's clock just before the PUT, and S3 stamps
// the object's LastModified when it receives it, so updated_at is normally a
// little before LastModified, never well after.
const MaxClockSkew = 5 * time.Minute

// CheckedInAt is when the writer last checked in: the earlier of UpdatedAt,
// on the writer's own clock, and StoredAt, on S3's (#1418). A writer whose
// clock runs ahead, or that writes a future updated_at, can't make itself
// look fresher than S3 saw it.
func (w WriterStatus) CheckedInAt() time.Time {
	if !w.StoredAt.IsZero() && w.StoredAt.Before(w.UpdatedAt) {
		return w.StoredAt
	}
	return w.UpdatedAt
}

// Age is how long before now the writer last checked in (CheckedInAt).
func (w WriterStatus) Age(now time.Time) time.Duration { return now.Sub(w.CheckedInAt()) }

// MaxReportedCycleInterval caps what StaleThreshold allows a writer from the
// cycle its heartbeat reports. The writer sets it, and a dead writer's last
// heartbeat keeps it, so a huge one would hide that writer from fleet monitor
// for good. The #1663 review: it caps the allowance, twice the cycle, not the
// cycle, which let a week's cycle hide a dead writer for two.
const MaxReportedCycleInterval = 7 * 24 * time.Hour

// StaleThreshold is how long the writer may go without checking in before
// it is stale: threshold, or twice the cycle its heartbeat reports, at most
// MaxReportedCycleInterval, when that is longer (#1612). A writer signed with
// scan_interval: 6h checks in every 6h, which a 2h threshold called stale
// between its cycles. The cycle is the signed config's scan_interval
// (ScanIntervalSeconds) when the heartbeat has one, as the operator signed it
// (#1663 review); else CycleIntervalSeconds, which only a writer with no
// signed config reports.
func (w WriterStatus) StaleThreshold(threshold time.Duration) time.Duration {
	seconds := w.CycleIntervalSeconds
	if w.ScanIntervalSeconds > 0 {
		seconds = w.ScanIntervalSeconds
	}
	allowance := MaxReportedCycleInterval
	if seconds < int64(MaxReportedCycleInterval/(2*time.Second)) {
		allowance = 2 * time.Duration(seconds) * time.Second
	}
	return max(threshold, allowance)
}

// Stale reports whether the writer has gone longer than its stale threshold
// (StaleThreshold of threshold) without checking in, as of now: what fleet
// monitor alerts on as a stale writer (#2207).
func (w WriterStatus) Stale(now time.Time, threshold time.Duration) bool {
	return w.Age(now) > w.StaleThreshold(threshold)
}

// HealthyAt reports whether the writer is healthy as of now: Healthy, and not
// Stale against threshold. #2207: fleet status and the dashboard showed a
// writer whose last heartbeat was 30 days old as healthy, from Healthy, which
// reads only what that heartbeat says, while fleet monitor alerted on it as
// stale.
func (w WriterStatus) HealthyAt(now time.Time, threshold time.Duration) bool {
	return w.Healthy() && !w.Stale(now, threshold)
}

// ClockSkew is how far the writer's clock ran ahead of S3's when it wrote the
// heartbeat: UpdatedAt minus StoredAt. Negative when it ran behind, and zero
// when StoredAt isn't known.
func (w WriterStatus) ClockSkew() time.Duration {
	if w.StoredAt.IsZero() {
		return 0
	}
	return w.UpdatedAt.Sub(w.StoredAt)
}

// Healthy reports whether the writer's most recent cycle succeeded for every
// source, its clock is within MaxClockSkew of S3's, and its last config pull
// wasn't refused. #1613: a writer with a ConfigError runs the last config it
// adopted, which fleet monitor alerts on (#1420); fleet status showed it
// healthy.
//
// It reads only what the heartbeat says, as of when it was written: a writer
// that stopped checking in keeps the health its last heartbeat reported
// (#2207). HealthyAt judges the heartbeat's age too; it is what to show.
func (w WriterStatus) Healthy() bool {
	if len(w.Sources) == 0 || w.ClockSkew() > MaxClockSkew || w.ConfigError != "" {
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
	st.Floor = floor.Mark // #3166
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
// A writer with no status.json, or an unparseable (untrusted) one, comes back as a
// SilentWriter (#1342), described by one more paginated listing of its own prefix.
// A heartbeat that exists but can't be read (access denied, no kms:Decrypt on the
// fleet key) is reported: what was read comes back together with an
// *UnreadableHeartbeatsError naming the rest.
//
// Each writer id is the key's, path.Base of its prefix, unchecked: a key under
// writers/ that no agent wrote can carry any id, a newline or a terminal
// escape included (#2305). A caller that shows or alerts on an id checks it
// with pipeline.SanitizeWriterID, which this package can't import.
func ListWriterStatuses(ctx context.Context, api s3ReadAPI, bucket, basePrefix string) ([]WriterStatus, []SilentWriter, error) {
	listPrefix := path.Join(basePrefix, "writers") + "/"
	pager := s3list.NewListObjectsV2Paginator(api, &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(listPrefix),
		Delimiter: aws.String("/"),
	})
	var out []WriterStatus
	var silent []SilentWriter
	unreadable := map[string]error{}
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("list writers under %s: %w", listPrefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			writerPrefix := strings.TrimSuffix(aws.ToString(cp.Prefix), "/") // <basePrefix>/writers/<id>
			st, err := getWriterStatus(ctx, api, bucket, writerPrefix)
			// #1423: the writer is the one the key names. A body naming
			// another writer would let writer A appear as B and fire B's
			// alerts, so it is A's unusable heartbeat; one naming none is A's.
			id := path.Base(writerPrefix)
			if err == nil && st.WriterID != "" && st.WriterID != id {
				s := describeSilentWriter(ctx, api, bucket, writerPrefix, true)
				s.WrongWriterID = st.WriterID
				silent = append(silent, s)
				continue
			}
			switch {
			case err == nil:
				st.WriterID = id
				out = append(out, st)
			case errors.Is(err, errNoHeartbeat), errors.Is(err, errUnparseableHeartbeat):
				silent = append(silent, describeSilentWriter(ctx, api, bucket, writerPrefix, errors.Is(err, errUnparseableHeartbeat)))
			default:
				unreadable[path.Base(writerPrefix)] = err
			}
		}
	}
	if len(unreadable) > 0 {
		return out, silent, &UnreadableHeartbeatsError{Writers: unreadable}
	}
	return out, silent, nil
}

// errNoHeartbeat and errUnparseableHeartbeat mark a writer with no usable
// heartbeat: none at all, or one that doesn't parse. ListWriterStatuses
// returns such a writer as a SilentWriter.
var (
	errNoHeartbeat          = errors.New("no heartbeat")
	errUnparseableHeartbeat = errors.New("unparseable heartbeat")
)

// finalManifestNames are the object names of an upload's final manifest,
// plaintext and encrypted, compressed and not.
var finalManifestNames = map[string]bool{
	manifest.ManifestFileNameGZ:          true,
	manifest.ManifestFileName:            true,
	manifest.EncryptedManifestFileNameGZ: true,
	manifest.EncryptedManifestFileName:   true,
}

// describeSilentWriter lists the objects under writerPrefix, a writer with no
// usable heartbeat, to find when it last wrote an object, whether it has
// finished a backup, and how many of its uploads it didn't finish.
func describeSilentWriter(ctx context.Context, api s3ReadAPI, bucket, writerPrefix string, unparseable bool) SilentWriter {
	s := SilentWriter{WriterID: path.Base(writerPrefix), Unparseable: unparseable}
	uploads := manifest.UploadsPrefix(writerPrefix)
	finished := map[string]bool{} // upload id -> has a final manifest
	pager := s3list.NewListObjectsV2Paginator(api, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(writerPrefix + "/"),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return SilentWriter{WriterID: s.WriterID, Unparseable: unparseable,
				ListErr: fmt.Errorf("list %s/: %w", writerPrefix, err)}
		}
		for _, obj := range page.Contents {
			if t := aws.ToTime(obj.LastModified); t.After(s.LastActivity) {
				s.LastActivity = t
			}
			if s.PreFloor == nil {
				s.PreFloor = manifest.PreFloorListed(bucket, []string{aws.ToString(obj.Key)})
			}
			id, final, ok := uploadOfKey(uploads, aws.ToString(obj.Key))
			if !ok {
				continue
			}
			finished[id] = finished[id] || final
			if final {
				s.CompletedBackup = true
			}
		}
	}
	for _, done := range finished {
		if !done {
			s.UnfinishedUploads++
		}
	}
	return s
}

// uploadOfKey returns the id of the upload key belongs to, under
// uploadsPrefix, and whether key is that upload's final manifest. ok is
// false for a key that is no upload's.
func uploadOfKey(uploadsPrefix, key string) (id string, final, ok bool) {
	id, name, found := manifest.UploadIDFromKey(uploadsPrefix, key)
	if !found {
		return "", false, false
	}
	return id, finalManifestNames[name], true
}

// WriterIDFromPrefix returns the writer ID of prefix when it is a writer's
// data prefix, [BASE/]writers/<id> (pipeline.WriterPrefix), where that
// writer's uploads and heartbeat are.
func WriterIDFromPrefix(prefix string) (string, bool) {
	p := strings.Trim(prefix, "/")
	dir, id := path.Split(p)
	if id == "" || path.Base(strings.TrimSuffix(dir, "/")) != dataSegment {
		return "", false
	}
	return id, true
}

// ReadWriterStatus reads the heartbeat of the writer whose data prefix is
// writerPrefix. found is false, with no error, when it has none. The writer
// is the one the key names (#1423), whatever the heartbeat's writer_id says.
func ReadWriterStatus(ctx context.Context, api s3ReadAPI, bucket, writerPrefix string) (st WriterStatus, found bool, err error) {
	writerPrefix = strings.Trim(writerPrefix, "/")
	st, err = getWriterStatus(ctx, api, bucket, writerPrefix)
	switch {
	case errors.Is(err, errNoHeartbeat):
		return WriterStatus{}, false, nil
	case err != nil:
		return WriterStatus{}, false, err
	}
	st.WriterID = path.Base(writerPrefix)
	return st, true, nil
}

func getWriterStatus(ctx context.Context, api s3ReadAPI, bucket, writerPrefix string) (WriterStatus, error) {
	obj, err := api.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(StatusKey(writerPrefix)),
	})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) {
			return WriterStatus{}, fmt.Errorf("%w: %w", errNoHeartbeat, err)
		}
		return WriterStatus{}, err
	}
	defer func() { _ = obj.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(obj.Body, maxStatusBytes))
	if err != nil {
		return WriterStatus{}, err
	}
	// #3166: an agent before v0.58.0 wrote one without the format floor. It
	// is refused, so ListWriterStatuses reports it as a heartbeat that can't
	// be read (UnreadableHeartbeatsError), and fleet monitor alerts on it.
	// Review round 5: with the way on from it (heartbeatFloorRefusal), which
	// every reader of it gives.
	if err := floor.CheckJSON("heartbeat s3://"+bucket+"/"+StatusKey(writerPrefix), data); err != nil {
		if refused := heartbeatFloorRefusal(err); refused != nil {
			return WriterStatus{}, refused
		}
		return WriterStatus{}, err
	}
	var st WriterStatus
	if err := json.Unmarshal(data, &st); err != nil {
		// An untrusted body (oversized ones are truncated so they fail here
		// too): reported as this writer's problem, so one writer can't break
		// the fleet view (#1342).
		return WriterStatus{}, fmt.Errorf("%w: %w", errUnparseableHeartbeat, err)
	}
	st.StoredAt = aws.ToTime(obj.LastModified)
	return st, nil
}
