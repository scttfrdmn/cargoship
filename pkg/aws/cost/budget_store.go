package cost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// budgetStoreEnvOverride lets callers (notably tests) redirect the budget store
// to a scratch location instead of the user's home directory.
const budgetStoreEnvOverride = "CARGOSHIP_BUDGET_STORE"

// budgetStorePath returns the path to the persisted budget store file:
//   - $CARGOSHIP_BUDGET_STORE if set to a file path, else
//   - $XDG_DATA_HOME/cargoship/budgets.json, else
//   - ~/.cargoship/budgets.json
//
// A CARGOSHIP_BUDGET_STORE URL (s3://bucket/prefix) names the S3 store, not a
// file. The local copy kept alongside an S3 store is a file of its own
// (s3MirrorPath, #1776). It used to be a relative path made from the URL,
// under whatever directory cargoship ran in (#1317), and then the default
// file.
//
// This mirrors the state-dir convention used by the restore and resume packages.
func budgetStorePath() (string, error) {
	if override := os.Getenv(budgetStoreEnvOverride); override != "" && !isStoreURL(override) {
		return override, nil
	}
	base, err := dataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "budgets.json"), nil
}

// s3MirrorsDir is the directory in the data directory that holds the S3
// stores' local mirrors, one directory for each location (s3MirrorPath).
const s3MirrorsDir = "budget-mirrors"

// s3MirrorPath is the file of the local mirror of the S3 store at bucket and
// prefix, the copy it serves while S3 can't be read: budgets.json in a
// directory of the location's own, named for a hash of s3://bucket/prefix, in
// this host's data directory. The mirror of its accrual ledger is the file
// beside it (accrualSibling).
//
// It was budgetStorePath, the default local store's file or the
// CARGOSHIP_BUDGET_STORE file, for every S3 store (#1776). So a host that used
// a local store and an S3 store read each one's budgets as the other's, and a
// host that used two S3 stores served one's budgets for the other while S3
// was down.
func s3MirrorPath(bucket, prefix string) (string, error) {
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("s3://" + bucket + "/" + prefix))
	return filepath.Join(dir, s3MirrorsDir, hex.EncodeToString(sum[:8]), "budgets.json"), nil
}

// dataDir is cargoship's data directory on this host:
// $XDG_DATA_HOME/cargoship, else ~/.cargoship.
func dataDir() (string, error) {
	if base := os.Getenv("XDG_DATA_HOME"); base != "" {
		return filepath.Join(base, "cargoship"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(home, ".cargoship"), nil
}

// StoreExists reports whether the budget store spec names a store that has been
// configured or written, so a caller can tell "no budget was ever set" apart from
// "the budgets can't be read" (#1078). An s3:// spec always counts: the user
// pointed CargoShip at that store, and so does a spec that can't be parsed.
// Otherwise it is the local store file (the spec's path, or the default), which
// counts when it exists or when its presence can't be checked.
func StoreExists(spec string) bool {
	if isS3, _, _, err := parseStoreSpec(spec); isS3 || err != nil {
		return true
	}
	path, err := localStore{path: spec}.file()
	if err != nil {
		return false // no home directory: no local store can exist
	}
	_, err = os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// StoreLocation returns the store a budget store spec names, for comparing and
// reporting stores (#1330): "s3://bucket/prefix/" for an S3 store, else the
// absolute path of the local store file ("" is the default file).
func StoreLocation(spec string) (string, error) {
	isS3, bucket, prefix, err := parseStoreSpec(spec)
	if err != nil {
		return "", err
	}
	if isS3 {
		return "s3://" + bucket + "/" + prefix, nil
	}
	path, err := localStore{path: spec}.file()
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

// SameStore reports whether budget store specs a and b name the same store:
// one S3 bucket and prefix, or one local file. A spec that can't be resolved
// matches nothing.
func SameStore(a, b string) bool {
	la, errA := StoreLocation(a)
	lb, errB := StoreLocation(b)
	return errA == nil && errB == nil && la == lb
}

// localStore is the default BudgetStore: a single JSON document on the local
// filesystem, written atomically. Its Token is a content hash of the file a
// Load read; Save takes a lock file, re-reads, and refuses with
// ErrBudgetStoreConflict if the file changed since (#1031).
type localStore struct {
	// path is the store file: a local-path store spec (#1317). Empty selects
	// budgetStorePath, the CARGOSHIP_BUDGET_STORE file or the default.
	path string
}

// file returns the path of the store file.
func (s localStore) file() (string, error) {
	if s.path != "" {
		return s.path, nil
	}
	return budgetStorePath()
}

const (
	// localTokenAbsent is the Token for a store file that did not exist at Load.
	localTokenAbsent Token = "absent"

	// storeLockStaleAfter is how old a lock file must be before a writer treats it
	// as left behind by a crashed process and removes it. A save holds the lock
	// for milliseconds.
	storeLockStaleAfter = 30 * time.Second

	// storeLockWait bounds how long a writer waits for a live lock.
	storeLockWait = 10 * time.Second

	storeLockPoll = 5 * time.Millisecond
)

// localToken returns the concurrency token for store bytes read from disk.
func localToken(data []byte) Token {
	sum := sha256.Sum256(data)
	return Token("sha256:" + hex.EncodeToString(sum[:]))
}

// corruptStoreError wraps a parse failure of the store at path so it names the
// file, says what to do, and matches ErrBudgetStoreCorrupt.
func corruptStoreError(path string, err error) error {
	return fmt.Errorf("%w: \"%s\": %v (budgets cannot be enforced from it; cargoship will not overwrite it, so repair the file or move it aside)",
		ErrBudgetStoreCorrupt, path, err)
}

// readLocalStore reads and parses the store file. A missing file is an empty,
// current-version state with the absent token.
func readLocalStore(path string) (LedgerState, Token, error) {
	data, err := readStoreFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return LedgerState{Version: StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{}}, localTokenAbsent, nil
		}
		if isStoreDocTooLarge(err) {
			return LedgerState{}, "", corruptStoreError(path, err)
		}
		return LedgerState{}, "", fmt.Errorf("read budget store %q: %w", path, err)
	}
	state, err := decodeLedgerState(data)
	if err != nil {
		return LedgerState{}, "", corruptStoreError(path, err)
	}
	return state, localToken(data), nil
}

// modTime is when s's file was last written; zero when that can't be told.
func (s localStore) modTime() time.Time {
	path, err := s.file()
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// Load reads the persisted budget document. A missing file is not an error —
// it returns an empty, current-version state (the store simply hasn't been
// written yet). Legacy pre-versioning files (a bare
// map[string]config.ProjectBudget) are migrated in memory to the current shape;
// they're rewritten in the new shape on the next Save. An unparseable file is an
// error wrapping ErrBudgetStoreCorrupt.
func (s localStore) Load() (LedgerState, Token, error) {
	path, err := s.file()
	if err != nil {
		return LedgerState{}, "", err
	}
	return readLocalStore(path)
}

// Save writes the budget document atomically (temp file in the same dir, then
// rename) so a crash mid-write can't corrupt the store. The file is written
// 0600 since budgets may reference grant numbers.
//
// Under a lock file it re-reads the store first: an unparseable file is never
// overwritten (ErrBudgetStoreCorrupt), and a non-empty token that no longer
// matches the file is a conflict (ErrBudgetStoreConflict). An empty token skips
// only the conflict check.
func (s localStore) Save(state LedgerState, token Token) error {
	if state.Version == 0 {
		state.Version = StoreVersion
	}
	if state.ProjectBudgets == nil {
		state.ProjectBudgets = map[string]config.ProjectBudget{}
	}
	path, err := s.file()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal budget store: %w", err)
	}
	unlock, err := lockStoreFile(path)
	if err != nil {
		return err
	}
	defer unlock()

	_, current, err := readLocalStore(path)
	if err != nil {
		return err
	}
	if token != "" && token != current {
		return fmt.Errorf("save budget store \"%s\": %w", path, ErrBudgetStoreConflict)
	}
	return atomicWriteFile(path, data)
}

// lockStoreFile takes an exclusive lock on the store at path by creating
// path+".lock" with O_EXCL, waiting up to storeLockWait for another writer. A
// lock older than storeLockStaleAfter was left by a crashed process and is
// removed. On Windows a lock file that another writer is removing refuses the
// create with a sharing error rather than "exists"; that is waited out too.
// The returned func releases the lock.
func lockStoreFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create budget store dir: %w", err)
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(storeLockWait)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) //nolint:gosec // derived from the store path
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			// A lock that can't be removed is broken as stale by the next writer.
			return func() { _ = removeStoreFile(lockPath) }, nil
		}
		if !errors.Is(err, fs.ErrExist) && !isTransientFileError(err) {
			return nil, fmt.Errorf("lock budget store \"%s\": %w", path, err)
		}
		if fi, sErr := os.Stat(lockPath); sErr == nil && time.Since(fi.ModTime()) > storeLockStaleAfter {
			_ = removeStoreFile(lockPath) // if this fails, the create below keeps waiting
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("budget store \"%s\" is locked by another cargoship process; if none is running, remove \"%s\"", path, lockPath)
		}
		time.Sleep(storeLockPoll)
	}
}

// decodeLedgerState parses budget-store bytes, migrating the legacy format
// (a bare map[string]config.ProjectBudget with no "version" field) to the
// current LedgerState shape. Detection: a versioned document has a top-level
// "version" key; a legacy document's top-level keys are all project IDs.
func decodeLedgerState(data []byte) (LedgerState, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return LedgerState{}, err
	}
	// New format: has "version" (and/or "project_budgets").
	if _, ok := probe["version"]; ok {
		var state LedgerState
		if err := json.Unmarshal(data, &state); err != nil {
			return LedgerState{}, err
		}
		if state.ProjectBudgets == nil {
			state.ProjectBudgets = map[string]config.ProjectBudget{}
		}
		return state, nil
	}
	// Legacy format: a bare map of project ID -> ProjectBudget.
	var legacy map[string]config.ProjectBudget
	if err := json.Unmarshal(data, &legacy); err != nil {
		return LedgerState{}, err
	}
	if legacy == nil {
		legacy = map[string]config.ProjectBudget{}
	}
	return LedgerState{Version: StoreVersion, ProjectBudgets: legacy}, nil
}

// atomicWriteFile writes data to path via a temp file in the same directory
// followed by a rename, creating the parent dir 0700 and the file 0600.
func atomicWriteFile(path string, data []byte) error {
	return atomicWriteFileOps(fsync.Ops{}, path, data)
}

// atomicWriteFileOps is atomicWriteFile with the fsyncs it makes, so the file
// survives a power loss whole (#2959); a test replaces them.
func atomicWriteFileOps(ops fsync.Ops, path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create budget store dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".budgets-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp budget file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp budget file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp budget file: %w", err)
	}
	if err := ops.SyncFile(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp budget file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp budget file: %w", err)
	}
	// On Windows a reader's open handle refuses the replace for a moment;
	// replaceFile waits it out instead of dropping the save (#1031).
	if err := replaceFile(tmpName, path); err != nil {
		return fmt.Errorf("rename budget store into place: %w", err)
	}
	_ = ops.SyncDir(filepath.Dir(path)) // best-effort once the file is in place (#2960 review round 2)
	return nil
}

// loadProjectBudgets reads persisted project budgets (limits only). A missing
// file is not an error (returns an empty map). Retained as a thin adapter over
// localStore for callers that only need the limits view.
func loadProjectBudgets() (map[string]config.ProjectBudget, error) {
	state, _, err := localStore{}.Load()
	if err != nil {
		return nil, err
	}
	if state.ProjectBudgets == nil {
		return map[string]config.ProjectBudget{}, nil
	}
	return state.ProjectBudgets, nil
}

// saveProjectBudgets writes project budgets (limits only), preserving any
// existing recorded ledger in the store so a limits update can't clobber spend
// history (#246). Retained as a thin adapter over localStore.
func saveProjectBudgets(budgets map[string]config.ProjectBudget) error {
	store := localStore{}
	state, tok, err := store.Load()
	if err != nil {
		return err
	}
	state.ProjectBudgets = budgets
	return store.Save(state, tok)
}
