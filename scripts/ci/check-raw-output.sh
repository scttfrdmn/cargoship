#!/usr/bin/env bash
# Output-boundary guard (#2815): fail if code the CLI runs prints to
# os.Stdout or os.Stderr itself.
#
# The CLI prints bucket names, keys and upload IDs that come from S3, and
# anyone who may store objects under a prefix chooses those. On a terminal,
# such a name could hold ESC[2J, a carriage return or a bidi override. So
# every print goes through a command's writers or through termsafe.Stdout and
# termsafe.Stderr (internal/termsafe). main has those writers escape what a
# terminal acts on: stderr always, and stdout when it is a terminal. A print
# straight to os.Stdout or os.Stderr bypasses them:
#
#   fmt.Print, fmt.Printf, fmt.Println   -> termsafe.Print, Printf, Println
#   fmt.Fprintf(os.Stderr, ...)          -> fmt.Fprintf(termsafe.Stderr(), ...)
#   json.NewEncoder(os.Stdout), f(os.Stdout) and the like -> termsafe.Stdout()
#
# A line that holds the CLI's own escapes (a header's bold, a progress line's
# \r) is written to termsafe.Raw(termsafe.Stdout()), with every value in it
# made safe with termsafe.String first.
#
# Checked: the non-test Go files of every package of this module that
# ./cmd/cargoship builds, except internal/termsafe itself. Comments are
# ignored. os.Stdout.Fd() and os.Stderr.Fd() (a terminal check) are allowed.
# Each line ALLOWED names may use the file itself, for the reason it gives.
#
# Usage: scripts/ci/check-raw-output.sh
# Exit: 0 = clean, 1 = a raw print, 2 = usage.
set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 2

# path|text the line holds|why it may use os.Stdout or os.Stderr itself.
ALLOWED=(
  "cmd/cargoship/main.go|termsafe.Filter(os.Stderr)|main filters stderr"
  "cmd/cargoship/main.go|termsafe.Filter(os.Stdout)|main filters stdout on a terminal"
  "cmd/cargoship/main.go|cmd.NewTerminalRootCmd(os.Stdout, os.Stderr,|the root's writers"
  "cmd/cargoship/cmd/json_result.go|realStdout := os.Stdout|--json points stdout at stderr for the run"
  "cmd/cargoship/cmd/json_result.go|os.Stdout = os.Stderr|--json points stdout at stderr for the run"
  "cmd/cargoship/cmd/json_result.go|os.Stdout = realStdout|--json points stdout at stderr for the run"
  "cmd/cargoship/cmd/create_pipeline.go|realStdout := os.Stdout|--progress-format json points stdout at stderr"
  "cmd/cargoship/cmd/create_pipeline.go|os.Stdout = os.Stderr|--progress-format json points stdout at stderr"
  "cmd/cargoship/cmd/create_pipeline.go|os.Stdout = realStdout|--progress-format json points stdout at stderr"
  "cmd/cargoship/cmd/config.go|cmd.Stdout = os.Stdout|config edit runs the user's editor on the terminal"
  "cmd/cargoship/cmd/config.go|cmd.Stderr = os.Stderr|config edit runs the user's editor on the terminal"
)

module="$(go list -m 2>/dev/null)"
if [ -z "$module" ]; then
  echo "::error::could not determine module path (go list -m failed)"
  exit 2
fi
dirs="$(GOFLAGS=-mod=mod go list -deps -f '{{if not .Standard}}{{.ImportPath}} {{.Dir}}{{end}}' ./cmd/cargoship/... 2>/dev/null |
  awk -v m="$module" '$1 == m || index($1, m "/") == 1 { print $2 }')"
if [ -z "$dirs" ]; then
  echo "::error::go list -deps ./cmd/cargoship/... produced no packages of $module"
  exit 2
fi

top="$(pwd)"
violations=0
while IFS= read -r dir; do
  rel="${dir#"$top"/}"
  [ "$rel" = "internal/termsafe" ] && continue
  for file in "$dir"/*.go; do
    [ -e "$file" ] || continue
    case "$file" in *_test.go) continue ;; esac
    path="$rel/$(basename "$file")"
    # Strip a whole-line comment, and a trailing one after whitespace (so
    # the // of s3:// stays), then look for a raw print.
    while IFS= read -r hit; do
      n="${hit%%:*}"
      line="${hit#*:}"
      allowed=0
      for entry in "${ALLOWED[@]}"; do
        IFS='|' read -r apath atext _ <<<"$entry"
        if [ "$apath" = "$path" ] && [[ "$line" == *"$atext"* ]]; then
          allowed=1
          break
        fi
      done
      [ "$allowed" = 1 ] && continue
      echo "::error file=$path,line=$n::a raw print to os.Stdout or os.Stderr: $(printf '%s' "$line" | sed -E 's/^[[:space:]]+//')"
      violations=$((violations + 1))
    done < <(sed -E -e 's#^[[:space:]]*//.*$##' -e 's#[[:space:]]//.*$##' "$file" |
      grep -n -E 'fmt\.Print|os\.Std(out|err)' |
      awk '{
        line = substr($0, index($0, ":") + 1)
        gsub(/os\.Std(out|err)\.Fd\(\)/, "", line)
        if (line ~ /(^|[^A-Za-z0-9_.])(fmt\.Print(f|ln)?\(|os\.Std(out|err)([^A-Za-z0-9_]|$))/) print
      }')
  done
done <<<"$dirs"

if [ "$violations" -gt 0 ]; then
  echo
  echo "::error::$violations raw print(s) to os.Stdout or os.Stderr. Print to the command's"
  echo "writers, or to termsafe.Stdout() and termsafe.Stderr() (termsafe.Printf for fmt.Printf);"
  echo "see the top of scripts/ci/check-raw-output.sh."
  exit 1
fi

echo "no raw prints to os.Stdout or os.Stderr in the packages ./cmd/cargoship builds"
exit 0
