package keep

import "slices"

// Kind is what the loss of a record of local state costs (#3170 review,
// round 4, rule B), which decides what a write over it, or a removal of
// it, keeps (Record).
type Kind int

const (
	// KindState is a record that holds what the store doesn't: an upload's
	// progress, a retrieval paid for, a version sent and unconfirmed. One a
	// read refuses, for any reason, is kept as it is, and the command
	// refuses before it stores anything (rule D).
	KindState Kind = iota + 1
	// KindCache is a record whose loss costs only time and bytes, never a
	// version or progress the store doesn't hold. One a later release
	// wrote, and one that can't be read, is kept; this release's own older
	// form of one (an older schema or view state, or one with this
	// release's floor mark that lacks a key), and a damaged one, is
	// replaced by a sound replacement, and the replacement is said (rule
	// C). One a release before v0.58.0 wrote (floor.ErrBelow) is Older by
	// class, but the format floor refuses it (#3166, CS-13(b)): it is kept
	// as it is, as a record of KindState is, and never replaced or removed
	// on that account.
	KindCache
)

// String names k as the table does.
func (k Kind) String() string {
	switch k {
	case KindState:
		return "state"
	case KindCache:
		return "cache"
	}
	return "unlisted"
}

// Name names a record of local state in the table of kinds (Kinds). Every
// Record is built with one (the guard).
type Name string

// The records of local state, by name.
const (
	// ResumeState is a local resume state (pkg/resume).
	ResumeState Name = "resume state"
	// ParentSnapshot is the parent snapshot beside it (pkg/resume).
	ParentSnapshot Name = "parent snapshot"
	// RestoreJob is a restore job (pkg/restore).
	RestoreJob Name = "restore job"
	// PendingVersion is a manifest cache's pending version (pkg/manifestcache).
	PendingVersion Name = "pending version"
	// CacheEntry is a manifest cache entry (pkg/manifestcache).
	CacheEntry Name = "manifest cache entry"
	// LastScan is a manifest cache's last scan (pkg/manifestcache).
	LastScan Name = "last scan"
	// Rewrites is a manifest cache's record of the versions a writer found
	// rewritten (pkg/manifestcache).
	Rewrites Name = "rewrites record"
)

// kind is a record's row in the table of kinds: its kind, and why.
type kind struct {
	kind Kind
	why  string
}

// kinds is the one table of the kind of each record of local state, with
// why (rule B). A record of KindCache is one whose loss costs only time and
// bytes, never a version or progress the store doesn't hold.
var kinds = map[Name]kind{
	ResumeState: {KindState, "it holds an upload's progress, which the store holds only part of: the chunks a " +
		"resume skips, and the settings it must continue the upload with. Lost, the upload starts again, and the " +
		"objects its first run stored stay billed"},
	RestoreJob: {KindState, "it tracks a Glacier retrieval that was requested, and billed, and where its files go. " +
		"Lost, the retrieval is requested, and paid for, again"},
	PendingVersion: {KindState, "it is a version a cycle sent and couldn't confirm stored, with its manifest. Lost, " +
		"a stored one isn't built on, and the next version stores its changes a second time, or the watch path " +
		"gets a second dataset"},
	CacheEntry: {KindCache, "it is this writer's copy of a manifest the store holds, with the store's stamp of " +
		"it. Lost, a cycle reads the store again, or a write-only writer uploads a full version in a new dataset " +
		"once, whose entry the next cycle continues"},
	LastScan: {KindCache, "it is the count of files a writer's cycles found. Lost, the next full version is " +
		"checked against the dataset, and the next scan records the count again"},
	Rewrites: {KindCache, "it names versions a writer found rewritten, which only a version built on them needs. " +
		"Lost, the cycle uploads a full version, which builds on none"},
	ParentSnapshot: {KindCache, "it is a listing of the version an upload builds on as it was when the upload " +
		"started. Lost, a resume lists the version again, takes its snapshot anew, and says that a rewrite " +
		"before then isn't seen"},
}

// Kind returns n's kind by the table, and 0, which keeps as KindState
// does, for a name the table doesn't list.
func (n Name) Kind() Kind { return kinds[n].kind }

// Why returns why n is of its kind, or "" for a name the table doesn't
// list.
func (n Name) Why() string { return kinds[n].why }

// Names returns every name the table lists, sorted.
func Names() []Name {
	names := make([]Name, 0, len(kinds))
	for n := range kinds {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}
