package cmd

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewResumePipelineConfig_EnablesResume guards #119: rebuilding a pipeline
// from saved state must set ResumeMode + ResumeUploadID + reuse the prior
// UploadID, or the pipeline would re-upload everything instead of skipping the
// chunks already done. Fails if any of those regress.
func TestNewResumePipelineConfig_EnablesResume(t *testing.T) {
	client := &s3.Client{}
	state := &resume.UploadState{
		UploadID:     "20260101-deadbeef",
		SourceDir:    "/data/src",
		Bucket:       "bucket",
		Prefix:       "prefix",
		Region:       "us-west-2",
		StorageClass: "GLACIER",
		KMSKeyID:     "kms-1",
		ShardCount:   6,
		ChunkSizeMB:  48,
		// #1492: the run applied it; see TestNewResumePipelineConfig_ChunkSize.
		ChunkSizeFixed: true,
	}

	cfg := newResumePipelineConfig(state, client, nil, io.Discard)

	if !cfg.ResumeMode {
		t.Fatal("#119: resume config must set ResumeMode=true or it re-uploads everything")
	}
	if cfg.ResumeUploadID != state.UploadID {
		t.Fatalf("ResumeUploadID = %q, want %q", cfg.ResumeUploadID, state.UploadID)
	}
	if cfg.UploadID != state.UploadID {
		t.Fatalf("UploadID = %q, want the prior run's %q", cfg.UploadID, state.UploadID)
	}
	if !cfg.UseRealS3 {
		t.Error("resume must use real S3")
	}
	if got, ok := cfg.S3Client.(*s3.Client); !ok || got != client {
		t.Errorf("S3Client = %v, want the provided client", cfg.S3Client)
	}

	// Field mapping from the saved state.
	if cfg.S3Bucket != "bucket" || cfg.S3Prefix != "prefix" || cfg.S3Region != "us-west-2" {
		t.Errorf("bucket/prefix/region not mapped: %+v", cfg)
	}
	if cfg.SourcePath != "/data/src" {
		t.Errorf("SourcePath = %q, want /data/src", cfg.SourcePath)
	}
	if cfg.S3StorageClass != "GLACIER" || cfg.KMSKeyID != "kms-1" {
		t.Errorf("storage class / KMS not mapped: class=%q kms=%q", cfg.S3StorageClass, cfg.KMSKeyID)
	}
	if cfg.ShardCount != 6 {
		t.Errorf("ShardCount = %d, want 6", cfg.ShardCount)
	}
	if cfg.ForceChunkSizeMB != 48 {
		t.Errorf("#904: ForceChunkSizeMB = %d, want the saved 48", cfg.ForceChunkSizeMB)
	}
	if !cfg.EnablePartialManifest {
		t.Error("EnablePartialManifest must be true — it is the resume skip source")
	}

	// Zero shard count in state falls back to a sane default.
	if got := newResumePipelineConfig(&resume.UploadState{}, client, nil, io.Discard).ShardCount; got <= 0 {
		t.Errorf("ShardCount fallback should be > 0, got %d", got)
	}
}

// TestNewResumePipelineConfig_KeepsManifestEncryption pins #913: resume kept the
// data key but not --encrypt-manifest, so the resumed manifest was plaintext.
func TestNewResumePipelineConfig_KeepsManifestEncryption(t *testing.T) {
	state := &resume.UploadState{UploadID: "u", KMSKeyID: "arn:aws:kms:us-east-1:1:key/k", EncryptManifest: true}
	k := &kms.Client{}
	cfg := newResumePipelineConfig(state, &s3.Client{}, k, io.Discard)
	if !cfg.EncryptManifest || cfg.KMSKeyID != state.KMSKeyID {
		t.Fatalf("EncryptManifest=%v KMSKeyID=%q, want true and the saved key", cfg.EncryptManifest, cfg.KMSKeyID)
	}
	if got, ok := cfg.KMSClient.(*kms.Client); !ok || got != k {
		t.Errorf("KMSClient = %v, want the provided client", cfg.KMSClient)
	}
	if cfg := newResumePipelineConfig(&resume.UploadState{}, &s3.Client{}, nil, io.Discard); cfg.KMSClient != nil {
		t.Error("a nil KMS client must stay unset, not a typed nil that looks configured")
	}
}

func TestResumeEncryption(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:1:key/k"
	tests := []struct {
		name        string
		state       resume.UploadState
		flagKey     string
		flagEncrypt bool
		wantKey     string
		wantEncrypt bool
		wantErr     bool
	}{
		{name: "unencrypted upload", state: resume.UploadState{UploadID: "u"}},
		{name: "adopts saved key and manifest encryption", state: resume.UploadState{UploadID: "u", KMSKeyID: key, EncryptManifest: true}, wantKey: key, wantEncrypt: true},
		{name: "same flags", state: resume.UploadState{UploadID: "u", KMSKeyID: key, EncryptManifest: true}, flagKey: key, flagEncrypt: true, wantKey: key, wantEncrypt: true},
		{name: "data key only", state: resume.UploadState{UploadID: "u", KMSKeyID: key}, wantKey: key},
		{name: "data key only, same flag", state: resume.UploadState{UploadID: "u", KMSKeyID: key}, flagKey: key, wantKey: key},
		{name: "conflicting key", state: resume.UploadState{UploadID: "u", KMSKeyID: key}, flagKey: "other", wantErr: true},
		{name: "encrypted state without a key", state: resume.UploadState{UploadID: "u", EncryptManifest: true}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k, enc, err := resumeEncryption(&tc.state, encryptionFlags{kmsKeyID: tc.flagKey, encryptManifest: tc.flagEncrypt})
			if tc.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil || k != tc.wantKey || enc != tc.wantEncrypt {
				t.Errorf("got (%q, %v, %v), want (%q, %v, nil)", k, enc, err, tc.wantKey, tc.wantEncrypt)
			}
		})
	}
}

// TestResumeEncryption_RefusesAChange pins #1527: a resume keeps the encryption
// the upload started with. A key or --encrypt-manifest added at resume used to
// be taken, so the chunks stored before the resume and those stored after it
// were encrypted differently within one upload. Each change, in either
// direction, is a usage error.
func TestResumeEncryption_RefusesAChange(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:1:key/k"
	keyOnly := resume.UploadState{UploadID: "u", KMSKeyID: key}
	encrypted := resume.UploadState{UploadID: "u", KMSKeyID: key, EncryptManifest: true}
	tests := []struct {
		name  string
		state resume.UploadState
		flags encryptionFlags
	}{
		{"key added", resume.UploadState{UploadID: "u"}, encryptionFlags{kmsKeyID: key, keySet: true}},
		{"key added by the config file", resume.UploadState{UploadID: "u"}, encryptionFlags{kmsKeyID: key}},
		{"key and manifest encryption added", resume.UploadState{UploadID: "u"},
			encryptionFlags{kmsKeyID: key, encryptManifest: true, keySet: true, manifestSet: true}},
		{"manifest encryption added to a key-only upload", keyOnly,
			encryptionFlags{kmsKeyID: key, encryptManifest: true, keySet: true, manifestSet: true}},
		{"another key", keyOnly, encryptionFlags{kmsKeyID: "other", keySet: true}},
		{"another key from the config file", keyOnly, encryptionFlags{kmsKeyID: "other"}},
		{"key removed", keyOnly, encryptionFlags{keySet: true}},
		{"manifest encryption removed", encrypted, encryptionFlags{kmsKeyID: key, keySet: true, manifestSet: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := resumeEncryption(&tc.state, tc.flags)
			if err == nil {
				t.Fatal("a resume that changes the encryption must be refused")
			}
			if !errors.Is(err, ErrUsage) {
				t.Errorf("want a usage error (exit 2), got %v", err)
			}
			if !strings.Contains(err.Error(), "--force-restart") {
				t.Errorf("the error must point at --force-restart: %v", err)
			}
		})
	}
}

func TestTruncateKey(t *testing.T) {
	if got := truncateKey("alias/x"); got != "alias/x" {
		t.Errorf("a short key must print whole (it used to panic): %q", got)
	}
	if got := truncateKey("arn:aws:kms:us-east-1:111122223333:key/abc"); got != "arn:aws:kms:us-east-..." {
		t.Errorf("got %q", got)
	}
}

// TestResumedUploadBytes pins #1438: a resume records the whole upload, from
// its final manifest, and falls back only without one. #1837: what its
// objects hold, so a file --enable-dedup recorded as a duplicate counts once,
// as an uninterrupted run counts it, not at the manifest's TotalBytes.
func TestResumedUploadBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		m        *manifest.Manifest
		fallback int64
		want     int64
	}{
		{"the manifest's files", &manifest.Manifest{TotalBytes: 900, Files: []manifest.FileEntry{
			{Path: "a", Size: 500}, {Path: "b", Size: 400}}}, 300, 900},
		{"a duplicate once", &manifest.Manifest{TotalBytes: 1900, Files: []manifest.FileEntry{
			{Path: "a", Size: 500}, {Path: "b", Size: 400},
			{Path: "a2", Size: 500, IsDuplicate: true}, {Path: "a3", Size: 500, IsDuplicate: true}}}, 300, 900},
		{"split parts", &manifest.Manifest{TotalBytes: 1000, Files: []manifest.FileEntry{
			{Path: "big", Size: 600, PartIndex: 0, TotalParts: 2}, {Path: "big", Size: 400, PartIndex: 1, TotalParts: 2}}}, 300, 1000},
		{"no manifest", nil, 300, 300},
		// #1856: a manifest that lists no file holds nothing, whatever its
		// TotalBytes says.
		{"an empty manifest", &manifest.Manifest{}, 300, 0},
		{"a total but no files", &manifest.Manifest{TotalBytes: 900}, 300, 0},
		{"files of no size", &manifest.Manifest{Files: []manifest.FileEntry{{Path: "empty"}}}, 300, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resumedUploadBytes(tc.m, tc.fallback); got != tc.want {
				t.Errorf("resumedUploadBytes = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestCleanCompletedStates pins `resume clean --completed` (#1438): it never
// matched a state, since none recorded its totals. It removes a completed
// upload's state, and keeps one whose files are all stored but whose final
// manifest isn't written, which `cargoship resume` must still finish.
func TestCleanCompletedStates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, st := range []*resume.UploadState{
		{UploadID: "clean-done", TotalFiles: 3, CompletedFiles: 3, Completed: true},
		{UploadID: "clean-stored", TotalFiles: 3, CompletedFiles: 3},
		{UploadID: "clean-open", TotalFiles: 3, CompletedFiles: 1},
	} {
		st.StartTime = time.Now()
		if err := resume.SaveState(st); err != nil {
			t.Fatal(err)
		}
	}
	n, err := cleanCompletedStates(io.Discard, cleanLock)
	if err != nil || n != 1 {
		t.Fatalf("cleanCompletedStates = %d, %v; want 1, nil", n, err)
	}
	for id, want := range map[string]bool{"clean-done": false, "clean-stored": true, "clean-open": true} {
		if got := resume.StateExists(id); got != want {
			t.Errorf("state %s exists = %v, want %v", id, got, want)
		}
	}
}

// TestDisplayUploadInfo_Status: a state whose files are all stored but whose
// upload has no final manifest is not "Complete" (#1438).
func TestDisplayUploadInfo_Status(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state resume.UploadState
		want  string
	}{
		{"complete", resume.UploadState{TotalFiles: 2, CompletedFiles: 2, Completed: true}, "Complete"},
		{"every file stored", resume.UploadState{TotalFiles: 2, CompletedFiles: 2}, "Every file stored; resume writes the final manifest"},
		{"in progress", resume.UploadState{TotalFiles: 2, CompletedFiles: 1}, "In Progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStdout(t, func() { displayUploadInfo(&tc.state) })
			if !strings.Contains(out, "Status:       "+tc.want+"\n") {
				t.Errorf("displayUploadInfo printed:\n%s\nwant status %q", out, tc.want)
			}
		})
	}
}
