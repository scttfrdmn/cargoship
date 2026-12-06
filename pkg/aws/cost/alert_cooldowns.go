package cost

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// alertCooldownsFile is the name of the file a Manager's notifier keeps its
// cooldowns in (#1680).
const alertCooldownsFile = "alert_cooldowns.json"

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
// alert a cron run sent since it started. A delivery re-reads it, adds its
// entry, drops the expired ones, and replaces it atomically (a temporary file
// and a rename). Two processes delivering at the same moment can still lose
// one entry between them, which costs one repeated alert. A file that is
// missing, or deleted, is an empty cooldown; so is one that can't be read,
// with a warning.
type alertCooldowns struct {
	mu      sync.Mutex
	entries map[cooldownKey]cooldownEntry
	sending map[cooldownKey]bool // reserved by a send in progress
	path    string               // "" keeps them in memory only
	seen    os.FileInfo          // the file as last read or written; nil when there was none
	// statFailed is set while the file can't be checked, so that is
	// warned about once.
	statFailed bool
	logger     *slog.Logger
	now        func() time.Time // time.Now outside tests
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
	c.path, c.seen, c.logger = path, nil, logger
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

// refresh replaces the entries with the file's when the file changed since c
// last read or wrote it: another process wrote it, or someone deleted it to
// clear the cooldowns. It is a stat when nothing changed. c.mu is held.
func (c *alertCooldowns) refresh() {
	if c.path == "" {
		return
	}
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
		if c.seen != nil { // deleted
			c.seen, c.entries = nil, map[cooldownKey]cooldownEntry{}
		}
		return
	case c.seen != nil && os.SameFile(c.seen, fi) && fi.ModTime().Equal(c.seen.ModTime()) && fi.Size() == c.seen.Size():
		return // unchanged
	}
	c.seen = fi
	entries, err := c.read()
	if err != nil {
		c.warn("can't read the alert cooldowns; starting with none, so an alert sent recently may repeat", err)
	}
	c.entries = entries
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

// read returns the file's entries: none, and the error, when it can't be read
// or decoded. c.mu is held.
func (c *alertCooldowns) read() (map[cooldownKey]cooldownEntry, error) {
	out := map[cooldownKey]cooldownEntry{}
	b, err := os.ReadFile(c.path)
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
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("replace %s: %w", c.path, err)
	}
	if fi, err := os.Stat(c.path); err == nil {
		c.seen = fi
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

// alertCooldownsPath is the cooldown file for a Manager on store: beside the
// file of a local store (the default, CARGOSHIP_BUDGET_STORE's, or the one
// --store or cost_control.budget_store_location names), and for an s3://
// store in this host's data directory, so it is per host either way.
func alertCooldownsPath(store BudgetStore) (string, error) {
	var local *localStore
	switch s := store.(type) {
	case localStore:
		local = &s
	case *localStore:
		if s != nil {
			local = s
		}
	}
	if local != nil {
		f, err := local.file()
		if err != nil {
			return "", err
		}
		return filepath.Join(filepath.Dir(f), alertCooldownsFile), nil
	}
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, alertCooldownsFile), nil
}
