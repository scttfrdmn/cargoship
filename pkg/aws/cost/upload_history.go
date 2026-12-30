package cost

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// UploadHistoryEnv is the environment override for the per-upload outcome
// history location (#261). It takes precedence over the config field. Values:
//
//	unset / empty  -> disabled (no history written), unless config enables it
//	"1" or true    -> enabled at the default state path
//	"0" or false   -> disabled, whatever the config sets
//	<file path>    -> enabled at that explicit path (used by tests)
//
// true and false are any spelling the config file's boolean keys take
// (config.ParseBool): True, yes, on, off and so on (#2664).
const UploadHistoryEnv = "CARGOSHIP_UPLOAD_HISTORY"

// uploadHistoryStoreVersion is the on-disk schema version.
const uploadHistoryStoreVersion = 1

// defaultUploadHistoryMax bounds the append-only history (FIFO — oldest records
// are dropped once the cap is exceeded) so it can't grow without limit.
const defaultUploadHistoryMax = 10000

// UploadOutcome is a compact, metadata-only record joining one completed
// upload's inputs (dataset shape and chosen parameters) to its outcomes
// (actual compression, timing, throughput, reliability, cost). It is the
// training corpus the Option S analysis (#167) needs: no file content, names,
// or paths — only aggregates and type counts. (#261)
type UploadOutcome struct {
	// Identity
	UploadID  string    `json:"upload_id"`
	ProjectID string    `json:"project_id,omitempty"`
	Timestamp time.Time `json:"timestamp"`

	// Inputs — upload characteristics and chosen parameters.
	TotalBytes       int64          `json:"total_bytes"` // uncompressed source size
	FileCount        int64          `json:"file_count"`
	FileTypeMix      map[string]int `json:"file_type_mix,omitempty"` // extension (or detected type) -> count
	ChunkCount       int            `json:"chunk_count"`
	ShardCount       int            `json:"shard_count"`
	CompressionType  string         `json:"compression_type,omitempty"`
	CompressionLevel int            `json:"compression_level"`
	StorageClass     string         `json:"storage_class,omitempty"`
	Region           string         `json:"region,omitempty"`

	// Outcomes — measured results.
	CompressionRatio float64       `json:"compression_ratio"`
	CompressedBytes  int64         `json:"compressed_bytes"`
	Duration         time.Duration `json:"duration_ns"`
	ThroughputMBps   float64       `json:"throughput_mbps"`
	RetryCount       int           `json:"retry_count"`
	ErrorCount       int           `json:"error_count"`
	Success          bool          `json:"success"`

	// Cost is this upload's recorded USD cost. It joins to the #246 CostRecord
	// ledger by UploadID (CostRecord.JobID == UploadID); it is populated here
	// when the caller has it to hand and otherwise left zero (derivable from
	// the ledger). RetryCount is likewise reserved: the pipeline does not yet
	// surface a retry counter, so it stays zero until one exists.
	Cost float64 `json:"cost_usd"`
}

// uploadHistoryDoc is the persisted on-disk shape of the outcome history.
type uploadHistoryDoc struct {
	Version int              `json:"version"`
	Records []*UploadOutcome `json:"records"`
}

// UploadHistoryStore is an opt-in, durable, append-only history of per-upload
// outcomes, reusing the atomic-write + state-dir conventions of the budget
// store (#246). A zero store (enabled=false) is a no-op, so the common
// telemetry-off path performs no I/O.
type UploadHistoryStore struct {
	enabled bool
	path    string
	max     int
	mu      sync.Mutex
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync fsync.Ops
}

// NewUploadHistoryStore resolves the opt-in state. Precedence, matching the
// #246 budget-store convention: the CARGOSHIP_UPLOAD_HISTORY env override
// first, then the provided config location (CostControl.UploadHistoryLocation).
// This is telemetry — default OFF. A "1" or "true" spec enables the default
// state path, and "" is off; any other spec is treated as an explicit file
// path. The env override also takes "0" and the spellings below.
//
// #2664: CARGOSHIP_UPLOAD_HISTORY takes true and false in any spelling the
// config file's boolean keys take (config.ParseBool), as
// cost_control.upload_history_location reads them since #2618.
// CARGOSHIP_UPLOAD_HISTORY=True was the relative path "True", a file in
// whatever directory the command ran in, and =false turned the history on, at
// ./false. configLocation is taken as its reader resolved it: a boolean is ""
// or "true" by then, so any other word is a path (#2664 review: a quoted
// "off" is the path "off", not the history turned off).
func NewUploadHistoryStore(configLocation string) *UploadHistoryStore {
	spec := configLocation
	if env := os.Getenv(UploadHistoryEnv); env != "" {
		spec = uploadHistoryEnvSpec(env)
	}
	switch spec {
	case "":
		return &UploadHistoryStore{}
	case "1", "true":
		path, err := defaultUploadHistoryPath()
		if err != nil {
			return &UploadHistoryStore{}
		}
		return &UploadHistoryStore{enabled: true, path: path, max: defaultUploadHistoryMax}
	default:
		return &UploadHistoryStore{enabled: true, path: spec, max: defaultUploadHistoryMax}
	}
}

// uploadHistoryEnvSpec reads a CARGOSHIP_UPLOAD_HISTORY value as
// NewUploadHistoryStore's spec: "" for 0 or a false spelling, "true" for a
// true one, "1" for 1, else env itself, a path.
func uploadHistoryEnvSpec(env string) string {
	switch word := strings.TrimSpace(env); word {
	case "0":
		return ""
	case "1":
		return word
	default:
		if on, ok := config.ParseBool(word); ok {
			if on {
				return "true"
			}
			return ""
		}
	}
	return env
}

// Enabled reports whether the history is being persisted.
func (s *UploadHistoryStore) Enabled() bool { return s != nil && s.enabled }

// defaultUploadHistoryPath mirrors the budget store's state-dir convention:
// $XDG_DATA_HOME/cargoship, else ~/.cargoship.
func defaultUploadHistoryPath() (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("get home dir: %w", err)
		}
		base = filepath.Join(home, ".cargoship")
	} else {
		base = filepath.Join(base, "cargoship")
	}
	return filepath.Join(base, "upload_history.json"), nil
}

// LoadOutcomes reads the persisted outcome history, oldest-first. A missing
// file (or a disabled store) returns an empty slice, not an error.
func (s *UploadHistoryStore) LoadOutcomes() ([]*UploadOutcome, error) {
	if !s.Enabled() {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

// uploadHistoryKind is the upload history, for the message of one over the
// bound (#3067): its path is configured, so one that isn't cargoship's is
// most likely a path that names another file.
var uploadHistoryKind = &docKind{of: "an upload history", tell: func(limit int64) string {
	return fmt.Sprintf("To tell whether cargoship wrote it, look at how it starts and at its size: cargoship writes JSON, a "+
		"record of a kilobyte or a few for each upload, and keeps only the last %d, so one of its own this size has records "+
		"of over %d KiB each. One that isn't JSON, or holds far fewer records, isn't an upload history: check that %s or "+
		"cost_control.upload_history_location names the file you mean. Until it can be read, no upload is recorded in it, "+
		"and `cargoship cost history` fails. One that is cargoship's has outgrown what this release reads: report it "+
		"(https://github.com/scttfrdmn/cargoship/issues), and move it aside, keeping it; the next upload then starts a new "+
		"history", defaultUploadHistoryMax, limit/defaultUploadHistoryMax>>10, UploadHistoryEnv)
}}

// loadLocked reads and parses the store. Caller must hold s.mu.
func (s *UploadHistoryStore) loadLocked() ([]*UploadOutcome, error) {
	// #3067: to at most the bound, as a budget store's documents are read.
	data, err := readFileBoundedAs(s.path, maxStoreDocBytes, uploadHistoryKind)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read upload history %q: %w", s.path, err)
	}
	var doc uploadHistoryDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse upload history %q: %w", s.path, err)
	}
	return doc.Records, nil
}

// Append adds one outcome to the durable history (read-modify-write under an
// exclusive lock), enforcing the FIFO cap, and writes it back atomically. It is
// a no-op when the store is disabled. A load error on an existing-but-corrupt
// store is surfaced; callers on the upload path treat any error as best-effort
// and must never fail an upload because of it (mirrors persistLedger, #246).
func (s *UploadHistoryStore) Append(outcome *UploadOutcome) error {
	if !s.Enabled() || outcome == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	records, err := s.loadLocked()
	if err != nil {
		return err
	}
	records = append(records, outcome)
	if s.max > 0 && len(records) > s.max {
		records = records[len(records)-s.max:] // FIFO: keep the most recent s.max
	}
	return s.saveLocked(records)
}

// saveLocked writes the history atomically (temp file + rename, 0600). Caller
// must hold s.mu.
func (s *UploadHistoryStore) saveLocked(records []*UploadOutcome) error {
	doc := uploadHistoryDoc{Version: uploadHistoryStoreVersion, Records: records}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal upload history: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create upload history dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".upload-history-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp upload history file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp upload history file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp upload history file: %w", err)
	}
	if err := s.fsync.SyncFile(tmp); err != nil { // #2959: synced before the rename, the directory after
		_ = tmp.Close()
		return fmt.Errorf("sync temp upload history file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp upload history file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("rename upload history into place: %w", err)
	}
	_ = s.fsync.SyncDir(filepath.Dir(s.path)) // best-effort once the file is in place (#2960 review round 2)
	return nil
}

// FileTypeMixFromExtensions builds a metadata-only extension -> count histogram
// from a list of relative paths. Only the lowercased extension (or "none" when
// absent) is retained — never the file name or path. Kept as a helper so the
// caller can assemble the mix from a manifest's file list without this package
// importing pkg/manifest.
func FileTypeMixFromExtensions(exts []string) map[string]int {
	if len(exts) == 0 {
		return nil
	}
	mix := make(map[string]int)
	for _, e := range exts {
		if e == "" {
			e = "none"
		}
		mix[e]++
	}
	return mix
}

// sortOutcomesByTime returns the records sorted oldest-first. Exposed for the
// debug view; the store already persists in append (oldest-first) order.
func sortOutcomesByTime(records []*UploadOutcome) {
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].Timestamp.Before(records[j].Timestamp)
	})
}
