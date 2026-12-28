package fleet

import (
	"bytes"
	"crypto/ed25519"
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
)

// Baseline is the last signed config a writer adopted from its control prefix
// (#1027). The agent checks every pulled config against it: scope widening,
// version rollback, and a return to an unbound signature are all refused. It
// used to live in memory only, so `ghostship run --once` and every restart
// adopted whatever the control prefix held.
type Baseline struct {
	Control   string          `json:"control"`   // ControlLocation the config was pulled from
	WriterID  string          `json:"writer_id"` // the agent's writer id
	Version   int             `json:"version"`   // the config's version field
	Config    []byte          `json:"config"`    // the exact signed bytes
	Signature ConfigSignature `json:"signature"`
	AdoptedAt time.Time       `json:"adopted_at"`

	// RootLinks pins each watch path that is a followed symbolic link
	// (follow_root_symlink) to the directory it resolved to when this writer
	// first backed it up (#1359): watch path -> directory. The agent refuses a
	// path whose link resolves anywhere else. It is the agent's own record, not
	// part of the signed config. A changed config the writer adopts with
	// allow_scope_expansion: true starts with none, so its links are pinned
	// afresh.
	RootLinks map[string]string `json:"root_links,omitempty"`
	// RepinFrom is the directory each pin such a config dropped pointed to,
	// by watch path, kept until the cycle that backs the path up next
	// resolves it (#2712): one that pins the path again, or finds it a
	// directory, no longer a link. That cycle compares the two, so a link
	// repointed on the box, which a widening config lets the writer follow,
	// is told from a first pin: a move is logged at warn, naming both
	// directories, and kept in Repins. An agent before v0.55.0 doesn't write
	// it.
	RepinFrom map[string]string `json:"repin_from,omitempty"`
	// Repins is each such move, by watch path, which the writer reports in
	// every heartbeat (SourceStatus.RepinnedFrom) until it adopts a later
	// config version (#2712). An agent before v0.55.0 doesn't write it.
	Repins map[string]Repin `json:"repins,omitempty"`
	// DirPins pins each followed watch path that the cycle that resolved
	// its dropped pin (RepinFrom) found a directory, no longer a link, to
	// itself, as it resolves (#2731): watch path -> directory. A link made
	// there later is then a move, refused as a link's is. It is kept apart
	// from RootLinks so that an agent before v0.55.0, which doesn't read it,
	// backs the directory up as it did: that agent refuses a path RootLinks
	// pins once no link reaches it.
	DirPins map[string]string `json:"dir_pins,omitempty"`
}

// Repin is a move of a followed symbolic-link watch path that a changed
// config with allow_scope_expansion let the writer make (#2712): From is the
// directory the path was pinned to before that config dropped its pins, To
// the directory the writer backs up now, the one it pinned the path to, or
// the watch path itself once it is a directory, no longer a link, which
// NotALink says. At is when the writer found it.
type Repin struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	NotALink bool      `json:"not_a_link,omitempty"`
	At       time.Time `json:"at"`
}

// Bound reports whether the baseline's signature was bound to the writer and
// control location (format 2). Once it is, an unbound config is refused.
func (b *Baseline) Bound() bool { return b.Signature.Bound() }

// BaselineStore keeps one Baseline per writer and control location, as a file
// under dir.
type BaselineStore struct {
	dir string
	// beforeLock, when set, runs in Lock between the lock file's open and
	// its lock, with the lock file's path: a test's way to change the file
	// there (#1769 review).
	beforeLock func(path string)
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync fsync.Ops
}

// DefaultBaselineDir is ~/.cargoship/fleet-baseline, next to the manifest cache,
// so the compose file's state volume keeps it across container recreates.
func DefaultBaselineDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return filepath.Join(home, ".cargoship", "fleet-baseline"), nil
}

// NewBaselineStore returns a store under dir, DefaultBaselineDir when empty.
func NewBaselineStore(dir string) (*BaselineStore, error) {
	if dir == "" {
		d, err := DefaultBaselineDir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	return &BaselineStore{dir: dir}, nil
}

// Dir returns the directory the store keeps its baselines in.
func (s *BaselineStore) Dir() string { return s.dir }

// ConfigDigest names config bytes in a refusal: the hex SHA-256, as
// `shasum -a 256` prints it. The baseline store's refusals and the agent's
// use it alike, so an operator can match one digest across them (#2408).
func ConfigDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Path returns the file holding the baseline for writerID at control.
func (s *BaselineStore) Path(control, writerID string) string {
	sum := sha256.Sum256([]byte(control + "\x00" + writerID))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// ErrNoBaseline means the store holds no baseline file for this writer, as on
// its first start.
var ErrNoBaseline = errors.New("no fleet config baseline")

// ErrBaselineUnverified means a baseline file is intact and for this writer
// and control location, but its signature no longer verifies against the
// trusted key, as after a signing-key rotation (#1337). Load returns the
// baseline together with an error wrapping it: the config must not run, but
// it still records what the writer last adopted.
var ErrBaselineUnverified = errors.New("no longer verifies against the trusted public key")

// Load returns the baseline for writerID at control, re-verifying its
// signature against pub. It returns an error wrapping ErrNoBaseline when there
// is none, and the baseline with an error wrapping ErrBaselineUnverified when
// its signature doesn't verify against pub. Any other error means a file
// exists but records nothing trustworthy (unreadable, damaged, or for another
// writer or location); the caller decides what that means.
func (s *BaselineStore) Load(control, writerID string, pub ed25519.PublicKey) (*Baseline, error) {
	path := s.Path(control, writerID)
	data, err := os.ReadFile(path) // #nosec G304 -- a fixed name under the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w for writer %q at %s", ErrNoBaseline, writerID, control)
	}
	if err != nil {
		return nil, fmt.Errorf("read fleet config baseline %s: %w", path, err)
	}
	var b Baseline
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse fleet config baseline %s: %w", path, err)
	}
	if b.Control != control || b.WriterID != writerID {
		return nil, fmt.Errorf("fleet config baseline %s is for writer %q at %s, not writer %q at %s",
			path, b.WriterID, b.Control, writerID, control)
	}
	if _, err := VerifyConfig(pub, b.Config, b.Signature, writerID, control); err != nil {
		return &b, fmt.Errorf("fleet config baseline %s %w: %w", path, ErrBaselineUnverified, err)
	}
	return &b, nil
}

// ErrBaselineSuperseded means the store holds a verified baseline of a higher
// version than the one being saved (#1614): another process for the writer
// adopted a newer config since this one read the baseline. Save keeps the
// newer one, and the caller reloads it before it saves again.
var ErrBaselineSuperseded = errors.New("superseded by a newer baseline")

// ErrBaselineVersionTaken means the store holds a verified baseline of the
// same version as the one being saved, but another config (#2408): another
// process for the writer adopted that version first. A version names one
// config (#1337), so Save keeps the saved one, and the caller reloads it
// before it saves again, as for ErrBaselineSuperseded.
var ErrBaselineVersionTaken = errors.New("another config is saved under that version")

// ErrBaselineBound means the store holds a verified baseline whose signature
// is bound to the writer and control location (format 2), and the one being
// saved isn't (#2408): another process for the writer adopted a bound
// config, and once a writer has, it refuses an unbound one (#1027). Save keeps
// the bound one, and the caller reloads it before it saves again, as for
// ErrBaselineSuperseded.
var ErrBaselineBound = errors.New("the saved baseline's signature is bound, and this one's isn't")

// Save records b as the baseline for its writer and control location. It writes a
// temporary file and renames it over the old one, so a crash leaves either the
// old baseline or the new one. Over a baseline that verifies against pub, it
// refuses:
//   - b of a lower version, with an error wrapping ErrBaselineSuperseded
//     (#1614): saving it would let a restart accept b's version again;
//   - b of the same version with other config bytes, with an error wrapping
//     ErrBaselineVersionTaken (#2408): a version names one config (#1337);
//   - b with an unbound signature when the saved one is bound, with an error
//     wrapping ErrBaselineBound (#2408): a writer that adopted a bound config
//     refuses an unbound one (#1027).
//
// The caller checked b against the config it runs, which may be older than
// the saved one, so these are the checks it couldn't make. The same bytes,
// re-signed bound or with other pins, are saved. A saved baseline that
// doesn't verify (a rotated key, or a signature format this build doesn't
// know), or doesn't parse, is replaced, as the caller already decided what it
// records.
//
// The check is a Load and then a rename, not one atomic step: a baseline
// saved between the two is replaced. The lock (Lock) is what keeps that from
// happening. `ghostship run` takes the writer's lock before it loads or saves
// the baseline and holds it until it exits, so no other agent for the writer
// saves in between. Where the lock doesn't hold, this check only narrows the
// window (review round 2 of #1614): on a network file system whose locks
// another host doesn't see, or for an agent that runs without it because it
// can't create the lock file, which can't write a baseline either.
func (s *BaselineStore) Save(b Baseline, pub ed25519.PublicKey) error {
	if cur, err := s.Load(b.Control, b.WriterID, pub); err == nil {
		switch {
		case cur.Version > b.Version:
			return fmt.Errorf("fleet config baseline %s holds version %d, above version %d, so another process for writer %q "+
				"adopted a newer config (#1614): %w", s.Path(b.Control, b.WriterID), cur.Version, b.Version, b.WriterID, ErrBaselineSuperseded)
		case cur.Version == b.Version && !bytes.Equal(cur.Config, b.Config):
			// The digests in the order the agent's #1337 refusal prints
			// them: the config being adopted, then the saved one.
			return fmt.Errorf("fleet config baseline %s holds a different config at version %d (this config sha256 %s; saved baseline sha256 %s), "+
				"so another process for writer %q adopted that version first, and a version names one config (#1337, #2408): %w",
				s.Path(b.Control, b.WriterID), cur.Version, ConfigDigest(b.Config), ConfigDigest(cur.Config), b.WriterID, ErrBaselineVersionTaken)
		case cur.Bound() && !b.Bound():
			return fmt.Errorf("fleet config baseline %s holds version %d signed bound to writer %q and its control prefix, and "+
				"version %d's signature isn't bound (the old format), so another process for the writer adopted a bound config, "+
				"and a writer that has adopted one refuses an unbound one (#1027, #2408): %w",
				s.Path(b.Control, b.WriterID), cur.Version, b.WriterID, b.Version, ErrBaselineBound)
		}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create fleet config baseline directory %s: %w", s.dir, err)
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal fleet config baseline: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".baseline-*.tmp")
	if err != nil {
		return fmt.Errorf("write fleet config baseline: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after the rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write fleet config baseline: %w", err)
	}
	// Strict, as v0.55.0 synced it: the baseline is the reference for scope
	// widenings and rollbacks, so a filesystem that can't sync it fails the
	// save (#2959).
	if err := s.fsync.SyncFileStrict(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write fleet config baseline: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write fleet config baseline: %w", err)
	}
	path := s.Path(b.Control, b.WriterID)
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write fleet config baseline %s: %w", path, err)
	}
	// #2959: and the directory, or a power loss can bring back the baseline
	// before it; best-effort once the baseline is in place (#2960 review
	// round 2).
	_ = s.fsync.SyncDir(s.dir)
	return nil
}
