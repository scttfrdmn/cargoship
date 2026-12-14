"""Budget checking for DVC operations.

Before each DVC push/pull the :class:`DVCBudgetChecker` queries the
CargoShip cost manager via ``cargoship budget status <project_id> --json``
and raises :class:`DVCBudgetExceededError` when the project has already
exceeded its budget or when the pending upload would tip it over.

A cost budget is judged on its window, as CargoShip's own gate judges it:
what accrued in the window so far (``window_accrued.net_cost``), not the
project's cumulative ``current_spend`` (#2237).

Usage::

    from dvc_cargoship.budget import DVCBudgetChecker

    checker = DVCBudgetChecker(cli, project_id="dvc_cache")
    checker.check_upload(size_bytes=50_000_000, operation="push")
"""

from __future__ import annotations

import warnings
from typing import TYPE_CHECKING, Any, Dict, Optional, Tuple

if TYPE_CHECKING:
    from .cli import CargoShipCLI


class BudgetWindowWarning(UserWarning):
    """Warned when ``budget status`` gives no figure for the budget's window.

    The checker then judges the cost budget on the project's cumulative
    ``current_spend``, as it did before #2237. On a monthly, quarterly or
    yearly budget that can refuse a push CargoShip's own gate would allow.
    """


class DVCBudgetExceededError(Exception):
    """Raised when a DVC operation would exceed the configured budget.

    Attributes
    ----------
    project_id:
        The project whose budget was exceeded.
    max_budget:
        The configured maximum budget in USD.
    current_spend:
        Amount already spent in USD: what accrued in the budget's window so
        far (``window_accrued.net_cost``), or, when ``budget status`` gives
        no such figure, the project's cumulative recorded spend.
    estimated_cost:
        Estimated cost of the pending operation in USD (0 when unknown).
    operation:
        Human-readable operation name (e.g. ``"push"`` or ``"pull"``).
    window:
        The budget window *current_spend* is of (e.g.
        ``"monthly window 2026-12-01 to 2026-12-31"``), or ``""`` when it
        is the cumulative recorded spend.
    """

    def __init__(
        self,
        project_id: str,
        max_budget: float,
        current_spend: float,
        estimated_cost: float = 0.0,
        operation: str = "push",
        window: str = "",
    ) -> None:
        self.project_id = project_id
        self.max_budget = max_budget
        self.current_spend = current_spend
        self.estimated_cost = estimated_cost
        self.operation = operation
        self.window = window

        remaining = max(0.0, max_budget - current_spend)
        spent = f"spent=${current_spend:.2f}"
        if window:
            spent += f" in the {window}"
        msg = (
            f"DVC budget exceeded for project {project_id!r} "
            f"(operation: {operation}): "
            f"max=${max_budget:.2f}, {spent}, "
            f"remaining=${remaining:.2f}"
        )
        if estimated_cost:
            msg += f", estimated=${estimated_cost:.4f}"
        super().__init__(msg)


def _window_name(window: Any) -> str:
    """Describe *window*, ``budget status``'s ``window`` object."""
    if not isinstance(window, dict):
        return "budget window"
    kind = str(window.get("type") or "budget")
    start, end = window.get("start"), window.get("end")
    if start and end:
        return f"{kind} window {start} to {end}"
    if start:
        return f"{kind} window since {start}"
    return f"{kind} window"


class DVCBudgetChecker:
    """Pre-flight budget checker for DVC operations.

    Wraps ``cargoship budget status <project_id> --json`` and
    ``cargoship cost estimate --size <bytes> --json`` to enforce cost
    limits before DVC uploads proceed.

    The cost budget is judged on its window, as CargoShip's gate judges
    it: what accrued in the window so far (``window_accrued.net_cost``),
    plus the push's estimate, against ``max_budget``. The gate also counts
    the data already stored, kept to the window's end, so it refuses
    everything this check refuses, and more. When ``budget status`` gives
    no ``window_accrued``, the checker warns (:class:`BudgetWindowWarning`)
    and judges the cumulative ``current_spend`` instead. That figure is
    given when the accrual ledger can't be used, and by a cargoship before
    v0.52.0, whose budgets have no window.

    The checker is intentionally lenient about failures: when the
    ``cargoship`` binary is unavailable, AWS credentials are missing, or
    no budget has been configured for the project it does **nothing**
    rather than blocking the upload.  Configure an explicit budget via::

        cargoship budget set dvc_cache --cost 100 --volume 500

    Parameters
    ----------
    cli:
        :class:`~dvc_cargoship.cli.CargoShipCLI` instance.
    project_id:
        CargoShip project ID used for DVC cost tracking.
        Defaults to ``"dvc_cache"``, matching the DVC remote's default.
    """

    def __init__(
        self,
        cli: "CargoShipCLI",
        project_id: str = "dvc_cache",
    ) -> None:
        self._cli = cli
        self.project_id = project_id

    # ------------------------------------------------------------------
    # Public API
    # ------------------------------------------------------------------

    def get_status(self) -> Dict[str, Any]:
        """Return the budget status dict for this project.

        Returns an empty dict when no budget is configured or when the
        ``cargoship`` binary is unavailable.
        """
        return self._cli.budget_status(self.project_id)

    def is_over_budget(self) -> bool:
        """Return *True* when the project has already exceeded its budget.

        That is its volume quota, or its cost budget in the budget's window
        (see the class's description).
        """
        status = self.get_status()
        if not status:
            return False
        if status.get("over_volume"):
            return True
        spent, window = self._spend(status)
        return self._over(status, spent, window)

    def check_upload(
        self,
        size_bytes: int = 0,
        operation: str = "push",
    ) -> None:
        """Raise :class:`DVCBudgetExceededError` if the upload is not allowed.

        Checks two conditions in order:

        1. Is the project *currently* over budget?  If so, raise immediately.
        2. If *size_bytes* > 0, estimate the cost via
           ``cargoship cost estimate`` and check whether
           ``spent + estimated_cost > max_budget``.

        *spent* is what accrued in the budget's window so far
        (``window_accrued.net_cost``), or, with a :class:`BudgetWindowWarning`,
        the cumulative ``current_spend`` when ``budget status`` gives no
        such figure.

        When no budget is configured for the project (``get_status()``
        returns an empty dict or ``max_budget == 0``) the method does
        nothing.

        Parameters
        ----------
        size_bytes:
            Estimated size of the pending upload in bytes.  When zero the
            cost estimate step is skipped.
        operation:
            Human-readable operation name included in any raised error
            (e.g. ``"push"`` or ``"pull"``).

        Raises
        ------
        DVCBudgetExceededError
            When the project is over budget or the pending upload would
            exceed the configured maximum.
        """
        status = self.get_status()
        if not status:
            # No budget configured — nothing to enforce.
            return

        max_budget: float = float(status.get("max_budget") or 0)
        spent, window = self._spend(status)

        # Already over budget?
        if self._over(status, spent, window):
            raise DVCBudgetExceededError(
                project_id=self.project_id,
                max_budget=max_budget,
                current_spend=spent,
                operation=operation,
                window=window,
            )

        # Would the pending upload tip us over?
        if max_budget > 0 and size_bytes > 0:
            estimate = self._cli.cost_estimate(size_bytes)
            estimated_cost: float = float(estimate.get("total_cost") or 0)
            if estimated_cost and spent + estimated_cost > max_budget:
                raise DVCBudgetExceededError(
                    project_id=self.project_id,
                    max_budget=max_budget,
                    current_spend=spent,
                    estimated_cost=estimated_cost,
                    operation=operation,
                    window=window,
                )

    # ------------------------------------------------------------------
    # Internals
    # ------------------------------------------------------------------

    @staticmethod
    def _over(status: Dict[str, Any], spent: float, window: str) -> bool:
        """Whether the cost budget of *status* is over on *spent*.

        In a window, *spent* over ``max_budget``. Without one, *spent* is
        the cumulative ``current_spend``, which ``over_budget`` judges.
        """
        if not window:
            return bool(status.get("over_budget"))
        max_budget = float(status.get("max_budget") or 0)
        return max_budget > 0 and spent > max_budget

    def _spend(self, status: Dict[str, Any]) -> Tuple[float, str]:
        """Return what the cost budget is judged on, and its window.

        That is ``window_accrued.net_cost`` and the window's description.
        When *status* gives no such figure, it warns
        (:class:`BudgetWindowWarning`) and returns the cumulative
        ``current_spend`` and ``""``. It doesn't warn of a status with no
        cost budget, whose figure nothing judges.
        """
        accrued = status.get("window_accrued")
        net: Optional[Any] = accrued.get("net_cost") if isinstance(accrued, dict) else None
        if isinstance(net, (int, float)) and not isinstance(net, bool):
            return float(net), _window_name(status.get("window"))

        cumulative = float(status.get("current_spend") or 0)
        if float(status.get("max_budget") or 0) <= 0 and not status.get("over_budget"):
            return cumulative, ""  # no cost budget, so no figure of it is missed

        window = status.get("window")
        if accrued is not None:
            why = f"its window_accrued has no numeric net_cost ({accrued!r})"
        elif isinstance(window, dict) and window.get("unavailable"):
            why = (
                f"the accrual ledger can't be used ({window['unavailable']}), "
                "and until it can, cargoship refuses the project's uploads under a cost budget"
            )
        elif isinstance(window, dict):
            why = "it gives no window_accrued"
        else:
            why = "it gives no budget window, as a cargoship before v0.52.0 doesn't"
        warnings.warn(
            f"cargoship budget status {self.project_id}: {why}. "
            "Checking the cost budget on the project's cumulative current_spend instead, "
            "which on a monthly, quarterly or yearly budget can refuse a push "
            "cargoship's own budget check would allow.",
            BudgetWindowWarning,
            stacklevel=3,
        )
        return cumulative, ""
