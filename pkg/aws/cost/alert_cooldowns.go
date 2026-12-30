package cost

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// alertCooldownsFile is the name of the cooldown file of a Manager on a store
// that has no name to key it by (#1680). Each local and s3:// store has a file
// of its own, alert_cooldowns-<hash>.json (alertCooldownsPath).
const alertCooldownsFile = "alert_cooldowns.json"

// cooldownMtimeTick bounds a filesystem's mtime resolution: a file whose mtime
// was this recent when c looked can be rewritten without its mtime changing.
// FAT's is 2s; most are much finer.
const cooldownMtimeTick = 2 * time.Second

// Why reserve refused a key.
const (
	cooldownHeld    = "delivered within the cooldown period"
	cooldownSending = "being sent by another check"
)

// cooldownEntry is one delivery: when, and until when it holds the key back,
// which is the delivering process's cooldown period after it.
type cooldownEntry struct {
	at, until time.Time
}

// fileStamp is what a stat said about the cooldown file, and when.
type fileStamp struct {
	exists bool
	mod    time.Time
	size   int64
	looked time.Time
}

// unchanged reports whether fi is the file s saw, as far as a stat can tell.
// It can't while the file's mtime was within one mtime tick of when s looked:
// a rewrite of the same size in that tick leaves mtime and size as they were.
// os.SameFile doesn't help: on Windows it compares the files by path, so a
// file replaced by a rename is the same file (the #1679 review, round 5).
func (s fileStamp) unchanged(fi os.FileInfo) bool {
	return s.exists && s.looked.Sub(s.mod) >= cooldownMtimeTick &&
		fi.ModTime().Equal(s.mod) && fi.Size() == s.size
}

// stampOf is a stamp of fi, looked at now.
func stampOf(fi os.FileInfo, now time.Time) fileStamp {
	return fileStamp{exists: true, mod: fi.ModTime(), size: fi.Size(), looked: now}
}

// alertCooldowns records when each cooldown key last delivered (#1605).
//
// The notifiers one Manager builds share one (a notifier rebuilt for a new
// alert config keeps its predecessor's), so it is guarded by a mutex: the map
// was read and written by both with no lock (the #1679 review). A send
// reserves its key first and holds it until the send ends, so two checks
// running at once can't both deliver one alert.
//
// With a path it is kept in a file too (#1680), so the processes on one host
// share it. It lived only in the memory of the process that sent the alerts,
// so each new CLI process started with none: an hourly cron `upload`, or
// `fleet monitor --once`, re-sent every alert it found, every hour. Every
// check re-reads the file when it changed since this process last read or
// wrote it, so a long-running `fleet monitor` or `ghostship run` is held by an
// alert a cron run sent since it started. A re-read merges the file's entries
// into this process's, keeping the later delivery of each key, so a process
// whose own save failed still holds what it delivered. A delivery re-reads it,
// adds its entry, drops the expired ones, and replaces it atomically (a
// temporary file and a rename). Two processes delivering at the same moment
// can still lose one entry between them, which costs one repeated alert. A
// file that is missing is an empty cooldown, and one deleted clears them; one
// that can't be read holds nothing back, with a warning.
type alertCooldowns struct {
	mu      sync.Mutex
	entries map[cooldownKey]cooldownEntry
	sending map[cooldownKey]bool // reserved by a send in progress
	path    string               // "" keeps them in memory only
	seen    fileStamp            // the file as last read or written
	// statFailed is set while the file can't be checked, so that is
	// warned about once.
	statFailed bool
	logger     *slog.Logger
	now        func() time.Time // time.Now outside tests
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync fsync.Ops
}

// newAlertCooldowns returns cooldowns kept in memory only.
func newAlertCooldowns() *alertCooldowns {
	return &alertCooldowns{
		entries: map[cooldownKey]cooldownEntry{},
		sending: map[cooldownKey]bool{},
		now:     time.Now,
	}
}

// keepIn makes c keep its cooldowns in the file at path as well. logger gets
// the warnings.
func (c *alertCooldowns) keepIn(path string, logger *slog.Logger) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path, c.seen, c.logger = path, fileStamp{}, logger
}

// reserve claims k for a send: it returns "" when k may be sent, and marks it
// as being sent until delivered or release. It returns why not otherwise: k
// delivered less than period ago (on this host, when c has a file), or
// another send of k is in progress in this process.
func (c *alertCooldowns) reserve(k cooldownKey, period time.Duration) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh()
	now := c.now()
	c.prune(now)
	if c.sending[k] {
		return cooldownSending
	}
	if e, ok := c.entries[k]; ok && now.Sub(e.at) < period {
		return cooldownHeld
	}
	c.sending[k] = true
	return ""
}

// release ends k's reservation without a delivery: the send failed.
func (c *alertCooldowns) release(k cooldownKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sending, k)
}

// delivered ends k's reservation and starts its cooldown, held for period,
// and saves it to the file if c has one.
func (c *alertCooldowns) delivered(k cooldownKey, period time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sending, k)
	c.refresh() // another process's deliveries since the last read
	now := c.now()
	c.entries[k] = cooldownEntry{at: now, until: now.Add(period)}
	if c.path == "" {
		return
	}
	c.prune(now)
	if err := c.write(); err != nil {
		c.warn("can't save the alert cooldowns; the next process may repeat this alert", err)
	}
}

// shorten cuts the cooldowns of scope's alerts of kind and condition, on
// every channel, to end at most limit after each was delivered (the #2352
// review). fleet monitor shortens a condition on a pass that finds it clean:
// its cooldown was time-only, so a new failure after a recovery was held back
// for the rest of the cooldown period, 24h by default. Cut short rather than
// ended, so a condition that fails on alternate passes alerts at most once
// per limit, not on every failure. A send in progress keeps its reservation.
// With a path, the file is rewritten with them, so a process that reads it
// next (a cron `fleet monitor --once`) is held back only as long. One that
// read them already keeps its copy, as a re-read keeps what a process holds.
// A shorten that changes nothing writes nothing.
func (c *alertCooldowns) shorten(scope string, kind BudgetAlertType, condition string, limit time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh()
	changed := false
	for k, e := range c.entries {
		if k.scope != scope || k.kind != kind || k.condition != condition {
			continue
		}
		if end := e.at.Add(limit); e.until.After(end) {
			c.entries[k] = cooldownEntry{at: e.at, until: end}
			changed = true
		}
	}
	if !changed || c.path == "" {
		return
	}
	c.prune(c.now())
	if err := c.write(); err != nil {
		c.warn("can't save the alert cooldowns; the next process may hold back an alert for longer", err)
	}
}

// prune drops the entries that no longer hold anything back: past their own
// expiry, the cooldown period of the process that delivered them, so a
// process with a short period doesn't drop a long-running one's entries. A
// long-running fleet monitor kept an entry for every writer, project and type
// it had ever alerted on (#1605). An entry dated in the future (the clock ran
// ahead, then was set back) is dropped too: it would hold its alert back for
// as long as the clock was ahead. c.mu is held.
func (c *alertCooldowns) prune(now time.Time) {
	for k, e := range c.entries {
		if !now.Before(e.until) || e.at.After(now) {
			delete(c.entries, k)
		}
	}
}

// refresh merges the file's entries into c's when the file may have changed
// since c last read or wrote it: another process wrote it. Each key keeps its
// later delivery, so a re-read never drops what this process delivered (its
// save may have failed; the #1679 review, round 5). A file deleted since c
// saw it clears c's entries: that is how they are cleared by hand. It is a
// stat when nothing changed. c.mu is held.
func (c *alertCooldowns) refresh() {
	if c.path == "" {
		return
	}
	looked := time.Now() // the filesystem's clock, not c.now
	fi, err := os.Stat(c.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if !c.statFailed { // once, until the file can be checked again
			c.warn("can't check the alert cooldowns; using the ones this process holds", err)
		}
		c.statFailed = true
		return
	}
	c.statFailed = false
	switch {
	case err != nil: // missing
		if c.seen.exists { // deleted
			c.entries = map[cooldownKey]cooldownEntry{}
		}
		c.seen = fileStamp{}
		return
	case c.seen.unchanged(fi):
		return
	}
	c.seen = stampOf(fi, looked)
	entries, err := c.read()
	if err != nil {
		c.warn("can't read the alert cooldowns; using the ones this process holds, so an alert another process sent may repeat", err)
	}
	for k, e := range entries {
		if have, ok := c.entries[k]; !ok || e.at.After(have.at) {
			c.entries[k] = e
		}
	}
}

// cooldownFileDoc is the cooldown file.
type cooldownFileDoc struct {
	Version   int              `json:"version"`
	Cooldowns []cooldownRecord `json:"cooldowns"`
}

// cooldownRecord is one cooldown key, when it last delivered, and until when
// that holds it back.
type cooldownRecord struct {
	Scope     string          `json:"scope"`
	Type      BudgetAlertType `json:"type"`
	Condition string          `json:"condition,omitempty"`
	Channel   string          `json:"channel"`
	At        time.Time       `json:"at"`
	Until     time.Time       `json:"until"`
}

// alertCooldownsKind is an alert cooldowns file, for the message of one
// over the bound (#3067).
var alertCooldownsKind = &docKind{of: "an alert cooldowns file", tell: func(limit int64) string {
	return fmt.Sprintf("To tell whether cargoship wrote it, look at how it starts and at its size: cargoship writes JSON, a "+
		"few hundred bytes for each alert it holds back, and drops each once its cooldown ends, so one of its own this size "+
		"holds over %d of them. One that isn't JSON, or holds far fewer, another writer made. It holds no budget data, only "+
		"when each alert was last sent: until it can be read, each process goes by the cooldowns it holds, so an alert "+
		"another process sent may repeat, and the next alert delivered replaces it with those", limit/512)
}}

// read returns the file's entries: none, and the error, when it can't be read
// or decoded. c.mu is held.
func (c *alertCooldowns) read() (map[cooldownKey]cooldownEntry, error) {
	out := map[cooldownKey]cooldownEntry{}
	b, err := readFileBoundedAs(c.path, maxStoreDocBytes, alertCooldownsKind) // #3067
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("read %s: %w", c.path, err)
	}
	var doc cooldownFileDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return out, fmt.Errorf("decode %s: %w", c.path, err)
	}
	for _, r := range doc.Cooldowns {
		k := cooldownKey{scope: r.Scope, kind: r.Type, condition: r.Condition, channel: r.Channel}
		if have, ok := out[k]; !ok || r.At.After(have.at) {
			out[k] = cooldownEntry{at: r.At, until: r.Until}
		}
	}
	return out, nil
}

// write replaces the file with c's entries, atomically, and remembers it so
// the next check doesn't re-read it. c.mu is held.
func (c *alertCooldowns) write() error {
	doc := cooldownFileDoc{Version: 1, Cooldowns: make([]cooldownRecord, 0, len(c.entries))}
	for k, e := range c.entries {
		doc.Cooldowns = append(doc.Cooldowns, cooldownRecord{
			Scope: k.scope, Type: k.kind, Condition: k.condition, Channel: k.channel,
			At: e.at.UTC(), Until: e.until.UTC(),
		})
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode alert cooldowns: %w", err)
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".alert_cooldowns-*.tmp")
	if err != nil {
		return fmt.Errorf("create a temporary file in %s: %w", dir, err)
	}
	_, werr := tmp.Write(b)
	serr := c.fsync.SyncFile(tmp) // #2959: synced before the rename, the directory after
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("replace %s: %w", c.path, err)
	}
	looked := time.Now()
	if fi, err := os.Stat(c.path); err == nil {
		c.seen = stampOf(fi, looked)
	}
	if err := c.fsync.SyncDir(dir); err != nil { // best-effort once the file is in place (#2960 review round 2)
		c.warn("the alert cooldowns are saved, but their directory couldn't be synced, so a power loss may "+
			"bring back the ones before", err)
	}
	return nil
}

// warn logs msg about the file with err.
func (c *alertCooldowns) warn(msg string, err error) {
	logger := c.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn(msg, "file", c.path, "error", err)
}

// alertCooldownsPath is the cooldown file for a Manager on store: in this
// host's data directory (~/.cargoship, or $XDG_DATA_HOME/cargoship), named
// for the store, so each store's cooldowns stay apart and they are per host or
// container. They were kept beside a local store's file, so a store on NFS or
// EFS shared them between hosts, which an unlocked read, modify and rename
// can't do safely (the #1679 review, round 5).
func alertCooldownsPath(store BudgetStore) (string, error) {
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	name, err := storeName(store)
	if err != nil {
		return "", err
	}
	if name == "" {
		return filepath.Join(dir, alertCooldownsFile), nil
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name)) // a hash.Hash never returns an error
	return filepath.Join(dir, fmt.Sprintf("alert_cooldowns-%016x.json", h.Sum64())), nil
}

// storeName names store for its cooldown file: a local store by its file's
// absolute path, an s3:// store by its bucket and prefix, and any other store
// "".
func storeName(store BudgetStore) (string, error) {
	var local *localStore
	switch s := store.(type) {
	case localStore:
		local = &s
	case *localStore:
		local = s
	case *s3Store:
		if s != nil {
			return "s3://" + s.bucket + "/" + s.prefix, nil
		}
	}
	if local == nil {
		return "", nil
	}
	f, err := local.file()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(f)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", f, err)
	}
	return abs, nil
}
