#!/usr/bin/env bash
# Pricing fallback age guard (#1391).
#
# pkg/aws/pricingfallback holds the prices CargoShip uses when the AWS Price
# List can't be read: no pricing:GetProducts permission, no credentials, no
# network, --offline-pricing, or a price the Price List doesn't list. Its
# VerifiedOn constant (verified_on) is the day those prices were last checked
# against a recorded Price List. This fails once that date is more than
# MaxAgeDays (90) old, so a stale table can't quietly price uploads and budgets.
#
# To clear it: record the Price Lists again (see the testdata/*.recorded.json
# notes in pkg/aws/pricing), check and correct the table against them, then
# move VerifiedOn to the recording's date.
#
# Usage: scripts/ci/check-pricing-fallback-age.sh
#   CARGOSHIP_PRICING_TODAY=YYYY-MM-DD overrides today's date (UTC), for testing.
# Exit 0 = fresh enough; exit 1 = too old, or the date can't be read.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
src="$REPO_ROOT/pkg/aws/pricingfallback/notice.go"

verified="$(sed -n 's/^const VerifiedOn = "\([0-9-]*\)".*/\1/p' "$src")"
max_age="$(sed -n 's/^const MaxAgeDays = \([0-9]*\).*/\1/p' "$src")"
if [ -z "$verified" ] || [ -z "$max_age" ]; then
  echo "::error file=$src::can't read VerifiedOn and MaxAgeDays from $src"
  exit 1
fi

today="${CARGOSHIP_PRICING_TODAY:-$(date -u +%Y-%m-%d)}"

# Seconds since the epoch for a UTC YYYY-MM-DD: GNU date, else BSD date.
epoch() {
  date -u -d "$1" +%s 2>/dev/null || date -u -j -f %Y-%m-%d "$1" +%s
}

if ! v="$(epoch "$verified")" || ! t="$(epoch "$today")"; then
  echo "::error file=$src::can't parse VerifiedOn ($verified) or today ($today) as YYYY-MM-DD"
  exit 1
fi
age=$(( (t - v) / 86400 ))

if [ "$age" -gt "$max_age" ]; then
  echo "::error file=$src::the pricing fallback table was verified on $verified, $age days ago (limit $max_age). Record the AWS Price Lists again, check the table against them, and move VerifiedOn."
  exit 1
fi
echo "Pricing fallback table verified on $verified: $age days old (limit $max_age)."
