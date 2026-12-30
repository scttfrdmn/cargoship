package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// loadBudgetGate loads the cost manager the pre-write budget gate enforces
// (#1078). upload and ghostship run used to drop a load error and write anyway,
// so a budget store that exists but can't be read (corrupt, unreadable,
// unreachable) meant no budget was enforced, silently. Now that is an error
// naming --ignore-budget; action says what is refused ("upload", "run").
//
// With no budget store at all there is no budget to enforce, so a load failure
// only warns on warn and returns a nil manager (enforceBudgetCaps is then a no-op).
//
// A config file that sets a budget refuses too, as a usage error (#1694):
// budgets aren't read from the file, so the command would run with none of
// them enforced.
func loadBudgetGate(ctx context.Context, warn io.Writer, action string) (*cost.Manager, error) {
	if err := refuseFileBudgets(userSettings(), action); err != nil {
		return nil, err
	}
	mgr, err := loadCostManager(ctx)
	if err == nil {
		return mgr, nil
	}
	if errors.Is(err, cost.ErrBudgetStoreCorrupt) || budgetStoreExists() {
		return nil, fmt.Errorf("refusing to %s: budgets can't be enforced because the budget store could not be loaded: %w "+
			"(repair the store, or pass --ignore-budget to %s without the budget check)", action, err, action)
	}
	_, _ = fmt.Fprintf(warn, "⚠️  budget check skipped: there is no budget store, and the cost manager could not load: %v\n", err)
	return nil, nil
}

// fileBudgetSections are the cost_control sections that set a budget or its
// alert in the config file. No command reads them: budgets live in the budget
// store. #3063: the global budget the old docs had users write is among them
// (docs/guides/config/files.md through v0.45.0, docs/BUDGET.md from v0.7.3
// to v0.13.2); no release read it.
var fileBudgetSections = []string{
	"cost_control.project_budgets",
	"cost_control.global_budget",
	"cost_control.budget_periods",
	"cost_control.max_monthly_budget",
	"cost_control.alert_threshold",
	"cost_control.enabled",
	"cost_control.max_budget",
	"cost_control.max_volume_gb",
	"cost_control.volume_alert_threshold",
	"cost_control.period_type",
	"cost_control.period_start",
	"cost_control.period_end",
	"cost_control.grant_name",
	"cost_control.enable_rollover",
}

// refuseFileBudgets refuses a budget-checked command, action, whose config
// file s sets a budget (#1694). Such a budget isn't read, so the command ran
// with it unenforced, and the warning every run gives was the only sign. Each
// command that doesn't check budgets, budget set among them, keeps just that
// warning.
func refuseFileBudgets(s *config.FileSettings, action string) error {
	keys := fileBudgetKeys(s)
	if len(keys) == 0 {
		return nil
	}
	return fmt.Errorf("%w: refusing to %s: %s sets %s, but CargoShip doesn't read budgets from the config file, "+
		"so none of them would be enforced. Set each in the budget store with "+
		"'cargoship budget set <project> --cost USD --volume GB' (or 'cargoship budget set --global'), "+
		"then remove them from the file; or pass --ignore-budget to %s without the budget check",
		ErrUsage, action, s.Path, summarizeKeys(keys), action)
}

// writerCommands are the commands that refuse a config file's budget
// (refuseFileBudgets) and its security policies (refuseFilePolicies).
const writerCommands = "upload, sync, create upload, resume, migrate and ghostship run"

// fileBudgetKeys are the keys of s that set a budget (#1694): those under
// fileBudgetSections. #3063: but for one merged in that is another section's
// (s.MergedIn), an enabled from a defaults block magika or metrics shares,
// which is warned of as ignored in cost_control.
func fileBudgetKeys(s *config.FileSettings) []string {
	return slices.DeleteFunc(keysUnder(s.CostControl, fileBudgetSections), func(k string) bool {
		return mergedInNote(s, k) != ""
	})
}

// filePolicySections are the security keys that read as policy but that
// nothing enforces (#2318). security.require_encryption, which is enforced,
// isn't among them.
var filePolicySections = config.SecurityPolicyKeys()

// filePolicyKeys are the keys of s that set a security policy nothing
// enforces (#2318). #2318 review: two kinds aren't one, and are warned about
// (warnedPolicyKeys), not refused:
//   - security.allowed_storage_classes set to the six-class default an older
//     setup wrote (OldDefaultStorageClasses), which the user never chose.
//     Refusing it refused every write, a fleet writer's cycles included, from
//     every config file that setup saved before v0.42.0.
//   - a key set to a value that restricts nothing (InertPolicyKeys): no
//     value, an empty list, a max_file_size of 0.
func filePolicyKeys(s *config.FileSettings) []string {
	return slices.DeleteFunc(keysUnder(s.Unread, filePolicySections), func(k string) bool {
		return warnedPolicyKey(s, k)
	})
}

// warnedPolicyKey reports whether key, which s sets, is a policy key that is
// warned about rather than refused: see filePolicyKeys.
func warnedPolicyKey(s *config.FileSettings, key string) bool {
	return (key == oldSetupPolicyKey && s.OldDefaultStorageClasses) || slices.Contains(s.InertPolicyKeys, key)
}

// inertPolicyNote is what every command says of a config file, path, that
// sets keys, policy keys, to values that restrict nothing (#2318 review).
func inertPolicyNote(path string, keys []string) string {
	it, they, has := "it", "it", "has"
	if len(keys) > 1 {
		it, they, has = "them", "they", "have"
	}
	return fmt.Sprintf("%s sets %s to no value that restricts anything (no value, an empty list, or a size of 0). "+
		"Nothing enforces %s, so %s %s no effect, and %s can be removed", path, summarizeKeys(keys), it, they, has, they)
}

// oldDefaultStorageClassesNote is what every command says of a config file,
// path, whose security.allowed_storage_classes is the default an older setup
// wrote (#2318 review). #2628: it doesn't say the list has no effect, since
// it refuses GLACIER_IR.
func oldDefaultStorageClassesNote(path string) string {
	return fmt.Sprintf("%s sets %s to the six-class default that cargoship setup before v0.42.0 (or config --show "+
		"before v0.41.1) wrote into the file. Nothing enforces it as a policy, and it can be removed. "+
		"It doesn't list GLACIER_IR, so until it is removed, a write to GLACIER_IR is refused",
		path, oldSetupPolicyKey)
}

// refuseOldDefaultClass refuses a writer, action, that stores in one of
// classes while its config file s sets security.allowed_storage_classes to
// the six-class default an older setup wrote (#2318 review round 3). That
// list is warned about, not refused, since nobody chose it; but it doesn't
// list GLACIER_IR, which came after it, so a write to GLACIER_IR would go
// ahead as though the list allowed it. A class of "" is one the run doesn't
// choose, as under --auto-tier, which never picks GLACIER_IR.
func refuseOldDefaultClass(s *config.FileSettings, action string, classes ...string) error {
	if reason := oldDefaultClassReason(s, classes...); reason != "" {
		return fmt.Errorf("%w: refusing to %s: %s", ErrUsage, action, reason)
	}
	return nil
}

// pulledConfigClassRefusal is refuseOldDefaultClass for a config ghostship
// run pulls, version: it names the version, as the agent's other refusals of
// a pulled config do, and it isn't a usage error. The agent runs the last
// config it adopted instead, so there it is the writer's config error, and a
// --once run that fails for it exits 1 (#2318 review rounds 4 and 5). It
// said "refusing to run" while the run went ahead.
func pulledConfigClassRefusal(s *config.FileSettings, version int, classes ...string) error {
	if reason := oldDefaultClassReason(s, classes...); reason != "" {
		return fmt.Errorf("refusing config version %d: %s", version, reason)
	}
	return nil
}

// oldDefaultClassReason says why a write to one of classes is refused while
// the config file s sets the six-class default an older setup wrote, or is ""
// when none is.
func oldDefaultClassReason(s *config.FileSettings, classes ...string) string {
	if s == nil || !s.OldDefaultStorageClasses {
		return ""
	}
	for _, c := range classes {
		if c == "" || config.OldSetupListsClass(c) {
			continue
		}
		class := cargoconfig.NormalizeStorageClass(c)
		return fmt.Sprintf("it stores in %s, and %s sets %s to the six-class default that cargoship setup before "+
			"v0.42.0 (or config --show before v0.41.1) wrote into the file, which doesn't list %s. Nothing enforces "+
			"that list, so the write would go ahead as though it allowed %s. Remove %s from the file, and the write "+
			"proceeds; 'cargoship config --validate' checks the file",
			class, s.Path, oldSetupPolicyKey, class, class, oldSetupPolicyKey)
	}
	return ""
}

// keysUnder returns the keys that are one of sections or under one.
func keysUnder(keys, sections []string) []string {
	var under []string
	for _, k := range keys {
		for _, sec := range sections {
			if k == sec || strings.HasPrefix(k, sec+".") {
				under = append(under, k)
				break
			}
		}
	}
	return under
}

// refuseFilePolicies refuses a command, action, one of writerCommands, when
// its config file s sets a security policy nothing enforces (#2318): no file
// was left out for its extension or size, and no region or storage class
// refused, and the warning of keys nothing reads was the only sign. Each
// writer refuses, whether or not it checks budgets (--ignore-budget doesn't
// skip this). Every other command keeps just that warning: those that write
// nothing, and balance --execute and dataset prune, which repack or rewrite
// what is already stored (#2318 review).
//
// classes are the storage classes the command stores in, once it has them:
// with the six-class default an older setup wrote, a class it doesn't list
// is refused too (refuseOldDefaultClass).
func refuseFilePolicies(s *config.FileSettings, action string, classes ...string) error {
	keys := filePolicyKeys(s)
	if len(keys) == 0 {
		return refuseOldDefaultClass(s, action, classes...)
	}
	them := "them"
	if len(keys) == 1 {
		them = "it"
	}
	var setup string
	if slices.Contains(keys, oldSetupPolicyKey) {
		setup = " (" + oldSetupPolicyKey + " isn't the six-class default an older cargoship setup wrote, which is only " +
			"warned about, so it reads as a list someone chose)"
	}
	var example string
	if slices.ContainsFunc(keys, func(k string) bool { return slices.Contains(exampleConfigPolicyKeys, k) }) {
		example = exampleConfigPolicyNote
	}
	return fmt.Errorf("%w: refusing to %s: %s sets %s, but CargoShip doesn't enforce %s: no file is left out for its extension "+
		"or size, and no region or storage class is refused. Remove %s from the file%s; security.require_encryption, "+
		"which is enforced, can stay.%s 'cargoship config --validate' checks the file",
		ErrUsage, action, s.Path, summarizeKeys(keys), them, them, setup, example)
}

// exampleConfigPolicyKeys are the policy keys the example config set before
// v0.46.0 (#2318 review round 3): config --edit wrote it into a new file,
// and config --generate printed it, saying to save it as the config file.
var exampleConfigPolicyKeys = []string{"security.allowed_regions", "security.blocked_extensions", "security.max_file_size"}

// exampleConfigPolicyNote is what refuseFilePolicies says when it refuses one
// of exampleConfigPolicyKeys.
const exampleConfigPolicyNote = " Before v0.46.0, config --edit wrote, and config --generate printed to be saved as " +
	"the config file, an example that set allowed_regions [us-west-2, us-east-1], max_file_size 10GB and " +
	"blocked_extensions [.exe, .bat, .sh]: in a file that came from either, those values are the example's, not a policy."

// oldSetupPolicyKey is the policy key cargoship setup wrote, with its default
// list, into every config file it saved before v0.42.0 (#909), and config
// --show over the file before v0.41.1 (#891): each saved the whole Config.
const oldSetupPolicyKey = "security.allowed_storage_classes"

// enforceBudgetCaps is the pre-write cost/volume gate (#629): it refuses an upload or
// sync cycle that would exceed a configured volume quota or cost budget for projectID,
// returning the typed *cost.VolumeQuotaExceededError / *cost.BudgetExceededError so the
// caller can abort BEFORE any bytes move.
//
// It is a no-op when mgr is nil or no cap is configured for projectID (the check
// functions fall through to the global cap, then to "allow"). The volume quota is
// enforced exactly, on the records. A cost budget is enforced on its window's projected
// total (#1475, cost.Manager.CheckWindowBudgets): what the window accrued, the data
// stored now kept to the window's end, and the upload, priced on its raw bytes with,
// for a chunked upload, an allowance for the archive's own overhead (#1970, pricedBytes).
// If a load's cost estimate fails in a class (e.g. a pricing lookup is unavailable),
// it isn't priced there, rather than blocking a backup: the window is still checked
// with every load and class that was priced, warn is told what wasn't when a cost
// budget applies, and an accrual ledger the budget can't be enforced on still refuses.
// Before #1987's review, the first failed estimate dropped every load already priced,
// and nothing said so. With cost_control.require_live_pricing set and a cost budget to
// enforce, it fails closed instead, and refuses an estimate priced from the fallback
// table (#1391). Budgets read from an S3 store's local mirror
// (cost.Manager.BudgetsFromMirror) refuse while a cost budget or volume quota
// in it applies; with neither, the upload goes ahead, and warn is told that a
// budget or quota set in the store since the mirror was written isn't
// enforced.
//
// loads are the uploads the operation makes, usually one. Each is priced on its
// own, so one upload's large chunks can't average away another's per-object
// minimums, and at the class it can land in whose cost in the window is the most.
//
// It re-reads the budget store first (#1441): ghostship run builds its manager
// once and gates every cycle with it, so without the reload a budget set after
// the agent started was never enforced, and each agent counted only its own
// spend against a shared ceiling. A store that can't be re-read refuses, as one
// that can't be loaded does (#1078).
//
// #2880: a cost budget's gate reserves what it lets through
// (cost.Manager.ReserveUploads), so a gate in another process counts this
// upload until its record does, and it returns the hold, nil when it
// reserved nothing. The caller defers endBudgetHold at once, names the hold
// for its upload just before the run (nameBudgetHold), marks it by what the
// run stored as soon as the run returns (ranBudgetHold), and gives the hold
// to the record (completedCost.hold): the reservation goes as the command,
// or the cycle, returns once the record counts what the run stored, or
// nothing of it is left, and is left for the upload's resume otherwise. A
// load of a resume names its upload (budgetLoad.uploadID), so the
// reservation of the run it resumes, which died or left it, is replaced; a
// ghostship cycle's names its series (budgetLoad.series), so the
// reservation a failed cycle of it left is.
func enforceBudgetCaps(ctx context.Context, warn io.Writer, mgr *cost.Manager, projectID string, sc cargoconfig.StorageClass, region string,
	loads ...budgetLoad) (*cost.BudgetHold, error) {
	holds, err := gateBudgetCaps(ctx, warn, mgr, projectID, sc, region, false, loads...)
	if len(holds) == 0 {
		return nil, err
	}
	return holds[0], err
}

// enforceBudgetCapsEach is enforceBudgetCaps for uploads of their own, one
// for each of loads, as create upload's directories are: the gate checks
// them together, as one, and reserves for each on its own, so each hold
// ends by what its own upload stored and recorded (#2880 review). It
// returns a hold for each load, in order, or none.
func enforceBudgetCapsEach(ctx context.Context, warn io.Writer, mgr *cost.Manager, projectID string, sc cargoconfig.StorageClass,
	region string, loads ...budgetLoad) ([]*cost.BudgetHold, error) {
	return gateBudgetCaps(ctx, warn, mgr, projectID, sc, region, true, loads...)
}

// gateBudgetCaps is enforceBudgetCaps, with a hold for each of loads when
// each is set, or one for them all.
func gateBudgetCaps(ctx context.Context, warn io.Writer, mgr *cost.Manager, projectID string, sc cargoconfig.StorageClass, region string,
	each bool, loads ...budgetLoad) ([]*cost.BudgetHold, error) {
	if mgr == nil {
		return nil, nil
	}
	if err := reloadGate(ctx, mgr); err != nil {
		return nil, fmt.Errorf("refusing: budgets can't be enforced because the budget store could not be re-read: %w "+
			"(repair the store, or pass --ignore-budget to skip the budget check)", err)
	}
	var sizeGB float64
	for _, l := range loads {
		sizeGB += l.sizeGB
		if l.stored != nil {
			sizeGB += l.stored.sizeGB // #2199: the resume's record counts it
		}
	}
	// On the records, before the loads are priced; the gate checks the
	// volume quotas again with the uploads in flight counted
	// (cost.Manager.ReserveUploads, #2947).
	if err := mgr.CheckProjectVolumeQuota(projectID, sizeGB); err != nil {
		return nil, refuseUnenforceable(err)
	}
	// #1475 (issuecomment-7506047969): budgets read from the local mirror
	// refuse while a cost budget in it applies (CheckWindowBudgets), or a
	// volume quota (CheckProjectVolumeQuota, round 3). With neither, the
	// upload goes ahead, but loudly: a budget or quota set in the store
	// since the mirror was written isn't in it.
	var fromMirror *cost.BudgetsFromMirrorError
	if errors.As(mgr.BudgetsFromMirror(), &fromMirror) && !mgr.WindowBudgetsApply(projectID) && !mgr.VolumeQuotasApply(projectID) {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: %v; no cost budget or volume quota in it applies to this upload, so it goes ahead, "+
			"but a budget or quota set in the store since %s isn't enforced on this run\n", fromMirror, fromMirror.Since())
	}
	var unpriced []string
	// price is l in each class its objects can land in (#1443): the gate
	// prices it at the dearest in the window. #1970: on its raw bytes and
	// the archive's allowance. #2199: what a resume's interrupted runs
	// stored is priced from when the first run started (since).
	price := func(l budgetLoad) ([]cost.NewUpload, error) {
		bytes := l.pricedBytes()
		var alts []cost.NewUpload
		for _, class := range l.storageClasses(sc) {
			est, err := mgr.EstimateOperationCost(ctx, "upload", float64(bytes)/(1<<30), l.objects, class, region)
			if lerr := mgr.CheckLivePricing(projectID, est, err); lerr != nil {
				return nil, fmt.Errorf("%w; allow pricing:GetProducts for these credentials, or pass --ignore-budget to skip the budget check", lerr)
			}
			if err == nil && est == nil {
				err = errors.New("no estimate")
			}
			var u cost.NewUpload
			if err == nil {
				u, err = cost.NewUploadOf(class, bytes, est)
				u.Small = l.smallObjects(bytes) // #2198
			}
			if err != nil {
				unpriced = append(unpriced, fmt.Sprintf("%.2f GiB in %s (%v)", l.sizeGB, class, err))
				continue
			}
			u.StoredSince = l.since
			alts = append(alts, u)
		}
		return alts, nil
	}
	var reqs []cost.HoldRequest
	for _, l := range loads {
		if len(reqs) == 0 || each {
			reqs = append(reqs, cost.HoldRequest{})
		}
		q := &reqs[len(reqs)-1]
		q.UploadID, q.Series = cmp.Or(q.UploadID, l.uploadID), cmp.Or(q.Series, l.series)
		q.Location = cmp.Or(q.Location, l.location) // #3018
		for _, part := range []*budgetLoad{&l, l.stored} {
			if part == nil {
				continue
			}
			// #2947: its size, as the volume quota counts it, whether or not
			// it can be priced: one that can't has no load to reserve for a
			// cost budget, and is reserved for the volume quotas alone.
			q.VolumeBytes += part.volumeBytes()
			alts, err := price(*part)
			if err != nil {
				return nil, err
			}
			if len(alts) > 0 {
				q.Loads = append(q.Loads, alts)
			}
		}
	}
	if len(unpriced) > 0 && mgr.WindowBudgetsApply(projectID) {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: part of this upload couldn't be priced, so the cost budget was checked without it, "+
			"which errs low: %s\n", strings.Join(unpriced, "; "))
	}
	holds, err := mgr.ReserveUploads(projectID, reqs...)
	if len(holds) > 0 {
		for _, note := range holds[0].Notes() {
			_, _ = fmt.Fprintf(warn, "⚠️  budget check: %s\n", note)
		}
	}
	return holds, refuseUnenforceable(err)
}

// endBudgetHold ends hold, enforceBudgetCaps's, as the command or the cycle
// that gated returns (#2880). The reservation goes once nothing its upload
// stored is left uncounted: the run stored nothing (ranBudgetHold), a
// record counts what it stored (completedCost.hold), or none of it is left.
// Otherwise, as when a signal stopped the run after it stored data, it
// failed, or its record did, the reservation is left, erring high, and warn
// is told so, with the ways on (#2880 review). One that couldn't be
// released or left is warned of on warn. A nil hold does nothing.
func endBudgetHold(warn io.Writer, hold *cost.BudgetHold) {
	left, err := hold.End()
	if err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: %v\n", err)
	}
	if !left {
		return
	}
	// #2880 review, round 15: as long as other gates count it, which, for
	// one holding stored data whose leave failed, is past its expiry.
	until := hold.CountedUntil().UTC().Format("2006-01-02 15:04 UTC")
	id := hold.UploadID()
	// #2988: the ways on of its own upload, which this run names, so with
	// no check that it is the run's: a delete's dry run first, and the
	// release once a second says nothing is stored.
	// #3018 review, round 5: by its own id where a release by the
	// upload's would remove another reservation of it too.
	r := cost.GateReservation{UploadID: id, ID: hold.ID(), Project: hold.Project(), Location: hold.Location(),
		Refused: hold.VersionRefused(), StateRemoved: hold.StateRemoved(), NoResume: !hold.Resumable(),
		Unconfirmed: hold.Unconfirmed(), SharedUpload: hold.SharedUpload()} // #3018
	switch {
	case id == "":
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: this run stored data that no record counts, so its budget reservation stays, "+
			"and other gates count it, until %s; once that data is deleted or counted, `%s` removes it\n",
			until, cost.ReleaseCommand(hold.ID()))
	case hold.Completed():
		// #2880 review, round 3: a completed upload has nothing to resume.
		// #3013: the dry run first, and what to check in it.
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s is complete, but no record counts it, so its budget reservation "+
			"stays, and other gates count it, until %s. %s\n", termsafe.Line(id), until,
			cost.AdoptText(hold.Project(), hold.Location(), id, r.ReleaseCommand()))
	case hold.Series() != "":
		// #2988: the writer's resume, or, with credentials that can, the delete.
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s stored data that no record counts, so its budget reservation stays, "+
			"and other gates count it, until %s. What it stored stays in S3, an upload of its own, which this writer can't "+
			"delete, so its later cycles of the watch path keep the reservation counted. %s\n", termsafe.Line(id), until,
			cost.CycleWaysText(r, false))
	case hold.VersionRefused():
		// #2880 review, round 4: its local resume state is marked refused,
		// or removed, so the resume the default names refuses too.
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s stored data that no record counts, so its budget reservation stays, "+
			"and other gates count it, until %s. A check refused its version, so no resume may complete it. %s; running the "+
			"command that started the upload again stores a new version\n", termsafe.Line(id), until, cost.DeleteWaysText(r, false))
	case hold.StateRemoved():
		// #2880 review, round 6: its failure's cleanup removed its resume
		// state, so the resume the default names fails, and a PUT it sent
		// may be stored after the cleanup: see what is stored before the
		// release.
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s may have stored data that no record counts, so its budget "+
			"reservation stays, and other gates count it, until %s. Its failure's cleanup removed its resume state, so no "+
			"resume can finish it. %s. Running the same command again stores it afresh\n", termsafe.Line(id), until,
			cost.DeleteWaysText(r, false))
	case hold.Unconfirmed() && hold.Location() != "":
		// #3018: S3 confirmed none of what it sent as stored, as for a run
		// stopped during its first chunk. Round 4: said only of one that
		// records its location, as the release's help names it by.
		way := fmt.Sprintf("Resuming the upload records it, which settles the reservation (`cargoship resume %s`)",
			termsafe.Line(shellArg(id)))
		if !hold.Resumable() {
			way = "It can't be resumed, since its source is gone; running the same command again stores it afresh"
		}
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s may have stored data that no record counts: S3 confirmed none of "+
			"its chunks or files as stored, but it sent writes S3 may hold, so its budget reservation stays, and other gates "+
			"count it, until %s. %s. %s\n", termsafe.Line(id), until, way, cost.DeleteWaysText(r, false))
	case !hold.Resumable():
		// #2880 review, round 3: its source is gone (a migration's
		// extracted files, without --keep-temp), so no resume can finish it.
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s stored data that no record counts, so its budget reservation stays, "+
			"and other gates count it, until %s. It can't be resumed, since its source is gone. %s; running the same command "+
			"again stores it afresh\n", termsafe.Line(id), until, cost.DeleteWaysText(r, false))
	default:
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: upload %s stored data that no record counts, so its budget reservation stays, "+
			"and other gates count it, until %s. Resuming the upload records it and replaces the reservation (`cargoship resume %s`). "+
			"%s\n", termsafe.Line(id), until, termsafe.Line(shellArg(id)), cost.DeleteWaysText(r, false))
	}
}

// warnReleasedApart warns on warn when a release by upload id's id removed
// reservations of it at different locations, or one with none (#3018
// review, round 5): round 4 keeps those side by side, and the ways on of
// each check only where it records the upload is stored, and give its own
// id, which removes it alone. It names each one removed, by id and
// location, and how to see what is still stored of each, which no record
// counts, and now no gate either. A release by a reservation's own id
// removes only those with that id, and isn't warned of.
func warnReleasedApart(warn io.Writer, id string, gone []cost.ReleasedReservation) {
	if len(gone) < 2 || slices.ContainsFunc(gone, func(r cost.ReleasedReservation) bool { return r.ID == id }) {
		return
	}
	at := map[string]bool{}
	for _, r := range gone {
		at[r.Location] = true
	}
	if len(at) < 2 && !at[""] {
		return
	}
	names := make([]string, 0, len(gone))
	var checks []string
	for _, r := range gone {
		where := "with no location"
		if r.Location != "" {
			where = "at " + termsafe.Line(r.Location)
			if check := "`" + cost.CheckUploadCommand(r.Location, id) + "`"; !slices.Contains(checks, check) {
				checks = append(checks, check)
			}
		}
		names = append(names, "reservation "+termsafe.Line(r.ID)+" "+where)
	}
	see := "Run `cargoship delete` with --dry-run at the destination each run was given, as that run's command or its log names it"
	if len(checks) > 0 {
		see = strings.Join(checks, ", ") + " lists what is stored of it where a reservation recorded it; for one with no location, " +
			"run the same at the destination its run was given, as that run's command or its log names it"
	}
	_, _ = fmt.Fprintf(warn, "⚠️  Released %d reservations of upload %s that don't record one location: %s. Each one's ways on "+
		"(`cargoship budget status`) give its own id, which removes it alone, once the checks where it is stored pass; the "+
		"upload's id removes them all. What any of them held that is still stored is now counted by no record and no gate. "+
		"%s, and `cargoship budget release --help` says what to do with what it finds\n", len(gone), termsafe.Line(id),
		strings.Join(names, ", "), see)
}

// nameBudgetHold names hold for uploadID, the upload the pipeline made,
// just before its run starts (BudgetHold.Name, #2880 review), so a resume
// of the upload replaces its reservation, should the run stop with data
// stored. A name that can't be written is warned of on warn: a resume of
// the upload before the reservation expires then counts it as well as its
// own.
func nameBudgetHold(warn io.Writer, hold *cost.BudgetHold, uploadID string) {
	if err := hold.Name(uploadID); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: this upload's reservation doesn't name it (%v); a resume of it before %s counts it as well as its own\n",
			err, hold.Expires().UTC().Format("2006-01-02 15:04 UTC"))
	}
}

// costEndBound is how long a budget hold's last writes, a bounded one's
// (boundBudgetHolds, completedCost.outOfTime), are tried for once its cost
// record ends, should the hold's deadline leave them less (#2989 review,
// round 3): the record's mark on the reservation, and its release or
// leave, which share it. A record that landed near the deadline, or past
// it, had its settle and release cut untried, so the store kept the
// reservation for data the record counts, counted twice for a week; one
// that ran out of its bound had its unrecorded mark cut so too. It is a
// small document's read and write each, well within it, and short beside
// costRecordBound, so a stopped run still ends close to its record. A var,
// so a test can shorten it.
var costEndBound = 10 * time.Second

// boundBudgetHolds bounds holds' final writes once a stop signal cancels
// run, the run's context from signalHandler (#2991): the mark a record, or
// its failure, makes on each, and its release or leave, then end within
// costRecordBound of the signal, as the record does, or within
// costEndBound of the record's end, should it end later (#2989 review,
// round 3): the record's own bound starts as it does. Of any of holds'
// records, the latest (round 4): a create upload's holds of the
// directories the signal kept from starting end after the last record. Each waited for the
// store on its own bound (30 s), so a store that stopped answering held a
// stopped run past the record's bound, and past a supervisor's stop
// timeout. A write cut short leaves the reservation as the store last held
// it, never released, which the warning says (cost.BudgetHold.EndBy). run
// ended without a signal, as the handler's stop ends it, bounds nothing.
// Nil holds are skipped. It returns what undoes it, for a run whose context
// outlives its holds, as a ghostship agent's outlives each cycle's; a
// command's ends as its handler stops, which undoes it.
func boundBudgetHolds(run context.Context, holds ...*cost.BudgetHold) (undo func()) {
	holds = slices.DeleteFunc(slices.Clone(holds), func(h *cost.BudgetHold) bool { return h == nil })
	if run == nil || len(holds) == 0 {
		return func() {}
	}
	stop := context.AfterFunc(run, func() {
		if stopSignalOf(run) == nil {
			return
		}
		by := time.Now().Add(costRecordBound)
		for _, h := range holds {
			endBudgetHoldBy(h, by)
		}
	})
	return func() { stop() }
}

// endBudgetHoldBy bounds hold's final writes by deadline, and by
// costEndBound from its cost record's end, should that be later
// (cost.BudgetHold.EndBy, #2989 review, round 3).
func endBudgetHoldBy(hold *cost.BudgetHold, deadline time.Time) {
	hold.EndBy(deadline, costEndBound)
}

// ranBudgetHold marks hold by what its upload's run, which returned result
// (nil for none), left in S3, as soon as the run returns (#2880 review): it
// is storing once the run stored data (pipeline.Result.StoredData), or sent
// a PUT that S3 never answered as stored (Result.SentUnanswered, #2880
// review, round 6), which it may have stored, unless its failure's cleanup
// deleted every object of it (Result.Cleaned). A run that stopped before it
// sent anything, failed to start, or found nothing to upload, leaves the
// hold as it was: its reservation goes as the command returns, unless the
// upload held data before the run, as a resume's does. When the run's
// failure cleanup removed the upload's local resume state
// (Result.ResumeStateRemoved), the hold is marked so, with location, where
// the upload is stored, s3://bucket/prefix, so the ways on its reservation
// gives are to see what is stored, delete it and release it, not a resume.
// A mark the store didn't take is warned of on warn (#2880 review, round 3):
// the hold is storing all the same, and leaves its reservation as the
// command returns. A run that sent a PUT S3 never answered as stored marks
// the hold so too (BudgetHold.SentUnanswered, round 8): S3 may store it
// after a listing, so a refused run's delete of what a listing found, or
// its record of it, doesn't release the reservation.
//
// #3004: the state's removal is marked first, whatever the run stored and
// its cleanup deleted: a resume that found no partial manifest falls back
// to a fresh run under its upload's id (#1439), whose hold is storing from
// the gate, for the earlier runs' data, so a cleanup that deleted all of
// what that run stored still leaves the reservation. Marked after the
// return on Cleaned, it said to resume an upload with no state, at a
// location to fill in. The mark only sets the hold's fields: one that
// isn't storing is still released as the command returns.
func ranBudgetHold(warn io.Writer, hold *cost.BudgetHold, result *pipeline.Result, location string) {
	if result != nil && result.ResumeStateRemoved {
		hold.ResumeStateRemoved(location)
	}
	if result == nil || !result.StoredData && !result.SentUnanswered || result.Cleaned {
		return
	}
	// #3018: a run that stored nothing S3 confirmed, as one stopped during
	// its first chunk, may have stored data, not stored it.
	mark := hold.Stored
	if !result.StoredData {
		mark = hold.MayHaveStored
	}
	if err := mark(); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: %v\n", err)
	}
	if result.SentUnanswered {
		hold.SentUnanswered() // #2880 review, round 8: a listing then shows not all S3 may hold
	}
}

// unrecordedBudgetHold marks hold, of a run that completed, whose cost
// record (retried) failed, as one whose upload no record counts (#2880
// review, round 3): it is left as the command returns, with `budget
// reconcile --adopt` and `budget release` as the ways on, not a resume,
// which has nothing to do. location is where the upload is stored. A mark
// the store didn't take is warned of on warn.
func unrecordedBudgetHold(warn io.Writer, hold *cost.BudgetHold, location string) {
	if err := hold.Unrecorded(location); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  budget check: %v\n", err)
	}
}

// completedBudgetHold settles hold, of a run that found its upload
// completed once its gate had reserved it (#2880 review, round 5): the
// upload was complete before this run stored anything of it, so nothing is
// left to resume. Its hold is storing, as the stored part of its earlier
// runs, or the reservation one of them left, makes it, and it left a 7-day
// reservation that counted the upload a second time and said to resume it.
// counted is whether a record counts the upload: then the reservation goes.
// Otherwise it is left as a completed upload's that no record counts
// (unrecordedBudgetHold), with `budget reconcile --adopt` and `budget
// release` as the ways on. location is where the upload is stored.
func completedBudgetHold(warn io.Writer, hold *cost.BudgetHold, counted bool, location string) {
	if counted {
		hold.Recorded()
		return
	}
	unrecordedBudgetHold(warn, hold, location)
}

// refuseUnenforceable is err, a budget check's, naming the way through
// when it is a *cost.BudgetUnenforceableError: a cost budget or volume quota
// that can't be enforced. Any other err is returned as it is.
func refuseUnenforceable(err error) error {
	if ue := (*cost.BudgetUnenforceableError)(nil); errors.As(err, &ue) {
		return fmt.Errorf("refusing: %w (pass --ignore-budget to skip the budget check, the cost budget and the volume quota both)", err)
	}
	return err
}

// budgetLoad is one upload the pre-write gate prices: its size, and the data
// objects it stores, 0 when that isn't known (the estimate then assumes
// cost.AssumedObjects, one per 100 MiB). A direct-mode upload stores one
// object per file, so many small files are many objects, each billed at least
// its class's minimum size and each a PUT (#1294).
//
// classes, when set, are the storage classes its objects can land in, in place
// of the gate's one class: --auto-tier picks one per chunk (per file, direct),
// and which isn't known until each is uploaded, so the gate prices the load at
// the dearest (#1443). It priced them all as STANDARD, the --storage-class
// default.
type budgetLoad struct {
	sizeGB  float64
	objects int64
	classes []cargoconfig.StorageClass
	// members are the files a chunked upload archives (#1970), whose tar
	// headers and padding, and the archive's own end blocks and zstd's
	// headers, S3 stores beside their bytes, which the gate prices too
	// (pricedBytes). Zero for a direct upload, which stores each file as
	// it is.
	members pipeline.ArchiveMembers
	// stored is, for a resume, what its interrupted runs stored, which no
	// record counts yet (#2199): the resume's record counts the whole
	// upload, so the gate counts it too, in the volume quota, and in a cost
	// budget's window from since. Gated on what is left alone, the stored
	// part was booked without ever being checked against the budget. nil
	// for any other load.
	stored *budgetLoad
	// since is, for a stored load, when its data was first stored: the
	// upload's first run's start. Zero for data yet to store, or when the
	// state doesn't say, which projects it from now.
	since time.Time
	// uploadID is, for a resume, the upload it resumes (#2880): the gate's
	// reservation replaces any made for it by a run that died or left it.
	// Empty for a new upload, whose id the pipeline makes (nameBudgetHold).
	uploadID string
	// series is, for a ghostship cycle, the writer's cycles of its watch
	// path (cycleSeries): the gate's reservation replaces one a failed
	// cycle of it left, whose change set this cycle uploads again (#2880
	// review). Empty for any other load.
	series string
	// small is, of a direct upload's objects, a file each, those under
	// 128 KB, from the scan's sizes (#2198, smallFiles): the gate bills each
	// at the class's minimum, as S3 does. nil where they aren't known, as
	// for a chunked upload, whose chunks' sizes aren't known before it runs,
	// or a part of a resume's files: it is priced on the average object
	// size, which bills a mix of small and large objects low.
	small *pricingfallback.SmallObjects
	// location is where the upload is stored, s3://bucket/prefix
	// (cost.UploadLocation), which its reservation records from the gate on
	// (#3018), so every message of it names the upload's own URL, a killed
	// run's included. "" for none.
	location string
}

// smallObjects is l.small, of l's objects priced at bytes, where it fits
// them (pricingfallback.SmallObjects.Validate); nil otherwise.
func (l budgetLoad) smallObjects(bytes int64) *pricingfallback.SmallObjects {
	if l.small == nil || l.objects <= 0 || l.small.Validate(l.objects, bytes) != nil {
		return nil
	}
	s := *l.small
	return &s
}

// smallFiles is budgetLoad.small for an upload of files that stores objects
// objects (gateObjects): their sizes' small objects when it stores each file
// as its own object, nil when it packs them into chunks (objects 0).
func smallFiles(objects int64, files []manifest.FileInfo) *pricingfallback.SmallObjects {
	if objects <= 0 {
		return nil
	}
	var s pricingfallback.SmallObjects
	for _, f := range files {
		s.Add(f.Size)
	}
	return &s
}

// pricedBytes is the size the gate prices l's storage on: its raw bytes,
// sizeGB, and the allowance for its archive's own overhead
// (ArchiveMembers.Allowance, #1970), so the gate errs high. It gives no
// credit for compression, which isn't known until the upload runs. The
// volume quota counts sizeGB.
func (l budgetLoad) pricedBytes() int64 {
	raw := l.volumeBytes()
	return raw + l.members.Allowance(raw)
}

// volumeBytes is l's size as a volume quota counts it, and records it: its
// files' size before compression, with no archive allowance (#2947).
func (l budgetLoad) volumeBytes() int64 {
	return int64(math.Round(l.sizeGB * (1 << 30)))
}

// resumedLoad is load, the gate's load of the whole source of an upload a
// run resumes (upload --resume, create upload --resume), as the resume's
// record books it (#2199): what the upload's interrupted runs stored, its
// state's CompletedBytes in CompletedFiles files, priced from when the first
// run started (budgetLoad.stored), and the rest from now. The volume quota
// counts the whole, as before. Gated from now alone, the storage of what was
// stored, from the first run to the resume, was booked without ever being
// checked. Each part's archive allowance counts each of its files at the
// most (ArchiveMembers.Summed unset), which errs high. With no state, or one
// that records nothing stored or no start, it is load.
func resumedLoad(load budgetLoad, state *resume.UploadState) budgetLoad {
	if state != nil && load.uploadID == "" {
		load.uploadID = state.UploadID // #2880
	}
	if state == nil || state.StartTime.IsZero() || state.CompletedBytes <= 0 || load.stored != nil {
		return load
	}
	// No more than the whole: a part of n of whole, and the rest. (The
	// package's tests declare a min of ints.)
	part := func(n, whole int64) (int64, int64) {
		n = max(n, 0)
		if n > whole {
			n = whole
		}
		return n, whole - n
	}
	done, rest := part(state.CompletedBytes, int64(math.Round(load.sizeGB*(1<<30))))
	// Each part is built, not copied from load, so a figure of the whole
	// isn't given to both.
	stored := budgetLoad{sizeGB: float64(done) / (1 << 30), classes: load.classes}
	left := budgetLoad{sizeGB: float64(rest) / (1 << 30), classes: load.classes}
	if load.objects > 0 { // a direct upload: one object a file
		stored.objects, left.objects = part(state.CompletedFiles, load.objects)
	}
	if m := load.members; m.Files > 0 {
		each := pipeline.ArchiveMembers{LongestName: m.LongestName, FrameSize: m.FrameSize}
		stored.members, left.members = each, each
		stored.members.Files, left.members.Files = part(state.CompletedFiles, m.Files)
	}
	stored.since = state.StartTime
	left.stored = &stored
	left.uploadID, left.location = load.uploadID, load.location
	return left
}

// gateMembers is the ArchiveMembers the gate prices an upload of files, a
// scan of root, with: none when the upload stores each file as its own
// object (objects, gateObjects's count, is set for a direct upload), else
// ArchiveMembersOf, at the frame size cfg, the upload's pipeline config,
// cuts its chunks into (#2097 review, L2).
func gateMembers(objects int64, cfg *pipeline.PipelineConfig, root string, files []manifest.FileInfo) pipeline.ArchiveMembers {
	if objects > 0 {
		return pipeline.ArchiveMembers{}
	}
	m := pipeline.ArchiveMembersOf(root, files)
	if cfg != nil && m.Files > 0 {
		m.FrameSize = cfg.FrameSize
	}
	return m
}

// storageClasses is the classes l is priced at: l.classes, else sc.
func (l budgetLoad) storageClasses(sc cargoconfig.StorageClass) []cargoconfig.StorageClass {
	if len(l.classes) > 0 {
		return l.classes
	}
	return []cargoconfig.StorageClass{sc}
}

// autoTierClasses is the classes an upload with sel, its --auto-tier selector,
// can store objects in (sel.ReachableClasses), for budgetLoad.classes; nil
// without --auto-tier.
func autoTierClasses(sel *pipeline.StorageTierSelector) []cargoconfig.StorageClass {
	if sel == nil || !sel.Enabled {
		return nil
	}
	var classes []cargoconfig.StorageClass
	for _, c := range sel.ReachableClasses() {
		classes = append(classes, cargoconfig.StorageClass(c))
	}
	return classes
}

// gateObjects is the object count the gate prices an upload of rootPath with
// cfg at (#1294): files, the number of files it stores, when the pipeline will
// store each as its own object (direct mode), else 0, the 100 MB-per-object
// estimate for chunks. It asks the pipeline's own choice, which walks rootPath.
func gateObjects(ctx context.Context, cfg *pipeline.PipelineConfig, rootPath string, files int) int64 {
	if direct, err := pipeline.PlanDirectUpload(ctx, cfg, rootPath); err == nil && direct {
		return int64(files)
	}
	return 0
}

// gateScanError refuses action when the scan that sizes source for the gate
// failed with err (#1682). upload and create upload dropped that error and
// priced the source at 0 bytes, so it passed every cap. Only the pipeline's
// own scan, which fails on the same paths, kept such a source from being
// uploaded unpriced.
func gateScanError(action, source string, err error) error {
	return fmt.Errorf("refusing to %s: the budget check can't size %s, so it can't price the %s: %w "+
		"(pass --ignore-budget to %s without the budget check)", action, source, action, err, action)
}
