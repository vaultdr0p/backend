#!/usr/bin/env bash
# Runs govulncheck on the Go module and fails on any vulnerability that our code
# reaches, unless its ID is listed, with a justification, in .govulncheck-ignore.
# Requires govulncheck and jq on PATH:
#   go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

ignore_file=.govulncheck-ignore
report=$(mktemp)
trap 'rm -f "$report"' EXIT

govulncheck -version
govulncheck -format json ./... >"$report"

ignored=$(sed -e 's/#.*//' -e 's/[[:space:]]//g' "$ignore_file" | grep -v '^$' | sort -u || true)
# A finding whose trace starts at a function is one our code actually calls;
# module- and package-level findings are informational only.
reachable=$(jq -r 'select(.finding and .finding.trace[0].function) | .finding.osv' "$report" | sort -u)

failed=0
for id in $reachable; do
  details=$(jq -r --arg id "$id" 'select(.finding.osv == $id and .finding.trace[0].function)
    | "\(.finding.trace[0].module)@\(.finding.trace[0].version), fixed in \(.finding.fixed_version // "no release yet")"' \
    "$report" | head -n1)
  if grep -qx "$id" <<<"$ignored"; then
    echo "ignored: $id ($details), accepted in $ignore_file"
  else
    echo "VULNERABLE: $id ($details) https://pkg.go.dev/vuln/$id"
    failed=1
  fi
done

for id in $ignored; do
  if ! grep -qx "$id" <<<"$reachable"; then
    echo "::warning::$id in $ignore_file is no longer reported; remove the entry."
  fi
done

if [ "$failed" -ne 0 ]; then
  echo "Reachable vulnerabilities found. Upgrade the module, or, if no fix exists or it is unreachable, document it in $ignore_file."
  exit 1
fi
echo "govulncheck: no unaccepted reachable vulnerabilities."
