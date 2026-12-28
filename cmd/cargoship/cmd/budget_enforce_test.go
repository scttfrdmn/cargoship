package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// enforceAndRelease is enforceBudgetCaps, releasing the reservation it makes
// (#2880) as a command does once its upload is done: the tests that call it
// are about the gate's verdict on one upload at a time.
func enforceAndRelease(ctx context.Context, warn io.Writer, mgr *cost.Manager, projectID string, sc cargoconfig.StorageClass, region string,
	loads ...budgetLoad) error {
	hold, err := enforceBudgetCaps(ctx, warn, mgr, projectID, sc, region, loads...)
	if rerr := hold.Release(); rerr != nil && err == nil {
		err = rerr
	}
	return err
}

func TestEnforceBudgetCaps(t *testing.T) {
	// Isolate the local budget store so SetProjectBudget doesn't touch the real one.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	dc := cargoconfig.DefaultAWSConfig()
	// #731: DefaultAWSConfig enables the live AWS Pricing API, so this test — which is
	// about budget ENFORCEMENT, not pricing — made a real outbound GetProducts call on
	// every run of the "short, credential-free" lane. It failed with
	// MissingAuthenticationTokenException, fell back to the static table, and passed, so
	// the only visible symptom was a warning nobody read.
	//
	// Disabling it is not merely test hygiene: the static fallback IS the production path
	// for every fleet writer, whose write-only IAM policy deliberately excludes
	// pricing:GetProducts. Exercising the fallback is exercising what actually ships.
	dc.CostControl.Pricing.UseAWSPricingAPI = false
	mgr, err := cost.NewManager(&dc.CostControl, aws.Config{}, slog.Default())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx := context.Background()

	// nil manager and an unconfigured project are both no-ops.
	if err := enforceAndRelease(ctx, io.Discard, nil, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1.0}); err != nil {
		t.Fatalf("nil mgr should pass: %v", err)
	}
	if err := enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1.0}); err != nil {
		t.Fatalf("no configured cap should pass: %v", err)
	}

	// A tiny volume quota must refuse a 1 GB cycle with the typed error, before write.
	if err := mgr.SetProjectBudget("p", 1e6, 0.001, 0.8, 0.8); err != nil {
		t.Fatalf("SetProjectBudget: %v", err)
	}
	err = enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1.0})
	var volErr *cost.VolumeQuotaExceededError
	if !errors.As(err, &volErr) {
		t.Fatalf("1 GB over a 0.001 GB quota should return *VolumeQuotaExceededError, got: %v", err)
	}

	// Within the quota → allowed (the $ estimate path fails open offline).
	if err := enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 0.0001}); err != nil {
		t.Fatalf("within quota should pass: %v", err)
	}
}

// TestEnforceBudgetCaps_NoBudgetNeverRefuses (#988): with no budget configured,
// the pre-write gate upload and ghostship run call must allow any size. The
// CLI's default config used to carry a hidden $1000/month cap.
func TestEnforceBudgetCaps_NoBudgetNeverRefuses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("CARGOSHIP_BUDGET_STORE", "")

	dc := cargoconfig.DefaultAWSConfig()
	dc.CostControl.Pricing.UseAWSPricingAPI = false // offline; see #731 above
	mgr, err := cost.NewManager(&dc.CostControl, aws.Config{}, slog.Default())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// 100 TB at STANDARD is well over $1000.
	if err := enforceAndRelease(context.Background(), io.Discard, mgr, "nobudget", "STANDARD", "us-east-1", budgetLoad{sizeGB: 100_000}); err != nil {
		t.Fatalf("no budget configured must never refuse an upload, got: %v", err)
	}
}

// TestLoadBudgetGate (#1078): the gate refuses when a budget store exists but
// can't be loaded, and is off (with a warning) only when there is no store.
func TestLoadBudgetGate(t *testing.T) {
	ctx := context.Background()

	t.Run("corrupt store refuses", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "budgets.json")
		if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CARGOSHIP_BUDGET_STORE", p)
		mgr, err := loadBudgetGate(ctx, io.Discard, "upload")
		if !errors.Is(err, cost.ErrBudgetStoreCorrupt) || mgr != nil {
			t.Fatalf("got (%v, %v), want a nil manager and an ErrBudgetStoreCorrupt error", mgr, err)
		}
		for _, want := range []string{"refusing to upload", "--ignore-budget", p} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})

	t.Run("no store yet loads an empty manager", func(t *testing.T) {
		t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
		mgr, err := loadBudgetGate(ctx, io.Discard, "upload")
		if err != nil || mgr == nil {
			t.Fatalf("got (%v, %v), want a manager", mgr, err)
		}
	})

	t.Run("a load error with no store only warns", func(t *testing.T) {
		t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
		empty := filepath.Join(t.TempDir(), "aws-config")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AWS_CONFIG_FILE", empty)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
		t.Setenv("AWS_PROFILE", "cargoship-test-no-such-profile")
		var warn bytes.Buffer
		mgr, err := loadBudgetGate(ctx, &warn, "run")
		if err != nil || mgr != nil {
			t.Fatalf("got (%v, %v), want no manager and no error", mgr, err)
		}
		if !strings.Contains(warn.String(), "budget check skipped") {
			t.Errorf("want a warning, got %q", warn.String())
		}
	})

	t.Run("a load error with a store refuses", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "budgets.json")
		if err := os.WriteFile(p, []byte(`{"version":1,"project_budgets":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CARGOSHIP_BUDGET_STORE", p)
		empty := filepath.Join(t.TempDir(), "aws-config")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AWS_CONFIG_FILE", empty)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
		t.Setenv("AWS_PROFILE", "cargoship-test-no-such-profile")
		mgr, err := loadBudgetGate(ctx, io.Discard, "run")
		if err == nil || mgr != nil {
			t.Fatalf("got (%v, %v), want a refusal", mgr, err)
		}
		if !strings.Contains(err.Error(), "refusing to run") {
			t.Errorf("error %q does not say what it refused", err)
		}
	})
}
