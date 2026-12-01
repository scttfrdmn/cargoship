package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// budgetStoreEnv names the budget store every command without a --store flag
// uses. It overrides the config file's budget_store_location.
const budgetStoreEnv = "CARGOSHIP_BUDGET_STORE"

// budgetStoreConfigKey is the config-file key naming the budget store (#1330).
const budgetStoreConfigKey = "cost_control.budget_store_location"

// budgetStore is a resolved budget store: its spec ("" is the default local
// file) and where that spec came from, for messages.
type budgetStore struct {
	spec   string
	source string
}

// gateBudgetStore resolves the budget store that the budget-checked commands
// (upload, create upload, migrate, sync, resume, ghostship run) enforce from,
// and that alerts and the budget commands use without --store (#1330):
// CARGOSHIP_BUDGET_STORE, else the config file's
// cost_control.budget_store_location, else the default local file.
//
// The gates used to read only the env var or the default, so a budget set with
// `budget --store X` was enforced nowhere unless the env var named X too. An
// invalid location is a usage error naming where it was set.
func gateBudgetStore() (budgetStore, error) {
	if spec := os.Getenv(budgetStoreEnv); spec != "" {
		if err := cost.ValidateStoreSpec(spec); err != nil {
			return budgetStore{}, fmt.Errorf("%w: %s: %w", ErrUsage, budgetStoreEnv, err)
		}
		return budgetStore{spec: spec, source: budgetStoreEnv}, nil
	}
	s := userSettings()
	if s.BudgetStore == "" {
		return budgetStore{source: "the default store"}, nil
	}
	source := budgetStoreConfigKey + " in " + s.Path
	spec, err := configStoreSpec(s.BudgetStore)
	if err != nil {
		return budgetStore{}, fmt.Errorf("%w: %s: %w", ErrUsage, source, err)
	}
	return budgetStore{spec: spec, source: source}, nil
}

// configStoreSpec checks a config file's budget store location: s3://bucket/prefix,
// an absolute path, or a path under the home directory written ~/path. A
// relative path is refused: the commands that read it run in any directory, so
// it would name a different file in each.
func configStoreSpec(v string) (string, error) {
	if err := cost.ValidateStoreSpec(v); err != nil {
		return "", err
	}
	if strings.HasPrefix(v, "s3://") || filepath.IsAbs(v) {
		return v, nil
	}
	if rest, ok := strings.CutPrefix(filepath.ToSlash(v), "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", v, err)
		}
		return filepath.Join(home, filepath.FromSlash(rest)), nil
	}
	return "", fmt.Errorf("%q is a relative path; use an absolute path, ~/path or s3://bucket/prefix", v)
}

// budgetStoreSpec returns the store a budget command uses: its --store value
// when given, else the store the gates use.
func budgetStoreSpec(store string) (string, error) {
	if store != "" {
		// #1317: --store is a local file or an S3 store; any other value (gs://,
		// S3://, an s3:// with no bucket) is the caller's mistake.
		if err := cost.ValidateStoreSpec(store); err != nil {
			return "", fmt.Errorf("%w: --store: %w", ErrUsage, err)
		}
		return store, nil
	}
	gate, err := gateBudgetStore()
	return gate.spec, err
}

// budgetStoreExists reports whether there is a budget store to enforce from or
// record into. A store location that can't be resolved counts, so it is
// refused or reported rather than taken as "no budgets".
func budgetStoreExists() bool {
	gate, err := gateBudgetStore()
	return err != nil || cost.StoreExists(gate.spec)
}

// noteGateStore tells w when the budget store a budget command used (its
// --store value) isn't the one the budget-checked commands enforce from
// (#1330), so a budget isn't set where nothing checks it without a word. It
// says nothing without --store, or when both name the same store.
func noteGateStore(w io.Writer, store string) {
	if store == "" {
		return
	}
	gate, err := gateBudgetStore()
	if err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  upload, sync and the other budget-checked commands can't resolve their budget store, "+
			"so they don't enforce budgets from --store %s: %v\n", store, err)
		return
	}
	if cost.SameStore(store, gate.spec) {
		return
	}
	where, err := cost.StoreLocation(gate.spec)
	if err != nil {
		where = gate.spec
	}
	_, _ = fmt.Fprintf(w, "⚠️  --store %s is not the budget store upload, create upload, migrate, sync, resume and "+
		"ghostship run enforce from: they use %s (%s).\n", store, where, gate.source)
	want, err := cost.StoreLocation(store)
	if err != nil {
		want = store
	}
	if gate.source == budgetStoreEnv {
		_, _ = fmt.Fprintf(w, "   To enforce budgets from it, set %s=%s (it overrides %s).\n", budgetStoreEnv, want, budgetStoreConfigKey)
		return
	}
	file := userSettings().Path
	if file == "" {
		file = "~/.cargoship.yaml"
	}
	_, _ = fmt.Fprintf(w, "   To enforce budgets from it, set %s: %s in %s, or %s=%s.\n", budgetStoreConfigKey, want, file, budgetStoreEnv, want)
}
