#!/bin/bash
# CargoShip Quality Report Script
# Modern alternative to goreportcard-cli using up-to-date tools
#
# Environment:
#   QUALITY_THRESHOLD     the lowest passing score, in percent (default 70)
#   QUALITY_LINT_ISSUES   golangci-lint's issue count from a run already made,
#                         as the pre-commit hook's, so the report doesn't lint
#                         again (#1947)
#   QUALITY_LINT_TIMEOUT  the timeout of the report's own lint run (default
#                         none, as the hook's lint has none)
#
# Exit codes: 0 = the score meets QUALITY_THRESHOLD; 1 = it is below it;
# 2 = no score: a step failed, as it says on stderr.
set -euo pipefail

# scored is set once the score is made, so only the threshold's exit is
# 1; failed_by_name once fail_report has said why there is none.
scored=0
failed_by_name=0

# fail_report MESSAGE [FILE]: ends the report, exit 2, with MESSAGE and the
# failed tool's own words in FILE (#1947). A tool that couldn't run isn't a
# score: it ended the report silently, or broke its arithmetic.
fail_report() {
    echo -e "${RED:-}quality-report.sh: $1${NC:-}" >&2
    if [ -n "${2:-}" ]; then
        cat "$2" >&2
    fi
    failed_by_name=1
    exit 2
}

# on_exit removes the report's temporary files, and the JSON report of a
# run with no score. #1947 review round 3: a step that failed inside a
# function (add_metric's write, the score's sum, display_metric's printf)
# ended the report by set -e with its own status, often 1, which the hook
# reads as a score below the threshold; the ERR trap below doesn't reach a
# function without errtrace, and set -E would reach into $(...) too. Any
# exit before the score but fail_report's is now 2, and says so.
on_exit() {
    local rc=$? f
    for f in "${go_files_list:-}" "${gofmt_errors:-}" "${lint_errors:-}"; do
        if [ -n "$f" ]; then rm -f "$f"; fi
    done
    if [ "$rc" = 0 ] || [ "$scored" = 1 ]; then
        return
    fi
    if [ -n "${REPORT_FILE:-}" ]; then rm -f "$REPORT_FILE"; fi
    if [ "$failed_by_name" != 1 ]; then
        echo -e "${RED:-}quality-report.sh: a step failed (exit $rc), so the report has no score${NC:-}" >&2
    fi
    exit 2
}
trap on_exit EXIT
# A command of the report's own that fails ends it by its line.
trap 'fail_report "line $LINENO failed (exit $?), so the report has no score"' ERR

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# Report variables
REPORT_DIR="reports"
TIMESTAMP=$(date +"%Y-%m-%d_%H-%M-%S")
REPORT_FILE="$REPORT_DIR/quality-report-$TIMESTAMP.json"
TOTAL_SCORE=0
MAX_SCORE=100

# #1947: a lint count given by the caller must be one.
if [ -n "${QUALITY_LINT_ISSUES+set}" ]; then
    case "$QUALITY_LINT_ISSUES" in
    '' | *[!0-9]*)
        fail_report "QUALITY_LINT_ISSUES is '$QUALITY_LINT_ISSUES', not a count of golangci-lint issues"
        ;;
    esac
fi

# Create reports directory
mkdir -p "$REPORT_DIR"

echo -e "${BLUE}🚢 CargoShip Quality Report${NC}"
echo -e "${BLUE}═══════════════════════════════════════${NC}"
echo "Generated: $(date)"
echo "Project: $(basename $(pwd))"
echo ""

# Initialize JSON report
cat > "$REPORT_FILE" <<EOF
{
  "timestamp": "$(date -Iseconds)",
  "project": "$(basename $(pwd))",
  "version": "$(git describe --tags --always 2>/dev/null || echo 'unknown')",
  "commit": "$(git rev-parse HEAD 2>/dev/null || echo 'unknown')",
  "metrics": {
EOF

# Function to add metric to JSON report
add_metric() {
    local name="$1"
    local score="$2"
    local details="$3"
    local max_score="$4"
    
    cat >> "$REPORT_FILE" <<EOF
    "$name": {
      "score": $score,
      "max_score": $max_score,
      "percentage": $(echo "scale=2; $score * 100 / $max_score" | bc -l),
      "details": "$details"
    },
EOF
}

# Function to display metric
display_metric() {
    local name="$1"
    local score="$2"
    local max_score="$3"
    local details="$4"
    
    # Declared apart (round 3), so a bc that fails isn't hidden by local.
    local percentage
    percentage=$(echo "scale=1; $score * 100 / $max_score" | bc -l)
    local color=$RED
    
    if (( $(echo "$percentage >= 90" | bc -l) )); then
        color=$GREEN
    elif (( $(echo "$percentage >= 70" | bc -l) )); then
        color=$YELLOW
    fi
    
    printf "%-20s %s%6.1f%%%s %s\n" "$name" "$color" "$percentage" "$NC" "$details"
    TOTAL_SCORE=$(echo "$TOTAL_SCORE + $score" | bc -l)
}

# 1. Go Format Check (20 points)
# #1947: a file gofmt can't parse fails the report by name. Under pipefail
# it ended the report with gofmt's own line and no word from the report.
# Round 3: the files git tracks (and the working tree still has), not
# find's: in the main checkout find walked .claude/worktrees, so another
# checkout's half-edited file failed the hook, and its unformatted files
# counted. gofmt runs on them directly, so its own exit status is the one
# reported (xargs gave its own: 1 on BSD, 123 on GNU).
echo -e "${BLUE}📝 Checking code formatting...${NC}"
go_files_list=$(mktemp)
if ! git ls-files -z -- '*.go' ':!:vendor/*' >"$go_files_list"; then
    fail_report "git ls-files failed, so the report has no format count: run it in a git checkout"
fi
go_files=()
while IFS= read -r -d '' go_file; do
    if [ -e "$go_file" ]; then go_files+=("$go_file"); fi
done <"$go_files_list"
gofmt_errors=$(mktemp)
gofmt_out=""
gofmt_rc=0
if [ "${#go_files[@]}" -gt 0 ]; then
    gofmt_out=$(gofmt -l "${go_files[@]}" 2>"$gofmt_errors") || gofmt_rc=$?
fi
if [ "$gofmt_rc" != 0 ]; then
    fail_report "gofmt failed (exit $gofmt_rc), so the report has no format count. It can't parse:" "$gofmt_errors"
fi
gofmt_issues=$(grep -c . <<<"$gofmt_out" || true)
gofmt_score=$(echo "20 - $gofmt_issues" | bc)
if [ "$gofmt_score" -lt 0 ]; then gofmt_score=0; fi
add_metric "gofmt" "$gofmt_score" "$gofmt_issues unformatted files" 20
display_metric "Go Format" "$gofmt_score" 20 "($gofmt_issues issues)"

# 2. Go Vet Check (20 points)
# #1947: one run, its issues counted from its own output. It ran again to
# count them, and `grep -c ":" || echo 0`, under pipefail, printed a second
# number whenever vet failed, which broke the score arithmetic.
echo -e "${BLUE}🔍 Running go vet...${NC}"
govet_out=$(go vet ./... 2>&1) && govet_rc=0 || govet_rc=$?
if [ "$govet_rc" = 0 ]; then
    govet_score=20
    govet_issues=0
else
    # Its issue lines only (round 3): not `go: downloading ...` or a
    # package header. A failed vet is never 0 issues, though it printed no
    # line with one.
    govet_issues=$(grep -cE '^(vet: )?[^[:space:]]+:[0-9]+(:[0-9]+)?: ' <<<"$govet_out" || true)
    if [ "$govet_issues" -lt 1 ]; then govet_issues=1; fi
    govet_score=$(echo "20 - $govet_issues" | bc)
    if [ "$govet_score" -lt 0 ]; then govet_score=0; fi
fi
add_metric "go_vet" "$govet_score" "$govet_issues issues found" 20
display_metric "Go Vet" "$govet_score" 20 "($govet_issues issues)"

# 3. Golangci-lint Check (25 points)
# #1947: it linted a second time to count the issues, and the count,
# `grep -c ":" || echo 0` under pipefail, printed two numbers whenever the
# lint failed: the score arithmetic broke, and a lint that timed out (at the
# 2m it ran with) was scored by the lines of its error. Now:
# - The pre-commit hook gives its own lint's count (QUALITY_LINT_ISSUES), as
#   it stops on any issue first, so the report doesn't lint again.
# - Run on its own, the report lints once, with no timeout unless
#   QUALITY_LINT_TIMEOUT sets one, and counts the report's issue lines
#   (path:line[:col]: ...), not its source, caret or stats lines.
# - A timeout (exit 4), or any failure to lint, fails the report by name.
echo -e "${BLUE}🔧 Running golangci-lint...${NC}"
if [ -n "${QUALITY_LINT_ISSUES:-}" ]; then
    lint_issues=$QUALITY_LINT_ISSUES
    echo "Using the supplied golangci-lint count, QUALITY_LINT_ISSUES=$lint_issues, not linting again"
    lint_score=$(echo "25 - $lint_issues / 2" | bc)
    if [ "$lint_score" -lt 0 ]; then lint_score=0; fi
elif command -v golangci-lint >/dev/null 2>&1; then
    lint_args=(run)
    if [ -n "${QUALITY_LINT_TIMEOUT:-}" ]; then lint_args+=("--timeout=$QUALITY_LINT_TIMEOUT"); fi
    lint_args+=(./...)
    lint_errors=$(mktemp)
    lint_rc=0
    lint_out=$(golangci-lint "${lint_args[@]}" 2>"$lint_errors") || lint_rc=$?
    case "$lint_rc" in
    0)
        lint_issues=0
        ;;
    1)
        # Exit 1 is golangci-lint's "issues found", so never a count of 0.
        lint_issues=$(grep -cE '^[^[:space:]]+:[0-9]+(:[0-9]+)?: ' <<<"$lint_out" || true)
        if [ "$lint_issues" -lt 1 ]; then lint_issues=1; fi
        ;;
    4)
        fail_report "golangci-lint timed out${QUALITY_LINT_TIMEOUT:+ after $QUALITY_LINT_TIMEOUT} (exit 4), so the report has no lint count: retry when the machine is less loaded, or raise QUALITY_LINT_TIMEOUT" "$lint_errors"
        ;;
    *)
        fail_report "golangci-lint failed (exit $lint_rc), so the report has no lint count:" "$lint_errors"
        ;;
    esac
    lint_score=$(echo "25 - $lint_issues / 2" | bc)
    if [ "$lint_score" -lt 0 ]; then lint_score=0; fi
else
    echo "golangci-lint not found, skipping..."
    lint_score=0
    lint_issues="N/A"
fi
add_metric "linting" "$lint_score" "$lint_issues issues found" 25
display_metric "Linting" "$lint_score" 25 "($lint_issues issues)"

# 4. Test Coverage (20 points)
echo -e "${BLUE}🧪 Calculating test coverage...${NC}"
if go test -coverprofile=coverage.out ./... >/dev/null 2>&1; then
    coverage=$(go tool cover -func=coverage.out | grep '^total:' | awk '{print $3}' | sed 's/%//')
    coverage_score=$(echo "scale=1; $coverage * 20 / 100" | bc -l)
    rm -f coverage.out
else
    coverage=0
    coverage_score=0
fi
add_metric "test_coverage" "$coverage_score" "${coverage}% coverage" 20
display_metric "Test Coverage" "$coverage_score" 20 "(${coverage}%)"

# 5. License Check (5 points)
echo -e "${BLUE}📄 Checking license...${NC}"
if [ -f LICENSE ] || [ -f LICENSE.md ] || [ -f LICENSE.txt ]; then
    license_score=5
    license_status="present"
else
    license_score=0
    license_status="missing"
fi
add_metric "license" "$license_score" "$license_status" 5
display_metric "License" "$license_score" 5 "($license_status)"

# 6. Go Modules Check (10 points)
echo -e "${BLUE}📦 Checking Go modules...${NC}"
if [ -f go.mod ] && go mod verify >/dev/null 2>&1; then
    modules_score=10
    modules_status="valid"
else
    modules_score=0
    modules_status="invalid/missing"
fi
add_metric "go_modules" "$modules_score" "$modules_status" 10
display_metric "Go Modules" "$modules_score" 10 "($modules_status)"

# Calculate total score and grade
MAX_SCORE=100
percentage=$(echo "scale=1; $TOTAL_SCORE * 100 / $MAX_SCORE" | bc -l)

# Determine grade
if (( $(echo "$percentage >= 90" | bc -l) )); then
    grade="A+"
    grade_color=$GREEN
elif (( $(echo "$percentage >= 80" | bc -l) )); then
    grade="A"
    grade_color=$GREEN
elif (( $(echo "$percentage >= 70" | bc -l) )); then
    grade="B"
    grade_color=$YELLOW
elif (( $(echo "$percentage >= 60" | bc -l) )); then
    grade="C"
    grade_color=$YELLOW
else
    grade="F"
    grade_color=$RED
fi

# Finish JSON report
cat >> "$REPORT_FILE" <<EOF
    "summary": {
      "total_score": $TOTAL_SCORE,
      "max_score": $MAX_SCORE,
      "percentage": $percentage,
      "grade": "$grade"
    }
  }
}
EOF

# Display summary
echo ""
echo -e "${BLUE}📊 Quality Report Summary${NC}"
echo -e "${BLUE}═══════════════════════════════════════${NC}"
printf "Total Score: %s%.1f/%.0f (%.1f%%)%s\n" "$grade_color" "$TOTAL_SCORE" "$MAX_SCORE" "$percentage" "$NC"
printf "Grade: %s%s%s\n" "$grade_color" "$grade" "$NC"
echo ""
echo "📁 Detailed report saved to: $REPORT_FILE"

# Output for CI/automation (optional JSON format)
if [ "${1:-}" = "--json" ]; then
    cat "$REPORT_FILE"
fi

# Set exit code based on grade (optional threshold)
THRESHOLD=${QUALITY_THRESHOLD:-70}
# Round 3: the comparison is made outside the if, so a bc that fails ends the
# report (2) rather than reading as a pass; from here an exit is the score's.
below=$(echo "$percentage < $THRESHOLD" | bc -l)
scored=1
if [ "$below" = 1 ]; then
    echo -e "${RED}⚠️  Quality score below threshold ($THRESHOLD%)${NC}"
    exit 1
fi

echo -e "${GREEN}✅ Quality check passed!${NC}"