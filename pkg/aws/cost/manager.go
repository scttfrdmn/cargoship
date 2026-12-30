// Package cost provides integrated cost management for CargoShip
package cost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// maxLedgerRecords bounds the persisted cost ledger. When the recorded history
// exceeds this, a save trims the oldest records (FIFO) so the store can't grow
// without limit (#246), folding each into its project's carried totals so no
// total goes down (#1275).
const maxLedgerRecords = 10000

// Manager provides integrated cost management functionality
type Manager struct {
	config        *config.CostControlConfig
	pricingMgr    *PricingManager
	reporter      *CostReporter
	budgetTracker *BudgetTracker
	notifier      *BudgetAlertNotifier // Issue #133: Budget alert notifier
	logCooldowns  *alertCooldowns      // the log's cooldown, in this process's memory only (logAlert)
	alertConfig   *BudgetAlertConfig   // #630: persisted alert config (nil = defaults); secrets sourced from env
	store         BudgetStore          // #246: durable budget limits + cost ledger
	logger        *slog.Logger
	awsConfig     aws.Config // Issue #147 Phase 4: Needed for alert notification

	// baseline fingerprints the state this process last read from or wrote to
	// the store; saveState persists only the delta from it (#1031).
	baseline ledgerFingerprint
	// saveWait backs off between merge-save attempts; nil = jittered backoff.
	saveWait func(attempt int)
	// saveClock is the clock that bounds how long an operation's merge
	// saves keep trying (mergeSaveBudget, saveDeadline); nil is time.Now.
	saveClock func() time.Time
	// ledgerCap bounds the persisted ledger; 0 = maxLedgerRecords.
	ledgerCap int

	// fileBudgets and fileGlobal are the project budgets and the global
	// budget the config file set. They take precedence over the store's at
	// every load: at construction and at each Reload (#1441).
	fileBudgets map[string]config.ProjectBudget
	fileGlobal  *config.GlobalBudget

	// accrual is the accrual ledger (#1472) beside the store, with every
	// legacy record adopted. The budget gate enforces a cost budget on it
	// (#1475, CheckWindowBudgets).
	accrual *accrualBook

	// fromMirror is why the budgets were read from the store's local mirror
	// at the last load, wrapping errBudgetsFromMirror; nil when they were
	// read from the store (#1987 review I2).
	fromMirror error

	// holder is the id the budget gate's reservations name this Manager by
	// (budgetReservation.Holder, #2880), made once (holderID).
	holder     string
	holderOnce sync.Once
	// storing is the reservations of this Manager's holds that are storing,
	// as this process knows it (#2880 review, round 3).
	storing storingHolds
}

// BudgetsFromMirror is why the budgets this Manager holds were read from the
// S3 store's local mirror, which may be stale, at its last load or Reload:
// an error wrapping S3's; nil when they were read from the store. The
// budget gate refuses while a cost budget applies (CheckWindowBudgets).
func (m *Manager) BudgetsFromMirror() error {
	return m.fromMirror
}

// BudgetTracker tracks budget usage and alerts
type BudgetTracker struct {
	maxBudget      float64
	alertThreshold float64
	currentSpend   float64
}

// CostApprovalRequest represents a request for cost approval
type CostApprovalRequest struct {
	Operation      string     `json:"operation"`
	EstimatedCost  float64    `json:"estimated_cost"`
	Currency       string     `json:"currency"`
	Justification  string     `json:"justification"`
	RequestedBy    string     `json:"requested_by"`
	RequestedAt    time.Time  `json:"requested_at"`
	ApprovalStatus string     `json:"approval_status"` // "pending", "approved", "denied"
	ApprovedBy     string     `json:"approved_by,omitempty"`
	ApprovedAt     *time.Time `json:"approved_at,omitempty"`
	DeniedReason   string     `json:"denied_reason,omitempty"`
}

// NewManager creates a new cost management manager backed by the default local
// budget store (~/.cargoship/budgets.json).
func NewManager(cfg *config.CostControlConfig, awsCfg aws.Config, logger *slog.Logger) (*Manager, error) {
	return newManagerWithStore(cfg, awsCfg, logger, localStore{})
}

// NewManagerWithStoreSpec creates a cost manager backed by the budget store
// named by spec (#246 Phase B). An empty spec selects the default local store
// (the CARGOSHIP_BUDGET_STORE file or ~/.cargoship/budgets.json), and a local
// path the local store at that file (#1317). An "s3://bucket/prefix" spec
// selects the S3-backed store with optimistic-concurrency writes and a local
// write-through cache; any other URL is an error. ctx is used for the S3
// client and its requests.
func NewManagerWithStoreSpec(ctx context.Context, cfg *config.CostControlConfig, awsCfg aws.Config, logger *slog.Logger, spec string) (*Manager, error) {
	store, err := newStoreForSpec(ctx, spec, awsCfg)
	if err != nil {
		return nil, err
	}
	return newManagerWithStore(cfg, awsCfg, logger, store)
}

// newStoreForSpec resolves a store spec to a BudgetStore. An empty spec returns
// the default localStore, a local path the localStore at that file (#1317: it
// was ignored); an s3:// spec returns an s3Store with a local write-through
// mirror. Its S3 client is built from awsCfg, the command's AWS config, so the
// store is read and written with the credentials, region and endpoint the
// command's other clients use: the config file's aws.profile, or AWS_PROFILE
// (#1564). It was loaded afresh with profile "", the default chain, which can
// be another account or role. Like them, it follows S3's wrong-region answers
// to the bucket's region (#986).
func newStoreForSpec(ctx context.Context, spec string, awsCfg aws.Config) (BudgetStore, error) {
	isS3, bucket, prefix, err := parseStoreSpec(spec)
	if err != nil {
		return nil, err
	}
	if !isS3 {
		return localStore{path: spec}, nil
	}
	client := s3.NewFromConfig(awsCfg, config.WithBucketRegionRedirect(termsafe.Stderr()), config.WithoutChecksumSkipLogs)
	// Mirror to a local file of the location's own, so `budget status` still
	// works offline (#1776). With no data directory there is none, as there
	// was none before, when the default file couldn't be found either.
	var mirror *localStore
	if path, err := s3MirrorPath(bucket, prefix); err == nil {
		mirror = &localStore{path: path}
	}
	return newS3Store(ctx, client, bucket, prefix, mirror), nil
}

// validateConfigBudgets checks the budgets the config file sets, as `budget
// set` checks its own (#1609). They skipped validateBudgetLimits, so a YAML
// .inf or .nan reached the store and every later save failed to encode it, and
// a threshold of 80 (meant as 80%) was taken and never alerted.
func validateConfigBudgets(cfg *config.CostControlConfig) error {
	ids := make([]string, 0, len(cfg.ProjectBudgets))
	for id := range cfg.ProjectBudgets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		b := cfg.ProjectBudgets[id]
		if err := validateBudgetLimits(b.MaxBudget, b.MaxVolumeGB, b.AlertThreshold, b.VolumeAlertThreshold); err != nil {
			return fmt.Errorf("config file: cost_control.project_budgets[%q]: %w", id, err)
		}
		// Its own budget period, which configuredBudgetPeriod reads before
		// the active global one (the review's round 4).
		if p := b.BudgetPeriod; p != nil {
			if err := validateBudgetLimits(p.MaxBudget, p.MaxVolumeGB, p.AlertThreshold, p.VolumeAlertThreshold); err != nil {
				return fmt.Errorf("config file: cost_control.project_budgets[%q].budget_period: %w", id, err)
			}
		}
	}
	if g := cfg.GlobalBudget; g != nil {
		if err := validateBudgetLimits(g.MaxBudget, g.MaxVolumeGB, g.AlertThreshold, g.VolumeAlertThreshold); err != nil {
			return fmt.Errorf("config file: cost_control.global_budget: %w", err)
		}
	}
	// The budget periods and the legacy monthly budget, likewise (the
	// review's second round, point 4).
	for i, p := range cfg.BudgetPeriods {
		if err := validateBudgetLimits(p.MaxBudget, p.MaxVolumeGB, p.AlertThreshold, p.VolumeAlertThreshold); err != nil {
			return fmt.Errorf("config file: cost_control.budget_periods[%d]: %w", i, err)
		}
	}
	if err := validateBudgetLimits(cfg.MaxMonthlyBudget, 0, cfg.AlertThreshold, 0); err != nil {
		return fmt.Errorf("config file: cost_control (max_monthly_budget, alert_threshold): %w", err)
	}
	return nil
}

// warnNoAlertThreshold names each budget period, and the legacy monthly
// budget, that has a cost limit but no alert threshold (the review's second
// round, point 4). A threshold of 0 is no threshold alert (#1609), as for a
// project, and a budget period's alert_threshold has no default, so a period
// written without one alerts only once it is over budget. A config file can't
// tell a 0 it says from one it leaves out, so this says it either way. A
// period with a volume quota and no volume_alert_threshold is named too
// (#1716).
func warnNoAlertThreshold(cfg *config.CostControlConfig, logger *slog.Logger) {
	const hint = "set alert_threshold (for example 0.8) for an alert before the limit"
	for i, p := range cfg.BudgetPeriods {
		if p.MaxBudget > 0 && p.AlertThreshold == 0 {
			logger.Warn("budget period has no alert_threshold: it alerts only when over budget",
				"period", fmt.Sprintf("cost_control.budget_periods[%d]", i), "type", p.Type, "hint", hint)
		}
		// #1716: likewise its volume quota, which now alerts.
		if p.MaxVolumeGB > 0 && p.VolumeAlertThreshold == 0 {
			logger.Warn("budget period has no volume_alert_threshold: it alerts only when over its volume quota",
				"period", fmt.Sprintf("cost_control.budget_periods[%d]", i), "type", p.Type,
				"hint", "set volume_alert_threshold (for example 0.75) for an alert before the quota")
		}
	}
	if cfg.MaxMonthlyBudget > 0 && cfg.AlertThreshold == 0 {
		logger.Warn("monthly budget has no alert_threshold: it alerts only when over budget",
			"max_monthly_budget", cfg.MaxMonthlyBudget, "hint", hint)
	}
}

// newManagerWithStore is the injectable constructor used by tests to supply a
// custom BudgetStore. Production code uses NewManager.
func newManagerWithStore(cfg *config.CostControlConfig, awsCfg aws.Config, logger *slog.Logger, store BudgetStore) (*Manager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cost control config cannot be nil")
	}

	if logger == nil {
		logger = slog.Default()
	}
	if store == nil {
		store = localStore{}
	}
	if s, ok := store.(*s3Store); ok && s.logger == nil {
		s.logger = logger // its warnings go where the Manager's go (the review's round 4)
	}
	if err := validateConfigBudgets(cfg); err != nil {
		return nil, err
	}
	warnNoAlertThreshold(cfg, logger)

	// Initialize pricing manager
	pricingMgr, err := NewPricingManager(&cfg.Pricing, awsCfg, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create pricing manager: %w", err)
	}

	// Initialize S3 client for reporting (if configured)
	var s3Client *s3.Client
	if cfg.Reporting.Enabled && cfg.Reporting.ReportBucket != "" {
		s3Client = s3.NewFromConfig(awsCfg, config.WithoutChecksumSkipLogs)
	}

	// Initialize cost reporter
	reporter := NewCostReporter(&cfg.Reporting, pricingMgr, s3Client, logger)

	// Initialize budget tracker
	budgetTracker := &BudgetTracker{
		maxBudget:      cfg.MaxMonthlyBudget,
		alertThreshold: cfg.AlertThreshold,
	}

	// Load persisted budget state so `budget set` survives across CLI
	// invocations (#241) and recorded spend is rehydrated across restarts (#246).
	// Budgets from the config file (if any) take precedence over the persisted
	// store for the same project ID; the recorded ledger seeds the reporter so
	// `budget status` reflects prior uploads.
	//
	// A store that cannot be read is fatal (#1031): continuing with an empty state
	// would silently stop enforcing every budget, and the next save would replace
	// the store with that empty state.
	//
	// #1472: the accrual ledger beside the store is read first, and every legacy
	// record adopted into it: a record another writer trimmed between the reads
	// is then one that left, never one adopted again (accrualBook).
	book := &accrualBook{store: accrualStoreFor(store), pricer: pricingMgr.accrualPricer(), lookup: pricingMgr.liveStoragePrice}
	accrual, accrualErr := book.read()
	state, tok, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("load budgets: %w", err)
	}
	fromMirror := servedMirror(store, tok)
	fileBudgets := maps.Clone(cfg.ProjectBudgets)
	var fileGlobal *config.GlobalBudget
	if cfg.GlobalBudget != nil {
		g := *cfg.GlobalBudget
		fileGlobal = &g
	}
	if len(state.ProjectBudgets) > 0 {
		if cfg.ProjectBudgets == nil {
			cfg.ProjectBudgets = make(map[string]config.ProjectBudget)
		}
		for id, b := range state.ProjectBudgets {
			if _, exists := cfg.ProjectBudgets[id]; !exists {
				cfg.ProjectBudgets[id] = b
			}
		}
	}
	// Seed the persisted global/team budget (#246 PR2) unless the config file
	// already specifies one (config takes precedence, matching projects).
	if state.GlobalBudget != nil && cfg.GlobalBudget == nil {
		cfg.GlobalBudget = state.GlobalBudget
	}
	reporter.SeedRecords(state.Records)
	reporter.SeedCarried(state.Carried)
	loadedAlert := state.AlertConfig // #630: persisted alert config (may be nil)

	// #133/#630: build the alert notifier from the persisted config (secrets from
	// env), else disabled defaults. A nil loadedAlert leaves m.alertConfig nil so
	// GetAlertConfig falls back to defaults.
	effectiveAlert := loadedAlert
	if effectiveAlert == nil {
		effectiveAlert = DefaultBudgetAlertConfig()
	}
	notifier := NewBudgetAlertNotifier(withSecretsFromEnv(effectiveAlert), awsCfg)
	// #1680: the cooldowns are kept in a file on this host, in its data
	// directory and named for the store, so the next process (an hourly cron
	// upload, `fleet monitor --once`) doesn't resend what this one sent.
	if path, err := alertCooldownsPath(store); err != nil {
		logger.Warn("no place to keep the alert cooldowns; the next process may resend an alert this one sends", "error", err)
	} else {
		notifier.cooldowns.keepIn(path, logger)
	}

	m := &Manager{
		config:        cfg,
		pricingMgr:    pricingMgr,
		reporter:      reporter,
		budgetTracker: budgetTracker,
		notifier:      notifier,
		logCooldowns:  newAlertCooldowns(),
		alertConfig:   loadedAlert,
		store:         store,
		logger:        logger.With("component", "cost-manager"),
		awsConfig:     awsCfg, // Issue #147 Phase 4: For alert notification
		fileBudgets:   fileBudgets,
		fileGlobal:    fileGlobal,
		fromMirror:    fromMirror,
	}
	// Budgets that came from the config file are part of the baseline, so they
	// are not copied into the store unless this process changes them.
	m.baseline = fingerprintLedger(m.currentState())
	// One it can't read is warned of, and the legacy store carries on.
	book.logger = m.logger
	book.readLegacy = func() (LedgerState, Token, error) { return m.store.Load() }
	book.loadFrom(accrual, accrualErr, state)
	m.accrual = book
	return m, nil
}

// AccrualLedger is the accrual ledger (#1444, #1472) as this Manager holds
// it: the store's, with the entries of the uploads this process recorded and
// every legacy record in the store adopted. It is a copy. The budget gate
// enforces a cost budget on it (#1475, CheckWindowBudgets); the volume quota
// is checked on the legacy ledger's records.
func (m *Manager) AccrualLedger() AccrualLedger {
	return m.accrualBook().ledger()
}

// accrualBook is m's accrual ledger, an empty one with no store if m has
// none.
func (m *Manager) accrualBook() *accrualBook {
	if m.accrual == nil {
		m.accrual = &accrualBook{pricer: m.pricingMgr.accrualPricer(), logger: m.logger}
	}
	return m.accrual
}

// SetAccrualClock makes clock the time m's accrual book dates what it books
// by and totals budget windows to, in place of this host's wall clock, and,
// with a local budget store, the store's time too, so the two don't differ;
// nil is the wall clock again. A test pins it: a deletion and the read just
// after it at one instant is what a wall clock that moves in steps gives
// (#2122). With an S3 store, the book's next fresh read measures the skew
// again, as S3's Date header less clock, so from then on the store's time is
// S3's, not clock's: only a local store's time stays pinned (review N2).
func (m *Manager) SetAccrualClock(clock func() time.Time) {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clock = clock
	b.readStore, b.readMono = time.Time{}, time.Time{} // by the clock it was read on (storeClock)
	if s, ok := b.store.(*localAccrualStore); ok {
		s.clock, b.skew, b.clocked = clock, 0, false
	}
}

// currentState is this process's in-memory view in store shape: project
// budgets, the recorded ledger, the global budget, and the alert config (#630;
// its secrets are json:"-" and never persisted).
func (m *Manager) currentState() LedgerState {
	return LedgerState{
		Version:        StoreVersion,
		ProjectBudgets: m.config.ProjectBudgets,
		Records:        m.reporter.SnapshotRecords(),
		GlobalBudget:   m.config.GlobalBudget,
		AlertConfig:    m.alertConfig,
	}
}

// saveState persists what this process changed since it last read or wrote the
// store: budgets set or removed, spend records added or purged, and the global
// budget and alert config. The change set is applied to a fresh read of the
// store and written with a compare-and-swap, retrying on conflict, so another
// process's concurrent budgets and spend survive (#1031). Budgets and ledger
// stay one document (#246); the ledger is bounded FIFO, its trimmed records
// carried forward as totals (#1275). A store that cannot be read is never
// written.
//
// A save then adopts the budgets and spend it wrote, as Reload adopts what it
// reads: the store's, with this process's changes merged in. A long-running
// process (ghostship run) built its Manager once, so the alert check after it
// recorded spend never saw a budget set since it started (the #1679 review).
// The save had read the store anyway. It doesn't adopt the alert config
// (adopt says why); Reload does.
func (m *Manager) saveState() error {
	_, err := m.saveLedger()
	return err
}

// saveOp is one of m's operations that saves (mergeSaveOp), on saveClock,
// saying on m's logger when the store is busy (#3096 review, rounds 1 and 2).
func (m *Manager) saveOp() *mergeSaveOp {
	return newMergeSaveOp(m.saveClock, busyNotice(m.logger))
}

// saveLedger is saveState, returning the store's ledger as the save wrote
// it, or nil when there was nothing to write.
func (m *Manager) saveLedger() (*LedgerState, error) {
	return m.saveLedgerWithin(m.saveOp().deadline(mergeSaveBudget))
}

// saveLedgerWithin is saveLedger within bound, the deadline of the operation
// it saves for, under the store's context (#3096 review, round 1).
func (m *Manager) saveLedgerWithin(bound *mergeSaveDeadline) (*LedgerState, error) {
	if m.store == nil {
		m.store = localStore{}
	}
	if m.baseline.budgets == nil {
		m.baseline = fingerprintLedger(LedgerState{})
	}
	d := diffLedger(m.baseline, m.currentState())
	if d.empty() {
		return nil, nil
	}
	d.maxRecords = m.ledgerCap
	var saved LedgerState
	if err := saveMergedWithin(m.storeContext(), savingStore{BudgetStore: m.store, saved: &saved}, d, m.saveWait,
		bound); err != nil {
		return nil, err
	}
	m.adopt(m.withFileBudgets(saved))
	m.accrualBook().refresh(saved)
	return &saved, nil
}

// saveRecorded saves the ledger with the records this process recorded,
// then their accrual entries (#1444 §2.4's write order): an entry is saved
// only once its record is. The accrual ledger is read before the records'
// save, and the entries' first save attempt adopts what that save wrote,
// which it read from the store after (accrualBook.save), so it reads the
// store no further. An accrual save that fails is warned of, not returned:
// the upload has been made and its records are saved, and a later load
// adopts them, so the gate counts them then; until a save can be made, a
// ledger the gate can't use refuses an upload a cost budget applies to
// (CheckWindowBudgets). ctx is the command's: the save's adoption asks the
// Price List under it.
func (m *Manager) saveRecorded(ctx context.Context) error {
	op := m.saveOp()
	return m.saveRecordedWithin(ctx, op, op.deadline(mergeSaveFirstBudget))
}

// saveRecordedWithin is saveRecorded as saves of op: the records within
// records, and then their entries, which depend on them, within a deadline
// of their own, mergeSaveThenBudget from when that save begins, however long
// the records' took (#3096 review, round 2).
func (m *Manager) saveRecordedWithin(ctx context.Context, op *mergeSaveOp, records *mergeSaveDeadline) error {
	book := m.accrualBook()
	first, readErr := book.read()
	saved, err := m.saveLedgerWithin(records)
	if err != nil {
		return err
	}
	book.wait, book.saveNow = m.saveWait, m.saveClock
	_ = book.save(ctx, first, readErr, saved, op.deadline(mergeSaveThenBudget)) // warned of
	return nil
}

// retrySave reports whether a record's save that failed with err is tried
// once more (#3096 review, round 2): unless it gave up on other writers'
// getting in first, which its loop retried until its deadline passed, or
// the store's context, ctx, has ended. A failure of any other kind, as an
// S3 503 or a timeout once the SDK's own retries are spent, or a local
// store's lock that stayed taken, is tried once more however long the first
// try took, as before v0.57.0: the retry's records save makes
// minMergeSaveAttempts at least.
func retrySave(ctx context.Context, err error) bool {
	return err != nil && !errors.Is(err, ErrBudgetStoreConflict) && ctx.Err() == nil
}

// recordAccrual keeps the accrual entries of the records an upload recorded,
// for saveRecorded to save after them, each with the location its usage
// gave (#1472). A location that isn't an s3://bucket/prefix is left out,
// with a warning, as for an adopted entry: the upload is recorded either
// way, and reconcile's --location finds its data. Every CLI record site
// gives its upload's location, so none given warns too (#1867 review, note
// 3): RecordCompletedUpload and RecordOperationCost take none, and
// RecordCompletedUploadByClass takes it in ClassUsage.Location.
//
// #2199: a resume's record of the whole upload gives what its interrupted
// runs stored, and since when (ClassUsage.Resumed), which the entry accrues
// from then. #3011: and a record of when its run first stored data
// (ClassUsage.StoredFrom), from when the entry accrues its whole size
// (AccrualEntry.storedBefore).
//
// #3044 review, round 4: each entry is dated at, when its record was made
// by the store's clock, taken before it was priced (recordingAt).
func (m *Manager) recordAccrual(priced []pricedRecord, at time.Time) {
	for _, p := range priced {
		e, err := recordedEntry(p.record, p.estimate)
		if err != nil {
			m.logger.Warn("budget store: an upload's accrual entry can't be priced from its estimate; a later load adopts its record instead",
				"job_id", p.record.JobID, "storage_class", p.record.StorageClass, "error", err)
			continue
		}
		if p.resumed != nil || !p.storedFrom.IsZero() { // #2199, #3011
			r := e
			r.storedBefore(p.storedFrom, p.resumed)
			if err := r.Validate(); err != nil {
				m.logger.Warn("budget store: an upload's accrual entry can't book what was stored before its record; it accrues from its record",
					"job_id", p.record.JobID, "storage_class", p.record.StorageClass, "error", err)
			} else {
				e = r
			}
		}
		// #3044 review, round 3: dated by the store's clock where it has one,
		// as the reservations a record settles are (recordTime).
		e.StoreAt = at
		// #2141: a rooted location, s3://b//p, is kept as given, so reconcile
		// lists where the upload's data is (recordedLocation).
		if e.Location, err = recordedLocation(p.location); err != nil {
			m.logger.Warn("budget store: an upload's accrual entry is recorded without its location",
				"job_id", p.record.JobID, "storage_class", p.record.StorageClass, "error", err)
		} else if e.Location == "" {
			m.logger.Warn("budget store: an upload's accrual entry is recorded without its location; budget reconcile checks it only under a --location given",
				"job_id", p.record.JobID, "storage_class", p.record.StorageClass)
		}
		m.accrualBook().record(e)
	}
}

// recordingAt is when m makes a record now, by the store's clock, where the
// book has it (accrualBook.storeClock), zero where it hasn't (#3044 review,
// round 4). It is taken before the record is priced, which may ask the
// Price List for many seconds: a record dated after that settled what was
// written while it was priced.
func (m *Manager) recordingAt() time.Time {
	return m.accrualBook().storeClock()
}

// savingStore is a BudgetStore that keeps the last state it saved in *saved.
type savingStore struct {
	BudgetStore
	saved *LedgerState
}

// Save saves state, and keeps it when the save succeeds.
func (s savingStore) Save(state LedgerState, token Token) error {
	if err := s.BudgetStore.Save(state, token); err != nil {
		return err
	}
	*s.saved = state
	return nil
}

// reread is the wrapped store's re-read for saveMerged (loadFor).
func (s savingStore) reread() (LedgerState, Token, error) {
	return loadFor(s.BudgetStore, true)
}

// adopt makes the budgets and spend of view, the state a save wrote with the
// config file's budgets on top (withFileBudgets), this Manager's, and view
// its baseline.
//
// It keeps this Manager's alert config, and its baseline says so, so the next
// save doesn't write it back over another process's. Adopting the store's
// rebuilt the notifier with the secrets of the environment only, so a
// webhook URL or SMTP password this process was given (UpdateAlertConfig)
// was dropped by a save of the store another process had changed (the #1679
// review, round 5). The next Reload adopts the store's alert config.
func (m *Manager) adopt(view LedgerState) {
	m.config.ProjectBudgets = view.ProjectBudgets
	m.config.GlobalBudget = view.GlobalBudget
	m.reporter.SeedRecords(view.Records)
	m.reporter.SeedCarried(view.Carried)
	view.AlertConfig = m.alertConfig
	m.baseline = fingerprintLedger(view)
}

// Reload re-reads the budget store and replaces this Manager's view of it with
// what the store holds now: the project and global budgets, the recorded
// ledger and its carried-forward totals (#1275), and the alert config. The
// config file's budgets still take precedence over the store's, as they do when
// the Manager is built.
//
// A long-lived process (ghostship run, fleet monitor) builds its Manager once,
// so without this it enforces and monitors the store as it was at startup: a
// budget set later is never enforced, and the spend other agents record is
// never counted, so N agents can each spend up to a shared ceiling (#1441).
// The pre-write gate, RecordOperationCost and MonitorAllBudgets call it first.
//
// It reloads in place rather than rebuilding the Manager, so the pricing cache
// and the alert notifier's cooldowns survive; the notifier is rebuilt only
// when the alert config changed, and keeps its cooldowns. Changes this process
// made and has not saved (a save that failed) are kept on top of the fresh
// state, merged per field as a save merges them (#1339), and the next save
// writes them; a reload never writes. The store is the one the Manager was
// built on: a reload never resolves a different one.
//
// A store that can't be read is an error, and the view is left as it was.
func (m *Manager) Reload() error {
	if m.store == nil {
		m.store = localStore{}
	}
	book := m.accrualBook()
	accrual, accrualErr := book.read() // before the store: adoptLegacy's precondition
	fresh, tok, err := m.store.Load()
	if err != nil {
		return fmt.Errorf("reload budgets: %w", err)
	}
	m.fromMirror = servedMirror(m.store, tok)
	if m.baseline.budgets == nil {
		m.baseline = fingerprintLedger(LedgerState{})
	}
	view := m.withFileBudgets(fresh)
	state := view
	if pending := diffLedger(m.baseline, m.currentState()); !pending.empty() {
		pending.maxRecords = math.MaxInt // a reload never trims; the next save does
		state = pending.applyTo(view)
	}
	m.config.ProjectBudgets = state.ProjectBudgets
	m.config.GlobalBudget = state.GlobalBudget
	m.reporter.SeedRecords(state.Records)
	m.reporter.SeedCarried(state.Carried)
	m.adoptAlertConfig(state.AlertConfig)
	m.baseline = fingerprintLedger(view)
	book.loadFrom(accrual, accrualErr, state) // one it can't read is warned of
	return nil
}

// withFileBudgets returns state with the config file's project budgets in
// place of the store's for the same project, and the config file's global
// budget, if it sets one, in place of the store's.
func (m *Manager) withFileBudgets(state LedgerState) LedgerState {
	budgets := make(map[string]config.ProjectBudget, len(state.ProjectBudgets)+len(m.fileBudgets))
	maps.Copy(budgets, state.ProjectBudgets)
	maps.Copy(budgets, m.fileBudgets)
	state.ProjectBudgets = budgets
	if m.fileGlobal != nil {
		g := *m.fileGlobal
		state.GlobalBudget = &g
	}
	return state
}

// adoptAlertConfig makes ac the alert config, rebuilding the notifier when it
// differs from the one in use. The new notifier keeps the old one's cooldowns,
// so a reload doesn't resend an alert the cooldown is holding back.
func (m *Manager) adoptAlertConfig(ac *BudgetAlertConfig) {
	if canonicalJSON(ac) == canonicalJSON(m.alertConfig) {
		return
	}
	m.alertConfig = ac
	effective := ac
	if effective == nil {
		effective = DefaultBudgetAlertConfig()
	}
	m.notifier = m.rebuiltNotifier(withSecretsFromEnv(effective))
}

// rebuiltNotifier returns a notifier for config that shares the current
// notifier's cooldowns (and so their file, #1680), so a new alert config
// doesn't resend an alert the cooldown is holding back.
func (m *Manager) rebuiltNotifier(config *BudgetAlertConfig) *BudgetAlertNotifier {
	n := NewBudgetAlertNotifier(config, m.awsConfig)
	if m.notifier != nil {
		n.cooldowns = m.notifier.cooldowns
	}
	return n
}

// persistLedger is the best-effort variant of saveState used on the
// operation-recording path: a storage failure is logged, not returned, so it
// can't fail an operation whose work already completed (#246).
func (m *Manager) persistLedger(ctx context.Context) {
	if err := m.saveRecorded(ctx); err != nil {
		m.logger.Warn("failed to persist budget ledger", "error", err)
	}
}

// EstimateOperationCost estimates the cost of an operation before execution:
// storing sizeGB as objects data objects, where 0 means the count isn't known
// (EstimateArchivalCost then assumes AssumedObjects).
func (m *Manager) EstimateOperationCost(ctx context.Context, operation string, sizeGB float64, objects int64, storageClass config.StorageClass, region string) (*CostEstimate, error) {
	switch operation {
	case "upload", "archive":
		return m.pricingMgr.EstimateArchivalCost(ctx, sizeGB, objects, storageClass, region)
	default:
		return nil, fmt.Errorf("unsupported operation: %s", operation)
	}
}

// CheckCostApproval checks if an operation requires cost approval.
//
// It keeps the legacy budget check: the cost limits against the recorded
// spend, cumulative, with no window. The CLI doesn't use it; its budget gate
// is CheckWindowBudgets, on each budget's window (#1475).
func (m *Manager) CheckCostApproval(ctx context.Context, operation string, estimatedCost float64) (bool, error) {
	// Check if cost exceeds approval threshold
	if estimatedCost > m.config.RequireApprovalOver {
		m.logger.Info("Operation requires cost approval",
			"operation", operation,
			"estimated_cost", estimatedCost,
			"threshold", m.config.RequireApprovalOver)
		return true, nil
	}

	// Check budget limits
	if err := m.checkBudgetLimits(estimatedCost); err != nil {
		return true, err
	}

	return false, nil
}

// RequestCostApproval creates a cost approval request
func (m *Manager) RequestCostApproval(operation string, estimatedCost float64, justification string, requestedBy string) *CostApprovalRequest {
	return &CostApprovalRequest{
		Operation:      operation,
		EstimatedCost:  estimatedCost,
		Currency:       m.config.Pricing.Currency,
		Justification:  justification,
		RequestedBy:    requestedBy,
		RequestedAt:    time.Now(),
		ApprovalStatus: "pending",
	}
}

// RecordOperationCost records the actual cost of a completed operation
// It performs budget AND volume quota enforcement before recording. objects is
// how many data objects the operation stored, 0 when not known, as
// EstimateArchivalCost takes it: the per-object charges (the minimum sizes,
// the archive overhead, the requests and INTELLIGENT_TIERING's monitoring fee)
// are priced on it (#1528).
//
// It keeps the legacy budget check (CheckProjectBudget): the cost limits
// against the recorded spend, cumulative, with no window. The CLI doesn't use
// it; its budget gate is CheckWindowBudgets, on each budget's window, and it
// records an upload once it is stored (RecordCompletedUploadByClass) (#1475).
// It stays as exported API, and the package's tests record through it. It
// records no stored size, so the entry accrues on sizeBytes, the raw size,
// until `budget reconcile --apply` measures it (#1702, #2094 review).
func (m *Manager) RecordOperationCost(ctx context.Context, operation string, fileName string, sizeBytes, objects int64, storageClass config.StorageClass, region string, jobID string, projectID string, tags map[string]string) error {
	// #1441: enforce what the store holds now, not what it held at startup.
	if err := m.Reload(); err != nil {
		return fmt.Errorf("budget enforcement: %w", err)
	}

	// Calculate size in GB
	sizeGB := float64(sizeBytes) / (1024 * 1024 * 1024)

	// ENFORCEMENT CHECK 1: Volume quota (always check, independent of cost estimation)
	if projectID != "" {
		// Check project-specific volume quota
		if err := m.CheckProjectVolumeQuota(projectID, sizeGB); err != nil {
			m.logger.Warn("Operation blocked by volume quota enforcement",
				"project_id", projectID,
				"size_gb", sizeGB,
				"error", err)
			return fmt.Errorf("volume quota enforcement: %w", err)
		}
	} else {
		// Check global volume quota only
		err := m.volumeQuotaFromMirror("")
		if err == nil {
			err = m.checkGlobalVolumeQuota(volumeInFlight{}, sizeGB)
		}
		if err != nil {
			m.logger.Warn("Operation blocked by volume quota enforcement",
				"size_gb", sizeGB,
				"error", err)
			return fmt.Errorf("volume quota enforcement: %w", err)
		}
	}

	// ENFORCEMENT CHECK 2: Cost budget
	estimate, err := m.pricingMgr.EstimateArchivalCost(ctx, sizeGB, objects, storageClass, region)
	// cost_control.require_live_pricing: no budget is enforced on a price from
	// the fallback table (#1391).
	if lerr := m.CheckLivePricing(projectID, estimate, err); lerr != nil {
		return fmt.Errorf("budget enforcement: %w", lerr)
	}
	if err != nil {
		m.logger.Warn("Failed to get cost estimate for budget enforcement", "error", err)
		// Continue recording even if estimate fails (non-blocking)
	} else {
		// Check budget limits BEFORE recording (if cost estimation succeeded)
		if projectID != "" {
			// Check project-specific budget
			if err := m.CheckProjectBudget(projectID, estimate.TotalCost); err != nil {
				// Budget would be exceeded, return error
				m.logger.Warn("Operation blocked by budget enforcement",
					"project_id", projectID,
					"estimated_cost", estimate.TotalCost,
					"error", err)
				return fmt.Errorf("budget enforcement: %w", err)
			}
		} else {
			// Check global budget only
			if err := m.checkGlobalBudget(estimate.TotalCost); err != nil {
				m.logger.Warn("Operation blocked by budget enforcement",
					"estimated_cost", estimate.TotalCost,
					"error", err)
				return fmt.Errorf("budget enforcement: %w", err)
			}
		}
	}

	// Both checks passed, record cost with reporter
	at := m.recordingAt()
	priced, err := m.reporter.recordArchivalCosts(ctx, fileName, []ClassUsage{{StorageClass: storageClass, SizeBytes: sizeBytes, Objects: objects}},
		region, jobID, projectID, tags)
	if err != nil {
		return fmt.Errorf("failed to record cost: %w", err)
	}
	m.recordAccrual(priced, at)

	// Persist the recorded ledger so `budget status` reflects this upload across
	// process restarts (#246). Best-effort.
	m.persistLedger(ctx)

	// Update legacy budget tracking (for backward compatibility)
	if estimate != nil {
		m.budgetTracker.currentSpend += estimate.TotalCost
	}

	// Check for budget alerts (Issue #133): this project's and the global ones (#1679)
	if err := m.checkAndSendBudgetAlerts(ctx, projectID); err != nil {
		m.logger.Error("Failed to check budget alerts", "error", err)
	}

	return nil
}

// RecordCompletedUpload records the cost of an upload that has ALREADY finished,
// then persists the ledger. Unlike RecordOperationCost it does not enforce
// budgets (there is nothing left to block — the bytes are in S3), so an
// over-budget upload is still recorded rather than silently dropped (#246).
// It still fires budget alerts so an over-budget condition is surfaced.
// objects is how many data objects the upload stored
// (pipeline.Result.StoredObjects), 0 when not known, as EstimateArchivalCost
// takes it (#1294).
//
// It returns an error when the cost couldn't be recorded, and when it was
// recorded but the budget store couldn't be written (#1443): S3 AccessDenied,
// or a store that kept changing across every merge attempt. That spend is
// then missing from the store, so the caller must say so; it used to be one
// log line and a nil error, and the callers' "cost tracking failed" warnings
// never fired. The record stays in this Manager, so it still counts here, and
// a later save of this Manager writes it.
//
// Its accrual entry records no location, with a warning;
// RecordCompletedUploadByClass takes one (ClassUsage.Location). Nor does it
// record a stored size, so the entry accrues on sizeBytes, the raw size,
// until `budget reconcile --apply` measures it (#1702); ClassUsage.StoredBytes
// takes one. The CLI records through RecordCompletedUploadByClass. This, the
// one-class form, stays as exported API, and the package's tests record
// through it (#2094 review).
func (m *Manager) RecordCompletedUpload(ctx context.Context, fileName string, sizeBytes, objects int64, storageClass config.StorageClass, region string, jobID string, projectID string, tags map[string]string) error {
	return m.RecordCompletedUploadByClass(ctx, fileName, []ClassUsage{{StorageClass: storageClass, SizeBytes: sizeBytes, Objects: objects}}, region, jobID, projectID, tags)
}

// RecordCompletedUploadByClass is RecordCompletedUpload for an upload that
// stored its data in one or more storage classes (#1497: --auto-tier stores
// each chunk, or each direct file, in a class of its own): one ledger record
// per class, each priced at that class's net rate, then one save and one
// budget-alert check. A class's storage is priced on its StoredBytes when the
// caller measured it, and on its raw SizeBytes otherwise (#1702); the volume
// quota counts SizeBytes either way. It returns RecordCompletedUpload's errors.
func (m *Manager) RecordCompletedUploadByClass(ctx context.Context, fileName string, usage []ClassUsage, region string, jobID string, projectID string, tags map[string]string) error {
	return m.RecordCompletedUploadPriced(ctx, ctx, fileName, usage, region, jobID, projectID, tags)
}

// RecordCompletedUploadPriced is RecordCompletedUploadByClass with the live
// prices it asks for, of its records and of their accrual entries, asked
// under price, and its budget alerts sent under ctx (#2754 review, round 3,
// 3). A caller that cuts its live prices short, at a bound or on a signal,
// records at the built-in table's prices, and still sends the alerts the
// record calls for: they were sent under the prices' context, so a price
// lookup that stalled until the bound, or a signal that cut it short,
// failed the email, Slack or webhook alert, and a budget the upload crossed
// wasn't notified. The budget store is written under the context it was
// loaded with.
//
// #2880 review, round 3: a record that fails is tried once more, as is a
// save that fails, since the upload's budget reservation then stays until
// `budget reconcile --adopt` records it. A record that failed added
// nothing, so it is made again; a save that failed left the records made,
// so only the save is.
//
// #3096 review, rounds 1 and 2: the record's saves are one operation
// (mergeSaveOp), so a store that kept changing held it about mergeSaveBudget
// in all, not 30 s in each of four loops, and it says once that the store is
// busy. The records' save keeps trying for mergeSaveFirstBudget, the retry's
// with it, and their entries' for mergeSaveThenBudget of its own. The retry
// is kept, as the saves' loops retry only another writer's getting in
// first: a read or a write that failed otherwise is tried once more
// (retrySave).
func (m *Manager) RecordCompletedUploadPriced(ctx, price context.Context, fileName string, usage []ClassUsage, region, jobID,
	projectID string, tags map[string]string) error {
	at := m.recordingAt()
	priced, err := m.reporter.recordArchivalCosts(price, fileName, usage, region, jobID, projectID, tags)
	if err != nil {
		m.logger.Warn("budget store: an upload's cost record failed; trying it once more", "job_id", jobID, "error", err)
		if priced, err = m.reporter.recordArchivalCosts(price, fileName, usage, region, jobID, projectID, tags); err != nil {
			return fmt.Errorf("failed to record cost: %w", err)
		}
	}
	m.recordAccrual(priced, at)
	op := m.saveOp()
	records := op.deadline(mergeSaveFirstBudget)
	saveErr := m.saveRecordedWithin(price, op, records)
	if retrySave(m.storeContext(), saveErr) {
		m.logger.Warn("budget store: an upload's cost record wasn't saved; saving it once more", "job_id", jobID, "error", saveErr)
		saveErr = m.saveRecordedWithin(price, op, records)
	}
	if err := m.checkAndSendBudgetAlerts(ctx, projectID); err != nil {
		m.logger.Error("Failed to check budget alerts", "error", err)
	}
	if saveErr != nil {
		return fmt.Errorf("the upload's cost was not saved to the budget store, so budgets don't count it: %w", saveErr)
	}
	return nil
}

// GenerateCostReport generates a cost report for the specified period
func (m *Manager) GenerateCostReport(ctx context.Context, period string) (*CostSummary, error) {
	return m.reporter.GenerateReport(ctx, period)
}

// ExportCostReport exports a cost report
func (m *Manager) ExportCostReport(ctx context.Context, summary *CostSummary, format string, outputPath string) error {
	return m.reporter.ExportReport(ctx, summary, format, outputPath)
}

// GetCurrentMonthSpend returns the current month's spending
func (m *Manager) GetCurrentMonthSpend() float64 {
	return m.reporter.GetCurrentMonthCosts()
}

// GetBudgetStatus returns current budget status
// Supports both new budget periods and legacy monthly budget (backward compatible)
func (m *Manager) GetBudgetStatus() map[string]interface{} {
	currentSpend := m.GetCurrentMonthSpend()
	now := time.Now()

	// Check if budget periods are configured (new system)
	if len(m.config.BudgetPeriods) > 0 {
		// Use active budget period (default to index 0)
		activeIndex := m.config.ActiveBudgetPeriodIndex
		if activeIndex < 0 || activeIndex >= len(m.config.BudgetPeriods) {
			activeIndex = 0
		}

		budgetPeriod := m.config.BudgetPeriods[activeIndex]

		// Get period bounds
		start, end, err := budgetPeriod.GetPeriodBounds(now)
		if err != nil {
			m.logger.Error("Failed to get budget period bounds", "error", err)
			// Fall back to legacy system
			return m.getLegacyBudgetStatus(currentSpend)
		}

		daysElapsed, _ := budgetPeriod.GetDaysElapsed(now)
		daysRemaining, _ := budgetPeriod.GetDaysRemaining(now)
		totalDays, _ := budgetPeriod.GetTotalDays(now)
		burnRate, _ := budgetPeriod.CalculateBurnRate(currentSpend, now)
		projectedSpend, _ := budgetPeriod.ProjectEndOfPeriodSpend(currentSpend, now)

		// A period MaxBudget of 0 has no cost cap (#1030/#988): report it as not
		// over budget, matching enforcement, instead of a NaN/Inf ratio.
		capped := limitSet(budgetPeriod.MaxBudget)
		var budgetUsed, remaining float64
		willExceed := false
		if capped {
			willExceed, _, _ = budgetPeriod.WillExceedBudget(currentSpend, now)
			budgetUsed = currentSpend / budgetPeriod.MaxBudget
			remaining = budgetPeriod.MaxBudget - currentSpend
		}

		// Calculate target daily rate to stay within budget
		targetDailyRate := 0.0
		if capped && daysRemaining > 0 {
			targetDailyRate = remaining / float64(daysRemaining)
		}

		status := map[string]interface{}{
			// Period information
			"period_type":    budgetPeriod.Type,
			"period_start":   start.Format("2006-01-02"),
			"period_end":     end.Format("2006-01-02"),
			"days_elapsed":   daysElapsed,
			"days_remaining": daysRemaining,
			"total_days":     totalDays,

			// Budget information
			"max_budget":             budgetPeriod.MaxBudget,
			"current_spend":          currentSpend,
			"current_spend_list_net": m.reporter.GetCurrentMonthAmount(), // #1391
			"budget_used":            budgetUsed,
			"budget_remaining":       remaining,
			"alert_threshold":        budgetPeriod.AlertThreshold,
			"currency":               m.config.Pricing.Currency,

			// Burn rate and projections
			"daily_burn_rate":     burnRate,
			"projected_eop_spend": projectedSpend,
			"will_exceed_budget":  willExceed,
			"target_daily_rate":   targetDailyRate,

			// Status flags
			"over_budget":     capped && overLimit(currentSpend, budgetPeriod.MaxBudget),                     // #3066
			"alert_triggered": alertsPast(currentSpend, budgetPeriod.MaxBudget, budgetPeriod.AlertThreshold), // #1609: 0 is no threshold alert

			// Grant-specific information
			"grant_name":      budgetPeriod.GrantName,
			"enable_rollover": budgetPeriod.EnableRollover,
		}
		m.addPeriodVolume(status, budgetPeriod, start, end, now)

		// Add overage/savings information
		if !capped {
			return status
		}
		if willExceed {
			overage := projectedSpend - budgetPeriod.MaxBudget
			status["projected_overage"] = overage
			status["projected_overage_percent"] = (overage / budgetPeriod.MaxBudget) * 100
		} else {
			savings := budgetPeriod.MaxBudget - projectedSpend
			status["projected_savings"] = savings
			status["projected_savings_percent"] = (savings / budgetPeriod.MaxBudget) * 100
		}

		return status
	}

	// Fall back to legacy monthly budget system
	return m.getLegacyBudgetStatus(currentSpend)
}

// addPeriodVolume adds a budget period's volume quota to its status, when it
// has one: the volume recorded within the period's bounds, which
// checkBudgetPeriodVolume enforces, its share of the quota, the threshold, and
// the projection to the period's end. A volume_alert_threshold of 0 is no
// threshold alert, as for every budget (alertsPast); going over the quota
// still alerts.
//
// #1716: the period's status had no volume, so its volume quota never alerted
// and its volume_alert_threshold, which validateConfigBudgets checks, was read
// by nothing.
func (m *Manager) addPeriodVolume(status map[string]interface{}, p config.BudgetPeriod, start, end, now time.Time) {
	if p.MaxVolumeGB <= 0 {
		return
	}
	volume := m.reporter.GetCurrentPeriodVolume(start, end)
	used := volume / p.MaxVolumeGB
	status["max_volume_gb"] = p.MaxVolumeGB
	status["current_volume_gb"] = volume
	status["volume_remaining"] = p.MaxVolumeGB - volume
	status["volume_used"] = used
	status["volume_alert_threshold"] = p.VolumeAlertThreshold
	status["over_volume"] = overLimit(volume, p.MaxVolumeGB) // #3066
	status["volume_alert_triggered"] = alertsPast(volume, p.MaxVolumeGB, p.VolumeAlertThreshold)
	// The cost's burn rate and projection, of volume, as a project's volume
	// is projected (projectBudgetStatusAt).
	rate, rateErr := p.CalculateBurnRate(volume, now)
	projected, projErr := p.ProjectEndOfPeriodSpend(volume, now)
	if rateErr == nil && projErr == nil {
		status["daily_volume_burn_rate"] = rate
		status["projected_eop_volume"] = projected
		status["will_exceed_volume"] = config.ProjectionExceeds(projected, p.MaxVolumeGB) // as the cost's (#2556's review)
	}
}

// getLegacyBudgetStatus provides backward compatibility with old monthly budget
// system. A MaxMonthlyBudget of 0 (the default) means no budget is set (#988):
// usage reads 0 and nothing is over budget or alerting, matching enforcement.
func (m *Manager) getLegacyBudgetStatus(currentSpend float64) map[string]interface{} {
	var budgetUsed, remaining float64
	alerting := false
	if limitSet(m.config.MaxMonthlyBudget) {
		budgetUsed = currentSpend / m.config.MaxMonthlyBudget
		remaining = m.config.MaxMonthlyBudget - currentSpend
		alerting = alertsPast(currentSpend, m.config.MaxMonthlyBudget, m.config.AlertThreshold) // #1609: 0 is no threshold alert
	}

	return map[string]interface{}{
		"max_budget":             m.config.MaxMonthlyBudget,
		"current_spend":          currentSpend,
		"current_spend_list_net": m.reporter.GetCurrentMonthAmount(), // #1391
		"budget_used":            budgetUsed,
		"budget_remaining":       remaining,
		"alert_threshold":        m.config.AlertThreshold,
		"currency":               m.config.Pricing.Currency,
		"over_budget":            limitSet(m.config.MaxMonthlyBudget) && overLimit(currentSpend, m.config.MaxMonthlyBudget), // #3066
		"alert_triggered":        alerting,
	}
}

// OptimizeCosts suggests cost optimizations
func (m *Manager) OptimizeCosts(ctx context.Context) ([]CostRecommendation, error) {
	summary, err := m.reporter.GenerateReport(ctx, "month")
	if err != nil {
		return nil, fmt.Errorf("failed to generate cost summary: %w", err)
	}

	return summary.Recommendations, nil
}

// PerformScheduledTasks performs scheduled cost management tasks: scheduled
// reports and pricing-cache upkeep. It never drops recorded spend. Budgets are
// cumulative (#1247), so the 365-day purge it used to run lowered every total
// the purged records were part of (#1278); the store bounds the ledger itself,
// carrying trimmed records forward (#1275).
func (m *Manager) PerformScheduledTasks(ctx context.Context) error {
	// Generate and export reports if configured
	if m.config.Reporting.Enabled {
		if err := m.generateScheduledReports(ctx); err != nil {
			m.logger.Error("Failed to generate scheduled reports", "error", err)
		}
	}

	// Clear pricing cache if needed
	cacheStats := m.pricingMgr.GetCacheStats()
	if totalEntries, ok := cacheStats["total_entries"].(int); ok && totalEntries > 10000 {
		m.pricingMgr.ClearCache()
		m.logger.Info("Cleared pricing cache due to size", "entries", totalEntries)
	}

	return nil
}

// checkBudgetLimits checks if the operation would exceed the legacy monthly
// budget. A MaxMonthlyBudget of 0 means none is set (#1030).
func (m *Manager) checkBudgetLimits(additionalCost float64) error {
	if m.config.MaxMonthlyBudget <= 0 {
		return nil
	}
	currentSpend := m.GetCurrentMonthSpend()
	projectedSpend := currentSpend + additionalCost

	// The #3078 review: what isn't a finite number, or a NaN budget, is
	// refused, as overLimit judges it, with no overage, which it has none of.
	if !finiteAmount(projectedSpend) || math.IsNaN(m.config.MaxMonthlyBudget) {
		return errors.New(unjudgedText("monthly budget", "the operation's spend projected this month", "the budget",
			projectedSpend, m.config.MaxMonthlyBudget, "USD"))
	}
	if overLimit(projectedSpend, m.config.MaxMonthlyBudget) { // #3066
		over := projectedSpend - m.config.MaxMonthlyBudget
		at := amountsAt(over, projectedSpend, m.config.MaxMonthlyBudget) // #3021
		// usd puts the dollar sign on the amount: "less than $0.000001"
		// for one that reads as zero (#3059 review).
		usd := func(v float64) string {
			if rest, ok := strings.CutPrefix(at(v), "less than "); ok {
				return "less than $" + rest
			}
			return "$" + at(v)
		}
		return fmt.Errorf("operation would exceed monthly budget by %s: projected %s, budget %s",
			usd(over), usd(projectedSpend), usd(m.config.MaxMonthlyBudget))
	}

	return nil
}

// checkAndSendBudgetAlerts sends the alerts the budgets call for after spend
// was recorded for projectID (Issue #133): that project's budget, if it has
// one, and the global budgets (the `budget set --global` ceiling, the legacy
// monthly budget and budget periods), if any is set.
//
// #1679: it returned at once unless the legacy MaxMonthlyBudget was set, which
// defaults to 0, and then checked the global budget alone. So no upload, sync,
// migrate, resume or ghostship cycle sent a project's alert or the ceiling's,
// as the alerts guide says they do.
//
// The notifier's cooldown (#1605) is the only one: per alert scope, type and
// channel, started only by a delivery, and kept in a file on this host
// (#1680). Alerts stay opt-in: every channel is off until it is configured.
// So each alert is logged as a warning as well, whether a channel delivers it
// or not: with no channel configured the log is the only sign of a budget
// past its threshold (the #1679 review). The log has a cooldown of its own,
// like a channel's, so a 5-minute ghostship cycle doesn't warn 288 times a
// day; a repeat within it is logged at debug level.
func (m *Manager) checkAndSendBudgetAlerts(ctx context.Context, projectID string) error {
	var errs []error
	if _, ok := m.config.ProjectBudgets[projectID]; ok && projectID != "" {
		if err := m.logAndNotify(ctx, projectID); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", projectID, err))
		}
	}
	if len(m.globalBudgets()) > 0 {
		if err := m.logAndNotify(ctx, ""); err != nil {
			errs = append(errs, fmt.Errorf("global budget: %w", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("failed to send budget alert: %w", err)
	}
	return nil
}

// logAndNotify is CheckAndNotifyBudgetStatus through the Manager's notifier,
// with each alert logged first: as a warning, or at debug level when the
// log's cooldown holds it.
func (m *Manager) logAndNotify(ctx context.Context, projectID string) error {
	alerts, err := m.CheckBudgetAlerts(ctx, projectID)
	if err != nil {
		return fmt.Errorf("failed to check budget status: %w", err)
	}
	for _, a := range alerts {
		m.logAlert(a)
	}
	return sendAlerts(ctx, m.notifier, alerts)
}

// logChannel is the log's cooldown channel.
const logChannel = "log"

// logAlert logs a: as a warning, once per cooldown period in this process for
// its scope and type, and at debug level otherwise.
//
// The log's cooldown is this process's alone (m.logCooldowns), never the
// cooldown file the channels share: an interactive `upload` warns on stderr
// at each run, which may be the only signal its user gets, and a long-running
// `ghostship run` once per cooldown. Kept in the file, a cron run or a daemon
// on the host silenced the interactive user's warning (the #1679 review,
// round 5).
func (m *Manager) logAlert(a *BudgetAlert) {
	attrs := []any{"type", a.Type, "severity", a.Severity,
		"project_id", a.ProjectID, "global", a.IsGlobal, "description", a.Description}
	if m.notifier == nil {
		m.logger.Warn("budget alert", attrs...)
		return
	}
	if m.logCooldowns == nil {
		m.logCooldowns = newAlertCooldowns()
	}
	k := cooldownKey{scope: alertScope(a), kind: a.Type, condition: a.condition, channel: logChannel}
	period := m.notifier.config.CooldownPeriod
	if why := m.logCooldowns.reserve(k, period); why != "" {
		m.logger.Debug("budget alert", append(attrs, "held", why)...)
		return
	}
	m.logger.Warn("budget alert", attrs...)
	m.logCooldowns.delivered(k, period)
}

// generateScheduledReports generates reports according to schedule
func (m *Manager) generateScheduledReports(ctx context.Context) error {
	var period string

	switch m.config.Reporting.Frequency {
	case "daily":
		period = "today"
	case "weekly":
		period = "week"
	case "monthly":
		period = "month"
	default:
		period = "week"
	}

	summary, err := m.reporter.GenerateReport(ctx, period)
	if err != nil {
		return fmt.Errorf("failed to generate %s report: %w", period, err)
	}

	// Export report
	timestamp := time.Now().Format("2006-01-02")
	filename := fmt.Sprintf("cost-report-%s-%s.%s", period, timestamp, m.config.Reporting.ExportFormat)
	outputPath := fmt.Sprintf("/tmp/%s", filename)

	if err := m.reporter.ExportReport(ctx, summary, m.config.Reporting.ExportFormat, outputPath); err != nil {
		return fmt.Errorf("failed to export report: %w", err)
	}

	// Upload to S3 if configured
	if m.config.Reporting.ReportBucket != "" {
		s3Key := fmt.Sprintf("cost-reports/%d/%02d/%s",
			time.Now().Year(), time.Now().Month(), filename)

		if err := m.reporter.UploadReportToS3(ctx, outputPath, m.config.Reporting.ReportBucket, s3Key); err != nil {
			return fmt.Errorf("failed to upload report to S3: %w", err)
		}
	}

	m.logger.Info("Scheduled cost report generated", "period", period, "file", filename)
	return nil
}

// GetPricingStats returns pricing cache statistics
func (m *Manager) GetPricingStats() map[string]interface{} {
	return m.pricingMgr.GetCacheStats()
}

// ValidateConfig validates the cost configuration
func (m *Manager) ValidateConfig() error {
	if m.config.MaxMonthlyBudget < 0 {
		return fmt.Errorf("max_monthly_budget cannot be negative (use 0 for no monthly budget)")
	}

	if m.config.AlertThreshold < 0 || m.config.AlertThreshold > 1 {
		return fmt.Errorf("alert_threshold must be between 0.0 and 1.0")
	}

	if m.config.RequireApprovalOver < 0 {
		return fmt.Errorf("require_approval_over cannot be negative")
	}

	// The contract pricing (#1391): discounts in [0, 100), known classes and
	// components, no negative override.
	return m.config.Pricing.Validate()
}

// GetCurrentPricing returns current pricing for common operations
func (m *Manager) GetCurrentPricing(ctx context.Context, region string) (map[string]interface{}, error) {
	pricing := make(map[string]interface{})

	// Get storage pricing for different classes
	storagePricing := make(map[string]float64)
	storageClasses := []config.StorageClass{
		config.StorageClassStandard,
		config.StorageClassStandardIA,
		config.StorageClassIntelligentTiering,
		config.StorageClassGlacier,
		config.StorageClassDeepArchive,
	}

	// #1300: each price records where it came from. "source" used to say
	// aws_pricing_api whenever the API was enabled in config, even when every
	// lookup had failed over to the static table.
	storageSources := make(map[string]string)
	for _, class := range storageClasses {
		price, err := m.pricingMgr.getStoragePrice(ctx, class, region)
		if err != nil {
			m.logger.Warn("Failed to get pricing for storage class", "class", class, "error", err)
			continue
		}
		storagePricing[string(class)] = price
		storageSources[string(class)] = pricingSourceLabel(m.pricingMgr.storagePriceSource(class, region))
	}

	pricing["storage_per_gb_month"] = storagePricing

	// Get request pricing
	requestPricing := make(map[string]float64)
	putPrice, _ := m.pricingMgr.getRequestPrice(ctx, "PUT", config.StorageClassStandard, region)
	getPrice, _ := m.pricingMgr.getRequestPrice(ctx, "GET", config.StorageClassStandard, region)

	requestPricing["put_per_1000"] = putPrice
	requestPricing["get_per_1000"] = getPrice

	pricing["requests"] = requestPricing
	requestSources := map[string]string{
		"put_per_1000": pricingSourceLabel(m.pricingMgr.requestPriceSource("PUT", config.StorageClassStandard, region)),
		"get_per_1000": pricingSourceLabel(m.pricingMgr.requestPriceSource("GET", config.StorageClassStandard, region)),
	}

	// Add metadata
	pricing["region"] = region
	pricing["currency"] = m.config.Pricing.Currency
	pricing["last_updated"] = time.Now().Format(time.RFC3339)
	pricing["source"] = summarizePricingSources(storageSources, requestSources)
	// #1391: the date the fallback table was last checked, when any price is
	// its.
	if pricing["source"] != "aws_pricing_api" && pricing["source"] != "custom_pricing" {
		pricing["fallback_table_verified_on"] = pricingfallback.VerifiedOn
	}
	pricing["price_sources"] = map[string]map[string]string{
		"storage_per_gb_month": storageSources,
		"requests":             requestSources,
	}

	// #1391: the prices above are AWS's list prices. With contract pricing,
	// each one's net price too, and what made it.
	if ct := m.pricingMgr.contract; !ct.Empty() {
		var applied []string
		net := func(class config.StorageClass, component pricingfallback.Component, verb string, list float64) float64 {
			r := ct.Rate(class, component, verb, list)
			if r.Override || r.Net != r.List {
				applied = pricelist.MergeNames(applied, r.Applied...)
			}
			return r.Net
		}
		storageNet := make(map[string]float64, len(storagePricing))
		for _, class := range storageClasses {
			if price, ok := storagePricing[string(class)]; ok {
				storageNet[string(class)] = net(class, pricingfallback.ComponentStorage, "", price)
			}
		}
		pricing["storage_per_gb_month_net"] = storageNet
		pricing["requests_net"] = map[string]float64{
			"put_per_1000": net(config.StorageClassStandard, pricingfallback.ComponentRequests, "PUT", putPrice),
			"get_per_1000": net(config.StorageClassStandard, pricingfallback.ComponentRequests, "GET", getPrice),
		}
		pricing["discounts_applied"] = applied
	}

	return pricing, nil
}

// GetReporter returns the cost reporter (Issue #147 Phase 2)
func (m *Manager) GetReporter() *CostReporter {
	return m.reporter
}

// QueryCostsByDVCStage returns an aggregated cost summary for a named DVC pipeline stage (Issue #186).
func (m *Manager) QueryCostsByDVCStage(stage string) (*DVCStageSummary, error) {
	return m.reporter.QueryCostsByDVCStage(stage)
}

// QueryCostsByGitCommit returns all cost records tagged with the given git commit SHA (Issue #186).
func (m *Manager) QueryCostsByGitCommit(commit string) ([]CostRecord, error) {
	return m.reporter.QueryCostsByGitCommit(commit)
}

// GenerateNSFComplianceReport creates an NSF data-management compliance report (Issue #187).
func (m *Manager) GenerateNSFComplianceReport(budgetID, grantNumber string) (*ComplianceReport, error) {
	return m.reporter.GenerateNSFComplianceReport(budgetID, grantNumber)
}

// GenerateNIHComplianceReport creates an NIH data-management compliance report (Issue #187).
func (m *Manager) GenerateNIHComplianceReport(budgetID, grantNumber string) (*ComplianceReport, error) {
	return m.reporter.GenerateNIHComplianceReport(budgetID, grantNumber)
}

// GetAlertConfig returns the current alert configuration (Issue #147 Phase 4, #630):
// the persisted config (or disabled defaults when none has been configured), with
// secrets filled from the environment.
func (m *Manager) GetAlertConfig() *BudgetAlertConfig {
	base := m.alertConfig
	if base == nil {
		base = DefaultBudgetAlertConfig()
	}
	return withSecretsFromEnv(base)
}

// UpdateAlertConfig validates, persists, and activates a new alert configuration
// (Issue #147 Phase 4, #630). Validation is done against the env-filled config so a
// secret supplied via the environment (e.g. CARGOSHIP_SLACK_WEBHOOK_URL) satisfies the
// "required when enabled" checks. The non-secret config is persisted to the budget
// store (secrets are json:"-" and never written); the live notifier is rebuilt so
// subsequent alerts actually deliver.
func (m *Manager) UpdateAlertConfig(config *BudgetAlertConfig) error {
	if config == nil {
		return fmt.Errorf("alert config cannot be nil")
	}
	effective := withSecretsFromEnv(config)
	if effective.EmailEnabled {
		if effective.SMTPHost == "" {
			return fmt.Errorf("SMTP host is required when email is enabled")
		}
		if len(effective.EmailRecipients) == 0 {
			return fmt.Errorf("email recipients are required when email is enabled")
		}
	}
	// #1461: only when Slack is being turned on. Its URL is never stored, so
	// once Slack was configured every later save in a process without
	// CARGOSHIP_SLACK_WEBHOOK_URL (configuring email, disabling a channel)
	// failed here; the daemon that delivers gets the URL from its environment.
	alreadyOn := m.alertConfig != nil && m.alertConfig.SlackEnabled
	if effective.SlackEnabled && effective.SlackWebhookURL == "" && !alreadyOn {
		return fmt.Errorf("slack webhook URL is required when slack is enabled (pass --webhook-url, or set %s)", envSlackWebhookURL)
	}

	m.alertConfig = config
	if err := m.saveState(); err != nil {
		return fmt.Errorf("persist alert config: %w", err)
	}
	m.notifier = m.rebuiltNotifier(effective)
	return nil
}

// ErrTestAlertNotDelivered is returned by SendTestAlert when an enabled
// channel, or every channel, didn't deliver the test alert (#1461).
var ErrTestAlertNotDelivered = errors.New("the test alert was not delivered")

// SendTestAlert sends a test alert through the configured channels, or only
// channel when it's set, and returns the channels that delivered it (Issue #147
// Phase 4).
//
// #1461: it reported success when nothing was delivered: a disabled channel,
// one with no URL (the Slack and webhook URLs are never stored, #630) and one
// in its cooldown were all skipped without a word. It now returns
// ErrTestAlertNotDelivered, naming each enabled channel that wasn't tried and
// why, or saying that none is enabled.
func (m *Manager) SendTestAlert(ctx context.Context, alert *BudgetAlert, channel string) ([]string, error) {
	config := m.GetAlertConfig()
	if config == nil {
		return nil, fmt.Errorf("no alert configuration found")
	}

	// Create notifier
	notifier := NewBudgetAlertNotifier(config, m.awsConfig)

	// If channel specified, temporarily enable only that channel
	if channel != "" {
		testConfig := *config
		testConfig.EmailEnabled = false
		testConfig.SlackEnabled = false
		testConfig.WebhookEnabled = false
		testConfig.CloudWatchEnabled = false

		switch channel {
		case "email":
			testConfig.EmailEnabled = config.EmailEnabled
			testConfig.EmailRecipients = config.EmailRecipients
			testConfig.SMTPHost = config.SMTPHost
			testConfig.SMTPPort = config.SMTPPort
			testConfig.SMTPUsername = config.SMTPUsername
			testConfig.SMTPPassword = config.SMTPPassword
			testConfig.SMTPFrom = config.SMTPFrom
			testConfig.SMTPUseTLS = config.SMTPUseTLS
		case "slack":
			testConfig.SlackEnabled = config.SlackEnabled
			testConfig.SlackWebhookURL = config.SlackWebhookURL
			testConfig.SlackChannel = config.SlackChannel
			testConfig.SlackUsername = config.SlackUsername
		case "webhook":
			testConfig.WebhookEnabled = config.WebhookEnabled
			testConfig.WebhookURL = config.WebhookURL
			testConfig.WebhookHeaders = config.WebhookHeaders
			testConfig.WebhookTimeout = config.WebhookTimeout
		case "cloudwatch":
			testConfig.CloudWatchEnabled = config.CloudWatchEnabled
			testConfig.CloudWatchNamespace = config.CloudWatchNamespace
		default:
			return nil, fmt.Errorf("unknown channel: %s", channel)
		}

		notifier = NewBudgetAlertNotifier(&testConfig, m.awsConfig)
	}

	delivered, skipped, err := notifier.send(ctx, alert)
	if err != nil {
		return delivered, err
	}
	switch {
	case len(delivered) == 0 && len(skipped) == 0 && channel != "":
		return nil, fmt.Errorf("%w: %s is not enabled ('cargoship alerts configure %s')", ErrTestAlertNotDelivered, channel, channel)
	case len(delivered) == 0 && len(skipped) == 0:
		return nil, fmt.Errorf("%w: no alert channel is enabled ('cargoship alerts configure')", ErrTestAlertNotDelivered)
	case len(skipped) > 0 && len(delivered) == 0:
		return nil, fmt.Errorf("%w: %s", ErrTestAlertNotDelivered, strings.Join(skipped, "; "))
	case len(skipped) > 0:
		return delivered, fmt.Errorf("%w on every channel: delivered on %s, but %s",
			ErrTestAlertNotDelivered, strings.Join(delivered, ", "), strings.Join(skipped, "; "))
	}
	return delivered, nil
}
