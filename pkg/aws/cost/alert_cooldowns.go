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
// cooldowns in, beside the budget store's local file (#1680).
const alertCooldownsFile = "alert_cooldowns.json"

// alertCooldowns records when each cooldown key last delivered (#1605).
//
// The notifiers one Manager builds share one (a notifier rebuilt for a new
// alert config keeps its predecessor's), so it is guarded by a mutex: the map
// was read and written by both with no lock (the #1679 review).
//
// With a path it is kept in a file too (#1680), so the processes on one host
// share it. It lived only in the memory of the process that sent the alerts,
// so each new CLI process started with none: an hourly cron `upload`, or
// `fleet monitor --once`, re-sent every alert it found, every hour. The file
// is read on first use, and written after each delivery: re-read and merged
// first, so another process's entries survive, with the entries past the
// cooldown period dropped, then replaced atomically (a temporary file and a
// rename). Two processes delivering at the same moment can still lose one
// entry between them, which costs one repeated alert. A file that is missing
// or can't be read is an empty cooldown, with a warning for the second.
type alertCooldowns struct {
	mu     sync.Mutex
	at     map[cooldownKey]time.Time
	path   string // "" keeps them in memory only
	loaded bool
	logger *slog.Logger
}

// newAlertCooldowns returns cooldowns kept in memory only.
func newAlertCooldowns() *alertCooldowns {
	return &alertCooldowns{at: map[cooldownKey]time.Time{}}
}

// keepIn makes c keep its cooldowns in the file at path as well, read when
// they are first needed. logger gets the warnings.
func (c *alertCooldowns) keepIn(path string, logger *slog.Logger) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path, c.loaded, c.logger = path, false, logger
}

// held reports whether k delivered less than period ago.
func (c *alertCooldowns) held(k cooldownKey, period time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	c.prune(period)
	at, ok := c.at[k]
	return ok && time.Since(at) < period
}

// delivered starts k's cooldown now, and saves it to the file if c has one.
func (c *alertCooldowns) delivered(k cooldownKey, period time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	c.at[k] = time.Now()
	if c.path == "" {
		return
	}
	c.merge(c.read()) // another process's deliveries since the load
	c.prune(period)
	if err := c.write(); err != nil {
		c.warn("can't save the alert cooldowns; the next process may repeat this alert", err)
	}
}

// prune drops the entries that no longer hold anything back, older than the
// cooldown period (#1605): a long-running fleet monitor kept an entry for every
// writer, project and type it had ever alerted on. c.mu is held.
func (c *alertCooldowns) prune(period time.Duration) {
	for k, at := range c.at {
		if time.Since(at) >= period {
			delete(c.at, k)
		}
	}
}

// load reads the file the first time c needs its entries. c.mu is held.
func (c *alertCooldowns) load() {
	if c.loaded || c.path == "" {
		return
	}
	c.loaded = true
	c.merge(c.read())
}

// merge takes each of entries that is later than c's own. c.mu is held.
func (c *alertCooldowns) merge(entries map[cooldownKey]time.Time) {
	for k, at := range entries {
		if have, ok := c.at[k]; !ok || at.After(have) {
			c.at[k] = at
		}
	}
}

// cooldownFileDoc is the cooldown file.
type cooldownFileDoc struct {
	Version   int              `json:"version"`
	Cooldowns []cooldownRecord `json:"cooldowns"`
}

// cooldownRecord is one cooldown key and when it last delivered.
type cooldownRecord struct {
	Scope     string          `json:"scope"`
	Type      BudgetAlertType `json:"type"`
	Condition string          `json:"condition,omitempty"`
	Channel   string          `json:"channel"`
	At        time.Time       `json:"at"`
}

// read returns the file's entries: none when it is missing or can't be read,
// with a warning for the second. c.mu is held.
func (c *alertCooldowns) read() map[cooldownKey]time.Time {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var doc cooldownFileDoc
	if err == nil {
		err = json.Unmarshal(b, &doc)
	}
	if err != nil {
		c.warn("can't read the alert cooldowns; starting with none, so an alert sent recently may repeat", err)
		return nil
	}
	out := make(map[cooldownKey]time.Time, len(doc.Cooldowns))
	for _, r := range doc.Cooldowns {
		out[cooldownKey{scope: r.Scope, kind: r.Type, condition: r.Condition, channel: r.Channel}] = r.At
	}
	return out
}

// write replaces the file with c's entries, atomically. c.mu is held.
func (c *alertCooldowns) write() error {
	doc := cooldownFileDoc{Version: 1, Cooldowns: make([]cooldownRecord, 0, len(c.at))}
	for k, at := range c.at {
		doc.Cooldowns = append(doc.Cooldowns, cooldownRecord{Scope: k.scope, Type: k.kind, Condition: k.condition, Channel: k.channel, At: at.UTC()})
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

// alertCooldownsPath is the cooldown file for this host: beside the budget
// store's local file, in cargoship's data directory (or beside the file
// CARGOSHIP_BUDGET_STORE names).
func alertCooldownsPath() (string, error) {
	store, err := budgetStorePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(store), alertCooldownsFile), nil
}
