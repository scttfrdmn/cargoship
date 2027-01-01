#!/usr/bin/env bash
# scripts/ci/test-docs-release-read.sh
#
# Tests scripts/ci/docs-release-read.sh, a Deploy Documentation run's one
# release read (#3119, #898), against a stub gh. When the Release workflow
# starts the run for the release it just published, a listing that lags the
# publish must be read again, and a release that never shows must fail the
# run, not deploy the previous root. A push or a dispatch by hand reads once.
# Each case checks the exit code, the number of reads and the file written.
#
# It also pins scripts/ci/release-tag-ok.sh, the one release-tag pattern the
# read checks RELEASE_TAG with: its cases, that no workflow or CI script but it
# keeps a copy of the pattern, and that the required calls to it are in place
# (the structure test below says what that checks, and what it can't).
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/docs-release-read.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

mkdir "$work/bin"
# The stub answers read N with $STUB_DIR/N, or with the highest-numbered
# answer once it runs out; an answer of "FAIL" is a failed listing. It counts
# its calls in $STUB_DIR/calls and records the arguments of the last one.
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
n=$(( $(cat "$STUB_DIR/calls" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$STUB_DIR/calls"
printf '%s\n' "$@" >"$STUB_DIR/args"
answer="$STUB_DIR/$n"
while [ ! -f "$answer" ] && [ "$n" -gt 1 ]; do
  n=$((n - 1))
  answer="$STUB_DIR/$n"
done
if [ "$(cat "$answer")" = FAIL ]; then
  echo "HTTP 502: Bad Gateway" >&2
  exit 1
fi
cat "$answer"
STUB
chmod +x "$work/bin/gh"

# check NAME RELEASE_TAG WANT_EXIT WANT_READS WANT_FILE ANSWER...
# WANT_FILE is the file the script must write, or "-" for none. RELEASE_TAG
# goes through printf %b, so "\n" in it is a newline. A refused tag (exit 2)
# must not be echoed.
check() {
  local name=$1 tag want_exit=$3 want_reads=$4 want_file=$5
  tag=$(printf '%b' "$2")
  shift 5
  local dir="$work/case" out="$work/case/releases" got_exit=0 got_reads i=0
  rm -rf "$dir"
  mkdir "$dir"
  for answer in "$@"; do
    i=$((i + 1))
    printf '%b' "$answer" >"$dir/$i"
  done
  PATH="$work/bin:$PATH" STUB_DIR="$dir" GITHUB_REPOSITORY=owner/repo DOCS_RELEASE_READ_DELAYS="0 0 0" \
    bash "$script" "$out" "$tag" >"$dir/stdout" 2>&1 || got_exit=$?
  got_reads=$(cat "$dir/calls" 2>/dev/null || echo 0)
  if [ "$got_exit" -ne "$want_exit" ] || [ "$got_reads" -ne "$want_reads" ]; then
    echo "FAIL: ${name}: exit ${got_exit} (want ${want_exit}), ${got_reads} reads (want ${want_reads})"
    sed 's/^/    /' "$dir/stdout"
    failed=1
    return
  fi
  if [ "$want_file" = "-" ]; then
    if [ -e "$out" ]; then
      echo "FAIL: ${name}: wrote ${out} on a failed read"
      failed=1
      return
    fi
  elif [ "$(cat "$out")" != "$(printf '%b' "$want_file")" ]; then
    echo "FAIL: ${name}: wrote '$(cat "$out")', want '$(printf '%b' "$want_file")'"
    failed=1
    return
  fi
  if [ "$want_exit" -ne 0 ] && ! grep -q '^::error' "$dir/stdout"; then
    echo "FAIL: ${name}: failed without an ::error:: line"
    failed=1
    return
  fi
  if [ "$want_exit" -eq 2 ]; then
    if [ -n "$tag" ] && grep -qF -- "$tag" "$dir/stdout"; then
      echo "FAIL: ${name}: echoed the refused tag"
      sed 's/^/    /' "$dir/stdout"
      failed=1
      return
    fi
    echo "ok: ${name}"
    return
  fi
  if ! grep -qx -- '--exclude-drafts' "$dir/args"; then
    echo "FAIL: ${name}: the listing doesn't exclude drafts"
    failed=1
    return
  fi
  echo "ok: ${name}"
}

old='v0.57.0 false\n'
new='v0.58.0 false\nv0.57.0 false\n'
# name                                           release_tag  exit reads file    answers...
check "a push reads once"                        ""           0    1     "$old"  "$old"
check "a push doesn't wait for any release"      ""           0    1     "$old"  "$old" "$new"
check "a push's failed listing fails"            ""           1    1     -       FAIL "$old"
check "the Release run's tag, listed at once"    v0.58.0      0    1     "$new"  "$new"
check "a lagging listing is read again"          v0.58.0      0    3     "$new"  "$old" "$old" "$new"
check "a failed listing is read again"           v0.58.0      0    2     "$new"  FAIL "$new"
check "a release that never shows fails"         v0.58.0      1    4     -       "$old"
check "a listing that keeps failing fails"       v0.58.0      1    4     -       FAIL
check "a tag only as a prefix doesn't count"     v0.58.0      1    4     -       'v0.58.0-rc.1 true\nv0.57.0 false\n'
check "a published rc counts"                    v0.58.0-rc.1 0    1     'v0.58.0-rc.1 true\nv0.57.0 false\n' 'v0.58.0-rc.1 true\nv0.57.0 false\n'
check "an rc tag passes the check, then waits"   v0.58.0-rc.2 0    2     'v0.58.0-rc.2 true\n' 'v0.57.0 false\n' 'v0.58.0-rc.2 true\n'
check "an inner hyphen passes the check"         v0.58.0-rc-1 0    1     'v0.58.0-rc-1 true\n' 'v0.58.0-rc-1 true\n'
check "a beta tag passes the check"              v0.58.0-beta.2 0  1     'v0.58.0-beta.2 true\n' 'v0.58.0-beta.2 true\n'
# A tag that isn't vX.Y.Z or vX.Y.Z-PRERELEASE is refused before any read,
# and isn't echoed.
check "a tag short of vX.Y.Z is refused unread"  v0.58        2    0     -       "$new"
check "a tag with a newline is refused unread"   'v0.58.0\nv0.57.0' 2 0  -       "$new"
# shellcheck disable=SC2016 # the $( is the input under test, unexpanded on purpose
check "a tag with \$( is refused unread"         'v0.58.0$(touch pwned)' 2 0 - "$new"
check "a tag with a space is refused unread"     'v0.58.0 true' 2 0      -       "$new"
check "a tag without its v is refused unread"    0.58.0       2    0     -       "$new"
check "build metadata is refused unread"         v0.58.0+build.1 2 0     -       "$new"
check "an empty prerelease is refused unread"    v0.58.0-     2    0     -       "$new"

# Usage errors exit 2.
got_exit=0
PATH="$work/bin:$PATH" GITHUB_REPOSITORY=owner/repo bash "$script" >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 2 ]; then
  echo "FAIL: no arguments: exit ${got_exit} (want 2)"
  failed=1
else
  echo "ok: no arguments is a usage error"
fi

# release-tag-ok.sh itself: exit 0 or 2, and never a word of output.
tag_ok="$here/release-tag-ok.sh"
# tag_case NAME WANT_EXIT ARG...
tag_case() {
  local name=$1 want=$2 got=0 out
  shift 2
  out=$(bash "$tag_ok" "$@" 2>&1) || got=$?
  if [ "$got" -ne "$want" ] || [ -n "$out" ]; then
    echo "FAIL: release-tag-ok: ${name}: exit ${got} (want ${want}), output '${out}' (want none)"
    failed=1
  else
    echo "ok: release-tag-ok: ${name}"
  fi
}
tag_case "a stable tag"        0 v0.58.0
tag_case "an rc with a dot"    0 v0.58.0-rc.1
tag_case "an inner hyphen"     0 v0.58.0-rc-1
tag_case "a beta"              0 v0.58.0-beta.2
tag_case "build metadata"      2 v0.58.0+build.1
# shellcheck disable=SC2016 # the $( is the input under test, unexpanded on purpose
tag_case "a refused tag"       2 'v0.58.0$(x)'
tag_case "no tag"              2
tag_case "two tags"            2 v0.58.0 v0.58.1

# One pattern, defined once: no workflow or CI script but release-tag-ok.sh
# keeps a copy of an anchored tag pattern (^v<major>.<minor>.<patch>).
# Version strings matched inside other text, as check-doc-versions.sh does,
# aren't tag checks.
repo=$(cd "$here/../.." && pwd)
if copies=$(grep -rlF -- '^v[0-9]+\.[0-9]+\.[0-9]+' "$repo/.github/workflows" "$repo/scripts/ci" | grep -v '/release-tag-ok\.sh$' | grep -v '/test-docs-release-read\.sh$'); then
  echo "FAIL: a copy of the release-tag pattern outside release-tag-ok.sh: $(echo "$copies" | tr '\n' ' ')"
  failed=1
else
  echo "ok: the release-tag pattern is defined once"
fi

# The structure test: the required release-tag calls are where they belong.
#
# It catches an accidental edit to them, and checks only these:
#   - deletion: a required call is gone (a comment naming the script is not a
#     call);
#   - reordering: release.yml's call comes after a step that uses an action
#     other than checkout, the first step naming release_tag in the real-AWS
#     job or attach-report holds no call, or docs-release-read.sh's call comes
#     after its first gh release list;
#   - an if: or continue-on-error: on the step that holds a call (and a
#     continue-on-error: on its job, or a change to attach-report's job if:);
#   - || true or || : on the call line: the call must be the exact line
#       if ! bash scripts/ci/release-tag-ok.sh "$VAR"; then
#     followed by echo "::error, exit 1 and fi lines (exit 2 and
#     bash "$here/release-tag-ok.sh" "$want" in docs-release-read.sh);
#   - the wrong job: the calls aren't 1 in release.yml's goreleaser job, 1 in
#     the real-AWS job's guard step and 2 in attach-report, or there's one in
#     any other job.
#
# It does NOT prove that a call runs, or that its failure stops the job. It
# reads YAML and shell as text, so it can't see:
#   - wrappers: an if around the call, a flipped test such as -z, or a
#     ; exit 0 after the echo;
#   - shell overrides: a shell: or defaults: that changes how a step runs;
#   - subshells, functions and heredocs: a call that is never reached, or is
#     reached but its exit doesn't end the step;
#   - env rebinding: which value $VAR holds, and that each count is of the
#     right variable;
#   - callers outside the files it parses, such as docs.yml's call of
#     docs-release-read.sh.
# Those are left to review of any workflow change, which is reviewed like code.
#
# It reads the workflows with awk over step blocks, from one "- " item at a
# job's step indent to the next. There is no YAML library on every runner.

wf_release="$repo/.github/workflows/release.yml"
wf_realaws="$repo/.github/workflows/real-aws-integration.yml"
read_script="$repo/scripts/ci/docs-release-read.sh"

# steps FILE: one tab-separated record per step of every job, and one per job.
#   S job step-number first-line skip exact loose mentions-tag uses name
#   J job continue-on-error if
# skip is 1 when the step has an if: or continue-on-error:. exact counts the
# calls in the required shape, loose any other non-comment line that names
# release-tag-ok.sh. mentions-tag is 1 when the step names release_tag.
steps() {
  awk '
    function flush() {
      if (job != "" && n > 0)
        printf "S\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n", job, n, first, skip, exact, loose, tag, uses, name
    }
    function endjob() {
      flush()
      if (job != "") printf "J\t%s\t%s\t%s\n", job, coe, jif
      n = 0; skip = exact = loose = tag = 0; uses = "-"; name = "-"; coe = "-"; jif = "-"; pend = 0
    }
    BEGIN { job = ""; n = 0; uses = "-"; name = "-"; coe = "-"; jif = "-" }
    /^jobs:/ { injobs = 1; next }
    !injobs { next }
    /^  [A-Za-z0-9_-]+:[[:space:]]*$/ {
      endjob(); job = $1; sub(/:$/, "", job); next
    }
    job == "" { next }
    /^    continue-on-error:/ { coe = $0; sub(/^    continue-on-error:[[:space:]]*/, "", coe); next }
    /^    if:/ { jif = $0; sub(/^    if:[[:space:]]*/, "", jif); next }
    /^      - / {
      flush(); n++; first = NR; skip = exact = loose = tag = 0; uses = "-"; name = "-"; pend = 0
    }
    n == 0 { next }
    /^[[:space:]]*#/ { next }
    /^      - (if|continue-on-error):/ || /^        (if|continue-on-error):/ { skip = 1 }
    /^      - uses:/ || /^        uses:/ { uses = $0; sub(/^.*uses:[[:space:]]*/, "", uses); sub(/[[:space:]].*$/, "", uses) }
    /^      - name:/ { name = $0; sub(/^      - name:[[:space:]]*/, "", name) }
    /release_tag|RELEASE_TAG/ { tag = 1 }
    pend == 1 { if ($0 ~ /^[[:space:]]*echo "::error/) pend = 2; else { loose++; pend = 0 }; next }
    pend == 2 { if ($0 ~ /^[[:space:]]*exit 1$/) pend = 3; else { loose++; pend = 0 }; next }
    pend == 3 { if ($0 ~ /^[[:space:]]*fi$/) exact++; else loose++; pend = 0; next }
    /^[[:space:]]*if ! bash scripts\/ci\/release-tag-ok\.sh "\$[A-Za-z_]+"; then$/ { pend = 1; next }
    /release-tag-ok\.sh/ { loose++ }
    END { endjob() }
  ' "$1"
}

# structure_fail MESSAGE
structure_failed=0
structure_fail() {
  echo "FAIL: structure: $1"
  structure_failed=1
  failed=1
}

# job_calls RECORDS JOB: the job's exact and loose calls, "EXACT LOOSE".
job_calls() {
  awk -F'\t' -v j="$2" '$1 == "S" && $2 == j { e += $6; l += $7 } END { printf "%d %d\n", e, l }' <<<"$1"
}

# check_job RECORDS FILE JOB WANT_EXACT
check_job() {
  local recs=$1 file=$2 job=$3 want=$4 exact loose skipped coe
  read -r exact loose <<<"$(job_calls "$recs" "$job")"
  if [ "$exact" -ne "$want" ] || [ "$loose" -ne 0 ]; then
    structure_fail "${file}'s ${job} job has ${exact} call(s) in the required shape (want ${want}) and ${loose} other line(s) naming release-tag-ok.sh (want 0)"
  fi
  skipped=$(awk -F'\t' -v j="$job" '$1 == "S" && $2 == j && $6 > 0 && $5 == 1 { print $10 }' <<<"$recs")
  if [ -n "$skipped" ]; then
    structure_fail "${file}'s ${job} job: a step holding a call has an if: or continue-on-error: (${skipped})"
  fi
  coe=$(awk -F'\t' -v j="$job" '$1 == "J" && $2 == j { print $3 }' <<<"$recs")
  if [ "$coe" != "-" ]; then
    structure_fail "${file}'s ${job} job has continue-on-error: ${coe}"
  fi
}

# check_no_other_jobs RECORDS FILE JOB...: no job but these has a call.
check_no_other_jobs() {
  local recs=$1 file=$2 others
  shift 2
  others=$(awk -F'\t' -v keep=" $* " '$1 == "S" && ($6 + $7) > 0 && index(keep, " " $2 " ") == 0 { print $2 }' <<<"$recs" | sort -u | tr '\n' ' ')
  if [ -n "$others" ]; then
    structure_fail "${file}: a job that shouldn't check the tag does: ${others}"
  fi
}

rel=$(steps "$wf_release")
check_job "$rel" release.yml goreleaser 1
check_no_other_jobs "$rel" release.yml goreleaser
# The check's step comes before every step that uses an action other than
# checkout, so before setup-go and goreleaser.
order=$(awk -F'\t' '
  $1 == "S" && $2 == "goreleaser" {
    if ($6 > 0 && !call) call = $3
    if ($9 != "-" && $9 !~ /^actions\/checkout@/ && !build) build = $3
    if ($9 ~ /^goreleaser\/goreleaser-action@/) gr = $3
  }
  END { printf "%d %d %d\n", call, build, gr }' <<<"$rel")
read -r call_step build_step gr_step <<<"$order"
if [ "$call_step" -eq 0 ] || [ "$gr_step" -eq 0 ] || [ "$call_step" -ge "$build_step" ] || [ "$call_step" -ge "$gr_step" ]; then
  structure_fail "release.yml's goreleaser job doesn't check the tag before it builds (check in step ${call_step}, first build step ${build_step}, goreleaser step ${gr_step})"
fi

ra=$(steps "$wf_realaws")
check_job "$ra" real-aws-integration.yml real-aws 1
check_job "$ra" real-aws-integration.yml attach-report 2
check_no_other_jobs "$ra" real-aws-integration.yml real-aws attach-report
# In both jobs, the first step that names release_tag holds a call, and in
# the real-AWS job that step is the guard.
for job in real-aws attach-report; do
  first_tag=$(awk -F'\t' -v j="$job" '$1 == "S" && $2 == j && $8 == 1 { print $3 "\t" $6 "\t" $10; exit }' <<<"$ra")
  IFS=$'\t' read -r tag_step tag_calls tag_name <<<"$first_tag"
  if [ -z "$first_tag" ] || [ "$tag_calls" -eq 0 ]; then
    structure_fail "real-aws-integration.yml's ${job} job uses the tag (step ${tag_step:-none}, ${tag_name:-none}) before it checks it"
  elif [ "$job" = real-aws ] && [ "$tag_name" != "Check for AWS role configuration" ]; then
    structure_fail "real-aws-integration.yml's real-aws job checks the tag in '${tag_name}', not the guard"
  fi
done
# attach-report's if: is pinned to this PR's: on a release's run it lets the
# job run whatever the suite did. A change to it fails here, for review.
want_if="\${{ !cancelled() && (inputs.reattach_run_id || inputs.release_tag != '') }}"
got_if=$(awk -F'\t' '$1 == "J" && $2 == "attach-report" { print $4 }' <<<"$ra")
if [ "$got_if" != "$want_if" ]; then
  structure_fail "real-aws-integration.yml's attach-report job if: is '${got_if}', want '${want_if}'"
fi

# docs-release-read.sh: one call, in the shape, before the first release read.
read_shape=$(awk '
  /^[[:space:]]*#/ { next }
  pend == 1 { if ($0 ~ /^[[:space:]]*echo "::error/) pend = 2; else { loose++; pend = 0 }; next }
  pend == 2 { if ($0 ~ /^[[:space:]]*exit 2$/) pend = 3; else { loose++; pend = 0 }; next }
  pend == 3 { if ($0 ~ /^[[:space:]]*fi$/) { exact++; if (!at) at = callnr } else loose++; pend = 0; next }
  /^[[:space:]]*if ! bash "\$here\/release-tag-ok\.sh" "\$want"; then$/ { pend = 1; callnr = NR; next }
  /release-tag-ok\.sh/ { loose++ }
  /gh release list/ && !readnr { readnr = NR }
  END { printf "%d %d %d %d\n", exact, loose, at, readnr }' "$read_script")
read -r r_exact r_loose r_at r_read <<<"$read_shape"
if [ "$r_exact" -ne 1 ] || [ "$r_loose" -ne 0 ]; then
  structure_fail "docs-release-read.sh has ${r_exact} call(s) in the required shape (want 1) and ${r_loose} other line(s) naming release-tag-ok.sh (want 0)"
elif [ "$r_read" -eq 0 ] || [ "$r_at" -ge "$r_read" ]; then
  structure_fail "docs-release-read.sh checks the tag at line ${r_at}, not before its first release read (line ${r_read})"
fi
if [ "$structure_failed" -eq 0 ]; then
  echo "ok: structure: each release-tag call is in place, in its job and its shape, with no if: or continue-on-error: on its step (this does not prove it runs)"
fi

if [ "$failed" -ne 0 ]; then
  echo "docs-release-read: FAILED"
  exit 1
fi
echo "docs-release-read: all cases passed"
