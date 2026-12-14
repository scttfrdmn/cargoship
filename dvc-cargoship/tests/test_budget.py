"""Tests for dvc_cargoship.budget — DVCBudgetExceededError, DVCBudgetChecker."""

from __future__ import annotations

import warnings
from unittest.mock import MagicMock

import pytest

from dvc_cargoship.budget import BudgetWindowWarning, DVCBudgetChecker, DVCBudgetExceededError


# ---------------------------------------------------------------------------
# DVCBudgetExceededError
# ---------------------------------------------------------------------------


class TestDVCBudgetExceededError:
    def test_message_includes_project_id(self):
        err = DVCBudgetExceededError("my-proj", 100.0, 95.0)
        assert "my-proj" in str(err)

    def test_message_includes_max_and_current(self):
        err = DVCBudgetExceededError("p", 100.0, 95.0)
        assert "100.00" in str(err)
        assert "95.00" in str(err)

    def test_estimated_cost_included_when_nonzero(self):
        err = DVCBudgetExceededError("p", 100.0, 90.0, estimated_cost=0.05)
        assert "0.0500" in str(err)

    def test_estimated_cost_omitted_when_zero(self):
        err = DVCBudgetExceededError("p", 100.0, 90.0, estimated_cost=0.0)
        assert "estimated" not in str(err)

    def test_attributes_set(self):
        err = DVCBudgetExceededError("myp", 50.0, 40.0, 5.0, "push")
        assert err.project_id == "myp"
        assert err.max_budget == 50.0
        assert err.current_spend == 40.0
        assert err.estimated_cost == 5.0
        assert err.operation == "push"

    def test_is_exception(self):
        assert issubclass(DVCBudgetExceededError, Exception)


# ---------------------------------------------------------------------------
# DVCBudgetChecker — helpers
# ---------------------------------------------------------------------------


def _make_cli(status: dict | None = None, estimate: dict | None = None) -> MagicMock:
    """Return a mock CLI with configurable budget_status and cost_estimate."""
    cli = MagicMock()
    cli.budget_status.return_value = status or {}
    cli.cost_estimate.return_value = estimate or {}
    return cli


# A status with no window, as a cargoship before v0.52.0 gives: the fallback
# to the cumulative figures, whose warning TestNoWindowFigure pins.
_LEGACY = pytest.mark.filterwarnings("ignore::dvc_cargoship.budget.BudgetWindowWarning")


# ---------------------------------------------------------------------------
# get_status
# ---------------------------------------------------------------------------


class TestGetStatus:
    def test_delegates_to_cli_budget_status(self):
        cli = _make_cli({"max_budget": 100.0})
        checker = DVCBudgetChecker(cli, project_id="dvc_cache")
        result = checker.get_status()
        cli.budget_status.assert_called_once_with("dvc_cache")
        assert result == {"max_budget": 100.0}

    def test_returns_empty_when_cli_returns_empty(self):
        cli = _make_cli({})
        checker = DVCBudgetChecker(cli)
        assert checker.get_status() == {}


# ---------------------------------------------------------------------------
# is_over_budget
# ---------------------------------------------------------------------------


@_LEGACY
class TestIsOverBudget:
    def test_true_when_over_budget_flag_set(self):
        cli = _make_cli({"over_budget": True})
        assert DVCBudgetChecker(cli).is_over_budget() is True

    def test_true_when_over_volume_flag_set(self):
        cli = _make_cli({"over_volume": True})
        assert DVCBudgetChecker(cli).is_over_budget() is True

    def test_false_when_neither_flag_set(self):
        cli = _make_cli({"max_budget": 100.0, "current_spend": 50.0})
        assert DVCBudgetChecker(cli).is_over_budget() is False

    def test_false_when_status_empty(self):
        cli = _make_cli({})
        assert DVCBudgetChecker(cli).is_over_budget() is False


# ---------------------------------------------------------------------------
# check_upload — passes (no raise)
# ---------------------------------------------------------------------------


@_LEGACY
class TestCheckUploadPasses:
    def test_no_raise_when_no_budget_configured(self):
        cli = _make_cli({})
        DVCBudgetChecker(cli).check_upload(size_bytes=1_000_000)
        # Should not raise

    def test_no_raise_when_max_budget_zero(self):
        cli = _make_cli({"max_budget": 0, "current_spend": 0})
        DVCBudgetChecker(cli).check_upload(size_bytes=1_000_000)

    def test_no_raise_when_under_budget_and_small_upload(self):
        cli = _make_cli(
            {"max_budget": 100.0, "current_spend": 50.0},
            {"total_cost": 0.01},
        )
        DVCBudgetChecker(cli).check_upload(size_bytes=1_000_000)

    def test_no_raise_when_size_bytes_zero_skips_estimate(self):
        # size_bytes=0 means we don't call cost_estimate at all
        cli = _make_cli({"max_budget": 100.0, "current_spend": 99.99})
        DVCBudgetChecker(cli).check_upload(size_bytes=0)
        cli.cost_estimate.assert_not_called()

    def test_no_raise_when_estimate_is_zero(self):
        # cost_estimate returns empty dict — treat as zero cost
        cli = _make_cli(
            {"max_budget": 100.0, "current_spend": 99.99},
            {},
        )
        DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)

    def test_no_raise_when_estimate_would_not_exceed(self):
        cli = _make_cli(
            {"max_budget": 100.0, "current_spend": 50.0},
            {"total_cost": 10.0},  # 50 + 10 = 60 < 100
        )
        DVCBudgetChecker(cli).check_upload(size_bytes=10_000_000)


# ---------------------------------------------------------------------------
# check_upload — raises
# ---------------------------------------------------------------------------


@_LEGACY
class TestCheckUploadRaises:
    def test_raises_when_over_budget(self):
        cli = _make_cli({"over_budget": True, "max_budget": 100.0, "current_spend": 105.0})
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload(size_bytes=0, operation="push")
        assert exc_info.value.project_id == "dvc_cache"
        assert exc_info.value.operation == "push"

    def test_raises_when_estimated_cost_would_exceed(self):
        cli = _make_cli(
            {"max_budget": 100.0, "current_spend": 95.0},
            {"total_cost": 10.0},  # 95 + 10 = 105 > 100
        )
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)
        err = exc_info.value
        assert err.estimated_cost == 10.0
        assert err.current_spend == 95.0

    def test_raises_with_custom_operation(self):
        cli = _make_cli({"over_budget": True, "max_budget": 50.0, "current_spend": 55.0})
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli, project_id="my_dvc").check_upload(operation="pull")
        assert exc_info.value.operation == "pull"
        assert exc_info.value.project_id == "my_dvc"

    def test_error_message_has_remaining(self):
        cli = _make_cli({"over_budget": True, "max_budget": 100.0, "current_spend": 110.0})
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload()
        # remaining = max(0, 100 - 110) = 0
        assert "remaining=$0.00" in str(exc_info.value)


# ---------------------------------------------------------------------------
# Interaction with CargoShipCLI methods
# ---------------------------------------------------------------------------


@_LEGACY
class TestCLIInteraction:
    def test_cost_estimate_called_with_correct_size(self):
        cli = _make_cli(
            {"max_budget": 100.0, "current_spend": 50.0},
            {},
        )
        DVCBudgetChecker(cli).check_upload(size_bytes=12_345_678)
        cli.cost_estimate.assert_called_once_with(12_345_678)

    def test_budget_status_uses_project_id(self):
        cli = _make_cli({})
        DVCBudgetChecker(cli, project_id="research_data").check_upload()
        cli.budget_status.assert_called_once_with("research_data")

    def test_cost_estimate_not_called_when_no_budget(self):
        cli = _make_cli({})
        DVCBudgetChecker(cli).check_upload(size_bytes=1_000_000)
        cli.cost_estimate.assert_not_called()


# ---------------------------------------------------------------------------
# The budget's window (#2237)
# ---------------------------------------------------------------------------

_MONTH = {
    "type": "monthly",
    "start": "2026-12-01",
    "end": "2026-12-31",
    "end_inclusive": True,
    "timezone": "UTC",
    "enforced": True,
}


def _windowed(max_budget: float, current_spend: float, accrued: float, **extra) -> dict:
    """A ``budget status --json`` of a v0.52.0+ cargoship: the cumulative
    figures, and what accrued in the budget's monthly window."""
    status = {
        "max_budget": max_budget,
        "current_spend": current_spend,
        "over_budget": current_spend > max_budget,
        "window": dict(_MONTH),
        "window_accrued": {"list_cost": accrued * 1.25, "net_cost": accrued, "savings": accrued * 0.25},
    }
    status.update(extra)
    return status


class TestWindowedBudget:
    """The cost budget is judged on its window, as CargoShip's gate judges it:
    ``window_accrued.net_cost``, not the cumulative ``current_spend`` and
    ``over_budget``. The plugin refused a push CargoShip's gate allowed."""

    def test_cumulative_spend_over_a_window_under_passes(self):
        cli = _make_cli(_windowed(100.0, 250.0, 10.0), {"total_cost": 5.0})
        DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)

    def test_estimate_is_added_to_the_window_not_the_cumulative_spend(self):
        cli = _make_cli(_windowed(100.0, 95.0, 10.0), {"total_cost": 10.0})
        DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)

    def test_estimate_that_tips_the_window_over_raises(self):
        cli = _make_cli(_windowed(100.0, 40.0, 95.0), {"total_cost": 10.0})
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)
        assert exc_info.value.current_spend == 95.0
        assert exc_info.value.estimated_cost == 10.0
        assert "spent=$95.00 in the monthly window 2026-12-01 to 2026-12-31" in str(exc_info.value)

    def test_window_over_raises_before_any_estimate(self):
        cli = _make_cli(_windowed(100.0, 40.0, 105.0))
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)
        assert exc_info.value.current_spend == 105.0
        assert exc_info.value.estimated_cost == 0.0
        cli.cost_estimate.assert_not_called()

    def test_net_cost_is_judged_not_list_cost(self):
        # list 112.5 is over, net 90 isn't: the gate enforces net (#1391)
        cli = _make_cli(_windowed(100.0, 0.0, 90.0), {"total_cost": 5.0})
        DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)

    def test_is_over_budget_on_the_window(self):
        assert DVCBudgetChecker(_make_cli(_windowed(100.0, 250.0, 10.0))).is_over_budget() is False
        assert DVCBudgetChecker(_make_cli(_windowed(100.0, 40.0, 105.0))).is_over_budget() is True

    def test_is_over_budget_on_the_volume_quota_too(self):
        cli = _make_cli(_windowed(100.0, 0.0, 0.0, over_volume=True))
        assert DVCBudgetChecker(cli).is_over_budget() is True

    def test_lifetime_window(self):
        status = _windowed(100.0, 0.0, 105.0)
        status["window"] = {"type": "lifetime", "start": "2026-03-04", "end_inclusive": False,
                            "timezone": "UTC", "enforced": True}
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(_make_cli(status)).check_upload()
        assert "spent=$105.00 in the lifetime window since 2026-03-04" in str(exc_info.value)

    def test_no_warning_with_the_window(self):
        with warnings.catch_warnings():
            warnings.simplefilter("error")
            DVCBudgetChecker(_make_cli(_windowed(100.0, 250.0, 10.0), {"total_cost": 5.0})).check_upload(5)
            DVCBudgetChecker(_make_cli(_windowed(100.0, 250.0, 10.0))).is_over_budget()

    def test_error_names_the_window(self):
        cli = _make_cli(_windowed(100.0, 40.0, 105.0))
        with pytest.raises(DVCBudgetExceededError) as exc_info:
            DVCBudgetChecker(cli).check_upload()
        assert exc_info.value.window == "monthly window 2026-12-01 to 2026-12-31"


class TestNoWindowFigure:
    """Without ``window_accrued`` the checker warns, loudly, and judges the
    cumulative figures, as it did before #2237."""

    def test_a_cargoship_before_windows(self):
        cli = _make_cli({"max_budget": 100.0, "current_spend": 95.0, "over_budget": False}, {"total_cost": 10.0})
        with pytest.warns(BudgetWindowWarning, match="no budget window, as a cargoship before v0.52.0"):
            with pytest.raises(DVCBudgetExceededError) as exc_info:
                DVCBudgetChecker(cli).check_upload(size_bytes=5_000_000)
        assert exc_info.value.current_spend == 95.0
        assert exc_info.value.window == ""
        assert " in the " not in str(exc_info.value)

    def test_a_ledger_that_cant_be_used(self):
        status = {"max_budget": 100.0, "current_spend": 250.0, "over_budget": True,
                  "window": dict(_MONTH, unavailable="accrual ledger: access denied")}
        with pytest.warns(BudgetWindowWarning, match=r"the accrual ledger can't be used \(accrual ledger: access denied\)"):
            with pytest.raises(DVCBudgetExceededError) as exc_info:
                DVCBudgetChecker(_make_cli(status)).check_upload()
        assert exc_info.value.current_spend == 250.0

    def test_a_window_with_no_accrued_figure(self):
        status = {"max_budget": 100.0, "current_spend": 50.0, "window": dict(_MONTH)}
        with pytest.warns(BudgetWindowWarning, match="gives no window_accrued"):
            assert DVCBudgetChecker(_make_cli(status)).is_over_budget() is False

    def test_an_accrued_figure_with_no_net_cost(self):
        status = {"max_budget": 100.0, "current_spend": 50.0, "over_budget": False, "window": dict(_MONTH),
                  "window_accrued": {"list_cost": 500.0}}
        with pytest.warns(BudgetWindowWarning, match="no numeric net_cost"):
            DVCBudgetChecker(_make_cli(status)).check_upload()

    def test_no_budget_warns_nothing(self):
        with warnings.catch_warnings():
            warnings.simplefilter("error")
            DVCBudgetChecker(_make_cli({})).check_upload(size_bytes=5)
            assert DVCBudgetChecker(_make_cli({})).is_over_budget() is False

    def test_a_volume_only_budget_warns_nothing(self):
        # No cost budget, so no cost figure is judged, and none is missed.
        status = {"max_budget": 0, "current_spend": 0, "over_budget": False, "max_volume_gb": 500,
                  "current_volume_gb": 10, "over_volume": False}
        with warnings.catch_warnings():
            warnings.simplefilter("error")
            DVCBudgetChecker(_make_cli(status)).check_upload(size_bytes=5)
            assert DVCBudgetChecker(_make_cli(status)).is_over_budget() is False
