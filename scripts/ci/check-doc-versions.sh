#!/usr/bin/env bash
# Doc-consistency guard: keep repo docs in lockstep with the canonical version.
#
# Three independent checks, all intentionally SURGICAL to avoid false positives
# on legitimate version mentions (semver examples like "v0.4 → v0.5", historical
# roadmap entries, benchmark-environment notes):
#
#   1. Doc version declarations must match the single source of truth,
#      internal/version/version.txt (NOT the latest git tag — version.txt may
#      legitimately lead the tag during release prep; the tag==version.txt
#      guarantee is enforced at release time by the tag step, not here). Each
#      file below carries one authoritative version string; those must equal
#      version.txt. Every OTHER version string in the repo is left alone.
#
#   2. Denylisted tokens must not appear anywhere in the tracked docs. These are
#      removed commands / fictional settings that are always wrong if present
#      (not version numbers). Historical prose that must reference them can be
#      added to the allowlist below.
#
#   3. Local file links in root markdown must resolve.
#
# Usage: scripts/ci/check-doc-versions.sh
# Exit 0 = consistent; exit 1 = drift found (prints what and where).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

fail=0

# --- Check 1: doc version declarations match internal/version/version.txt ------

version_file="internal/version/version.txt"
if [ ! -f "$version_file" ]; then
  echo "::error::$version_file (canonical version source) not found"
  fail=1
else
  ver="$(tr -d '[:space:]' < "$version_file")" # e.g. 0.14.0
  vver="v${ver}"

  # Each entry: "<file>|<exact string that must be present>".
  # These are the authoritative version declarations the release process bumps.
  declarations=(
    "CLAUDE.md|**Current Version**: ${vver}"
    "ROADMAP.md|**Current Version**: ${vver}"
    "README.md|**${vver}**"
    "CHANGELOG.md|## [${ver}]"
  )
  for entry in "${declarations[@]}"; do
    f="${entry%%|*}"
    needle="${entry#*|}"
    [ -f "$f" ] || continue
    if ! grep -qF "$needle" "$f"; then
      echo "::error file=$f::missing current-version declaration; expected to find \"$needle\" (from $version_file = $ver)"
      fail=1
    fi
  done
fi

# --- Check 2: denylisted (removed/fictional) tokens must not appear ------------

# Tokens that are ALWAYS wrong if present in current docs (not version numbers).
denylist=(
  "create suitcase"          # removed command
  "CARGOSHIP_SECURITY_MODE"  # fictional env var
  "CARGOSHIP_TLS_REQUIRED"   # fictional env var
  "CARGOSHIP_AUDIT_LOG"      # fictional env var
)

# Files/dirs to police (tracked docs + governance). Excludes generated CLI docs,
# the VitePress build output, node_modules, and CHANGELOG (historical record).
mapfile -t doc_files < <(git ls-files \
  'README.md' 'SECURITY.md' 'CONTRIBUTING.md' 'ROADMAP.md' 'CLAUDE.md' 'docs/**/*.md' \
  | grep -vE '^docs/gen/|^docs/\.vitepress/dist/')

for token in "${denylist[@]}"; do
  hits="$(grep -rn -F "$token" "${doc_files[@]}" 2>/dev/null || true)"
  if [ -n "$hits" ]; then
    echo "::error::denylisted token '$token' found in docs:"
    echo "$hits"
    fail=1
  fi
done

# --- Check 3: local file links in root markdown resolve ------------------------
#
# VitePress already fails its build on dead links inside the docs/ site. This
# covers the gap: relative file links in the repo-root markdown (README,
# CONTRIBUTING, SECURITY, ROADMAP) that point at files in the repo — e.g.
# [x](docs/foo.md), [x](pkg/manifest/README.md), [x](CHANGELOG.md). External
# (http) and in-page anchor links are skipped.

root_md=(README.md CONTRIBUTING.md SECURITY.md ROADMAP.md CLAUDE.md)
for f in "${root_md[@]}"; do
  [ -f "$f" ] || continue
  # Extract link targets: [text](target). Drop http(s):, mailto:, and #anchors.
  while IFS= read -r target; do
    [ -z "$target" ] && continue
    case "$target" in
      http://*|https://*|mailto:*|\#*) continue ;;
    esac
    # Strip any #fragment from the path before checking existence.
    path="${target%%#*}"
    [ -z "$path" ] && continue
    if [ ! -e "$path" ]; then
      echo "::error file=$f::broken local link → $target"
      fail=1
    fi
  done < <(grep -oE '\]\([^)]+\)' "$f" | sed -E 's/^\]\(//; s/\)$//')
done

# --- Check 4: the published-reports table covers every released version --------
#
# docs/project/verification-reports.md hand-lists each release's report with a
# direct asset URL. That table is the evidence the maturity and integrity pages
# point at, so a release that lands without a row silently weakens the claim.
# Every CHANGELOG release from FIRST_REPORT_VERSION onward must appear.
#
# Only the *presence* of a row is checked, not the metrics — the numbers come
# from the release run and can't be validated offline.

reports_doc="docs/project/verification-reports.md"
# The release that introduced the real-AWS verification lane. Versions before
# this have no published report and are documented as such.
first_report_version="0.16.0"

if [ -f "$reports_doc" ] && [ -f CHANGELOG.md ]; then
  # Released versions, newest first, excluding [Unreleased].
  mapfile -t released < <(grep -oE '^## \[[0-9]+\.[0-9]+\.[0-9]+\]' CHANGELOG.md \
    | sed -E 's/^## \[//; s/\]$//')

  for v in "${released[@]}"; do
    # Skip anything older than the first report (string-safe numeric compare).
    lowest="$(printf '%s\n%s\n' "$v" "$first_report_version" | sort -V | head -1)"
    [ "$lowest" = "$first_report_version" ] || continue

    rows="$(grep -cE "^\| v${v//./\\.} " "$reports_doc" || true)"
    if [ "$rows" -eq 0 ]; then
      echo "::error file=$reports_doc::no published-reports row for v$v; add it with the report's direct asset URL (see the table in that file)"
      fail=1
    elif [ "$rows" -gt 1 ]; then
      # Presence alone was not enough: the v0.38.0 pending row shipped TWICE (a
      # retried edit re-ran an insert that had already succeeded) and every gate
      # passed, so the published trust table carried a duplicated release row.
      # Uniqueness is cheap and, unlike "the row must not be pending", it IS
      # satisfiable at tag time: the numbers only exist after the tag (#717).
      echo "::error file=$reports_doc::$rows published-reports rows for v$v; expected exactly 1 (a duplicated row passes a presence-only check)"
      fail=1
    fi
  done
fi

# --- Check 5: SECURITY.md's supported-versions table tracks the current line ---
#
# The table names the minor line that receives security fixes. It drifted silently
# across six releases (it advertised 0.13.x while 0.19.0 shipped), telling users
# their supported version was unsupported and vice versa — the one table in the
# repo where being wrong is itself a security problem. (#342)
#
# Deliberately checks the MINOR line, not the patch: 0.19.1 is still "0.19.x", so
# a patch release must not require editing this file.

if [ -f SECURITY.md ] && [ -n "${ver:-}" ]; then
  minor="${ver%.*}" # 0.19.0 -> 0.19
  want_supported="| ${minor}.x  | :white_check_mark: |"
  want_unsupported="| < ${minor}  | :x: |"

  for needle in "$want_supported" "$want_unsupported"; do
    if ! grep -qF "$needle" SECURITY.md; then
      echo "::error file=SECURITY.md::supported-versions table is stale; expected a row \"$needle\" (current line ${minor}.x, from $version_file = $ver)"
      fail=1
    fi
  done
fi

# --- Check 6: docs' "current manifest format version" tracks the source --------
#
# The manifest FORMAT version (manifest.ManifestVersion) is independent of the
# product version and drifted across the docs (maturity said 2.0, several format
# pages said 2.1 while the code shipped 2.2). Check-1 guards structural schema
# drift; this guards the human-readable "current format version is X" claims,
# reading the authoritative value from the source constant.

mfver="$(grep -oE 'ManifestVersion += "[0-9]+\.[0-9]+"' pkg/manifest/manifest.go | grep -oE '[0-9]+\.[0-9]+' | head -1)"
if [ -n "$mfver" ]; then
  # "<file>|<exact string that must be present>" — the authoritative current-
  # version claims each doc makes. Historical references (e.g. "format 2.1" for
  # the frame index) are intentionally NOT matched here.
  mfdecls=(
    "docs/reference/format/index.md|ManifestVersion = \"${mfver}\""
    "docs/reference/format/index.md|current format version is"
    "docs/reference/format/manifest.md|\`\"${mfver}\"\` for current uploads"
    "pkg/manifest/schema.json|${mfver} is current"
    "docs/project/maturity.md|Manifest is \`v${mfver}\`"
    "docs/project/verification.md|portable format (${mfver})"
    # #1604: these four said 2.2 for a release after 2.3 shipped, because
    # nothing here looked at them.
    "docs/index.md|gzipped JSON manifest (v${mfver})"
    "docs/.vitepress/config.mts|Manifest schema (v${mfver})"
    "docs/project/versioning.md|Manifest schema (v${mfver})"
    "docs/reference/glossary.md|The current format is ${mfver};"
  )
  for entry in "${mfdecls[@]}"; do
    f="${entry%%|*}"; needle="${entry#*|}"
    [ -f "$f" ] || continue
    if ! grep -qF "$needle" "$f"; then
      echo "::error file=$f::stale manifest-format-version claim; expected \"$needle\" (manifest.ManifestVersion = $mfver)"
      fail=1
    fi
  done
  # Belt-and-suspenders: the current bold version marker on the format index.
  if [ -f docs/reference/format/index.md ] && ! grep -qF "**${mfver}**" docs/reference/format/index.md; then
    echo "::error file=docs/reference/format/index.md::format index must state the current version as **${mfver}**"
    fail=1
  fi
fi

# --- Check 7: install.md's download pins track the current version -------------
#
# install.md hardcodes release URLs and filenames so the commands are copy-pasteable.
# Twice now they have gone stale and silently handed new users an OLD binary: they sat at
# v0.32.0 for two releases (fixed in the v0.35.0 beta-readiness sweep) and were stale again
# one release later, because nothing checked them. Check 1 only validates the single
# authoritative version DECLARATION per file, not example URLs.
#
# Surgical on purpose: only the release-download URL pattern is examined, so prose and
# historical references elsewhere stay untouched.
install_doc="docs/start/install.md"
if [ -f "$install_doc" ]; then
  # Any vX.Y.Z appearing in a releases/download/ URL must be the current version.
  bad_tags="$(grep -oE 'releases/download/v[0-9]+\.[0-9]+\.[0-9]+' "$install_doc" \
               | sed 's|releases/download/||' | sort -u | grep -vFx "$vver" || true)"
  if [ -n "$bad_tags" ]; then
    while IFS= read -r t; do
      [ -n "$t" ] || continue
      echo "::error file=$install_doc::download URL pins $t but the current version is $vver — a reader following this page installs the wrong release"
    done <<< "$bad_tags"
    fail=1
  fi
  # And the archive filenames embed the bare version (cargoship_0.35.0_linux_x86_64.tar.gz).
  bad_files="$(grep -oE 'cargoship_[0-9]+\.[0-9]+\.[0-9]+_' "$install_doc" \
                | sed -E 's/cargoship_(.*)_/\1/' | sort -u | grep -vFx "$ver" || true)"
  if [ -n "$bad_files" ]; then
    while IFS= read -r t; do
      [ -n "$t" ] || continue
      echo "::error file=$install_doc::archive filename pins $t but the current version is $ver"
    done <<< "$bad_files"
    fail=1
  fi
fi

# --- Check 8: the exit-codes page has a box for the current release ------------
#
# The definition of done (CONTRIBUTING.md) puts each exit-code change of a
# release in its "Changed in vX.Y.Z" box on the exit-codes page. v0.55.0 reached
# its release without one, and nothing noticed (docs review 8, P1-2). The
# release-prep pull request bumps version.txt, so this fails it until the box is
# there. A release that changes no exit code says so with an HTML comment, which
# renders nothing: <!-- No exit code changed in vX.Y.Z -->.
exit_doc="docs/reference/exit-codes.md"
if [ -f "$exit_doc" ] && [ -n "${vver:-}" ]; then
  if ! grep -qE "^::: [a-z]+ Changed in ${vver//./\\.}\$" "$exit_doc" \
    && ! grep -qF "<!-- No exit code changed in ${vver} -->" "$exit_doc"; then
    echo "::error file=$exit_doc::no \"::: warning Changed in ${vver}\" box for the current release ($version_file = $ver); add one listing each exit-code change, or \"<!-- No exit code changed in ${vver} -->\" if there is none"
    fail=1
  fi
fi

if [ "$fail" -eq 0 ]; then
  echo "✅ doc-consistency: version declarations match ${version_file:+$(tr -d '[:space:]' < "$version_file")}; no denylisted tokens; local links resolve; verification-report table covers all releases; SECURITY.md supported line current; manifest format version ${mfver:-?} consistent across docs; install.md download pins current; exit-codes page has a box for ${vver:-?}."
fi
exit $fail
