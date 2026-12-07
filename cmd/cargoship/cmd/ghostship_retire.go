package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// maxFailedCycleStates is how many failed cycles' resume states the agent
// keeps for a watch path while its cycles keep failing (#1907).
//
// A ghostship cycle that fails keeps what it stored, since the writer's role
// can't delete (fleet.WriterIAMPolicy), and so it keeps its resume state and
// the snapshot of the version it builds on, too (#1860, #1773). The agent
// never resumes one: each cycle starts afresh from the newest version, so a
// state is of use only to an operator's `cargoship resume`. On a flaky link
// they piled up, a full listing of the parent each, until someone ran
// `cargoship resume clean`. Once a later cycle completes, resuming an older
// one would fork the dataset from a stale parent, so the agent retires them
// all then; while cycles keep failing, it keeps the newest few.
const maxFailedCycleStates = 3

// unfinishedUpload is the upload of a failed cycle whose resume state the
// agent retired (#1907), with objects left under it: billed until
// `cargoship delete` removes them, which finds them by listing (#1563).
type unfinishedUpload struct {
	UploadID  string    `json:"upload_id"`
	Bucket    string    `json:"bucket"`
	Prefix    string    `json:"prefix"`
	WriterID  string    `json:"writer_id"`
	Source    string    `json:"source"`
	RetiredAt time.Time `json:"retired_at"`
}

// unfinishedUploads is the agent's list of unfinished uploads, kept in its
// local state directory, so a restart doesn't lose it.
type unfinishedUploads struct {
	path    string             // empty when the list is kept in memory only
	Uploads []unfinishedUpload `json:"uploads"`
}

// unfinishedUploadsPath is where the agent keeps the list: beside the resume
// state directory, in the volume a container keeps it in.
func unfinishedUploadsPath() (string, error) {
	dir, err := resume.GetStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dir), "ghostship", "unfinished-uploads.json"), nil
}

// loadUnfinishedUploads reads the agent's list. One that doesn't parse is
// moved aside, so the uploads it names aren't lost to the next save, and the
// list starts empty; note says so.
func loadUnfinishedUploads() (u *unfinishedUploads, note string, err error) {
	path, err := unfinishedUploadsPath()
	if err != nil {
		return nil, "", fmt.Errorf("find the list of unfinished uploads: %w", err)
	}
	return loadUnfinishedUploadsAt(path)
}

// loadUnfinishedUploadsAt is loadUnfinishedUploads of the list at path.
func loadUnfinishedUploadsAt(path string) (u *unfinishedUploads, note string, err error) {
	u = &unfinishedUploads{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return u, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read the list of unfinished uploads: %w", err)
	}
	if jerr := json.Unmarshal(data, u); jerr != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, "", fmt.Errorf("the list of unfinished uploads %s doesn't parse (%v), and can't be moved aside: %w",
				path, jerr, rerr)
		}
		u.Uploads = nil
		return u, fmt.Sprintf("the list of unfinished uploads %s doesn't parse (%v); it was moved to %s, and the "+
			"uploads it names are no longer reported", path, jerr, aside), nil
	}
	return u, "", nil
}

// save writes the list atomically.
func (u *unfinishedUploads) save() error {
	if u.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(u.path), 0o700); err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	data, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(u.path), filepath.Base(u.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, u.path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save the list of unfinished uploads to %s: %w", u.path, werr)
	}
	return nil
}

// add records retired uploads, once each, and saves the list.
func (u *unfinishedUploads) add(retired ...unfinishedUpload) error {
	for _, r := range retired {
		if !slices.ContainsFunc(u.Uploads, func(o unfinishedUpload) bool { return o.same(r) }) {
			u.Uploads = append(u.Uploads, r)
		}
	}
	return u.save()
}

// same reports whether o and r are one upload.
func (o unfinishedUpload) same(r unfinishedUpload) bool {
	return o.UploadID == r.UploadID && o.Bucket == r.Bucket && manifest.NormalizePrefix(o.Prefix) == manifest.NormalizePrefix(r.Prefix)
}

// forWriter returns the unfinished uploads of writer writerID, newest first,
// at most fleet.MaxUnfinishedUploads of them, and how many there are, for
// its heartbeat.
func (u *unfinishedUploads) forWriter(writerID string) (ids []string, count int) {
	var mine []unfinishedUpload
	for _, r := range u.Uploads {
		if r.WriterID == writerID {
			mine = append(mine, r)
		}
	}
	slices.SortStableFunc(mine, func(a, b unfinishedUpload) int { return b.RetiredAt.Compare(a.RetiredAt) })
	for i, r := range mine {
		if i == fleet.MaxUnfinishedUploads {
			break
		}
		ids = append(ids, r.UploadID)
	}
	return ids, len(mine)
}

// recheck lists each unfinished upload under its bucket, with clientFor's
// client, and drops one that nothing is left under, or that has a final
// manifest now, as when an operator resumed it: it is a version, not
// something left behind. One whose listing fails, or whose bucket has no
// client, is kept. It saves the list when it dropped any.
func (u *unfinishedUploads) recheck(ctx context.Context, clientFor func(bucket string) *s3.Client) (dropped int, errs []error) {
	kept := u.Uploads[:0:0]
	for _, r := range u.Uploads {
		client := clientFor(r.Bucket)
		if client == nil {
			kept = append(kept, r)
			continue
		}
		left, err := leftUnder(ctx, client, r.Bucket, r.Prefix, r.UploadID)
		if err != nil {
			errs = append(errs, err)
		}
		if left || err != nil {
			kept = append(kept, r)
			continue
		}
		dropped++
	}
	if dropped == 0 {
		return 0, errs
	}
	u.Uploads = kept
	if err := u.save(); err != nil {
		errs = append(errs, err)
	}
	return dropped, errs
}

// leftUnder reports whether upload id under prefix has objects left and no
// final manifest: what a failed cycle leaves. It takes two listings at most,
// which the writer's role may make of its own prefix.
func leftUnder(ctx context.Context, client *s3.Client, bucket, prefix, id string) (bool, error) {
	under := manifest.UploadsPrefix(prefix) + id + "/"
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(under),
		MaxKeys: aws.Int32(1)})
	if err != nil {
		return false, fmt.Errorf("list s3://%s/%s: %w", bucket, under, err)
	}
	if len(out.Contents) == 0 {
		return false, nil
	}
	out, err = client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(under + "manifest.")})
	if err != nil {
		return false, fmt.Errorf("list s3://%s/%smanifest.: %w", bucket, under, err)
	}
	for _, o := range out.Contents {
		switch strings.TrimPrefix(aws.ToString(o.Key), under) {
		case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
			manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
			return false, nil
		}
	}
	return true, nil
}

// isFailedCycleStateOf reports whether s is the resume state of a failed
// ghostship cycle of p's watch path: this writer's, under the same bucket and
// prefix, of the same source directory, which a dataset belongs to (#1359),
// and not completed. A state of a cycle before v0.52.0 records no cycle, so
// it is left alone, as is every state of an upload or a sync.
func isFailedCycleStateOf(s *resume.UploadState, p syncRunParams) bool {
	if s == nil || s.Settings == nil || s.Settings.Cycle != resume.CycleGhostship || s.IsComplete() {
		return false
	}
	return s.Settings.WriterID == p.writerID && s.Bucket == p.bucket &&
		manifest.NormalizePrefix(s.Prefix) == manifest.NormalizePrefix(p.prefix) && sameSourceDir(s.SourceDir, p.sourcePath)
}

// sameSourceDir reports whether a and b are one directory once made
// absolute and cleaned.
func sameSourceDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// retireCycleStates removes the resume states, with their parent snapshots,
// of p's failed cycles after a cycle of p (#1907): every one when the cycle
// completed, else all but the newest maxFailedCycleStates, the one that just
// failed among them. It returns the uploads of those that stored anything:
// what is left under them is billed until it is deleted. A state it can't
// remove is kept, and named in errs.
func retireCycleStates(ctx context.Context, p syncRunParams, completed bool) (retired []unfinishedUpload, errs []error) {
	states, err := resume.ListStates() // newest first
	if err != nil {
		return nil, []error{fmt.Errorf("list the resume states of failed cycles: %w", err)}
	}
	var failed []*resume.UploadState
	for _, s := range states {
		if isFailedCycleStateOf(s, p) {
			failed = append(failed, s)
		}
	}
	keep := maxFailedCycleStates
	if completed {
		keep = 0
	}
	if len(failed) <= keep {
		return nil, nil
	}
	now := time.Now()
	for _, s := range failed[keep:] {
		if err := resume.DeleteState(s.UploadID); err != nil {
			errs = append(errs, fmt.Errorf("retire the resume state of failed cycle %s: %w", s.UploadID, err))
			continue
		}
		// A cycle that stored nothing leaves nothing to delete. One whose
		// listing fails is counted, and checked again later (recheck).
		left, lerr := leftUnder(ctx, p.s3Client, s.Bucket, s.Prefix, s.UploadID)
		if lerr == nil && !left {
			continue
		}
		retired = append(retired, unfinishedUpload{UploadID: s.UploadID, Bucket: s.Bucket, Prefix: s.Prefix,
			WriterID: s.Settings.WriterID, Source: s.SourceDir, RetiredAt: now})
	}
	return retired, errs
}

// retireFailedCycles runs retireCycleStates after a cycle of p, logs what it
// retired with the delete that removes what those cycles stored, and adds
// their uploads to unfinished, for the heartbeat (#1907).
func retireFailedCycles(ctx context.Context, logger *slog.Logger, p syncRunParams, completed bool,
	unfinished *unfinishedUploads) {
	retired, errs := retireCycleStates(ctx, p, completed)
	for _, err := range errs {
		logger.Warn("failed cycle state", "err", err)
	}
	if len(retired) == 0 {
		return
	}
	ids := make([]string, 0, len(retired))
	for _, r := range retired {
		ids = append(ids, r.UploadID)
	}
	logger.Warn("retired the resume states of failed cycles; what they stored stays billed until it is deleted",
		"uploads", ids, "delete", fmt.Sprintf("cargoship delete s3://%s/%s<upload-id>", p.bucket, manifest.UploadsPrefix(p.prefix)))
	if err := unfinished.add(retired...); err != nil {
		logger.Warn("unfinished uploads", "err", err)
	}
}

// recheckUnfinished drops the unfinished uploads nothing is left under, with
// the clients of the agent's sources, and logs what it couldn't check.
func recheckUnfinished(ctx context.Context, logger *slog.Logger, unfinished *unfinishedUploads, sources []syncRunParams) {
	if len(unfinished.Uploads) == 0 {
		return
	}
	clients := make(map[string]*s3.Client, len(sources))
	for _, p := range sources {
		if _, ok := clients[p.bucket]; !ok && p.s3Client != nil {
			clients[p.bucket] = p.s3Client
		}
	}
	dropped, errs := unfinished.recheck(ctx, func(bucket string) *s3.Client { return clients[bucket] })
	for _, err := range errs {
		logger.Warn("unfinished uploads", "err", err)
	}
	if dropped > 0 {
		logger.Info("unfinished uploads deleted or finished since", "dropped", dropped, "left", len(unfinished.Uploads))
	}
}
