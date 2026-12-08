#!/usr/bin/env bash
# Print every Go fuzz target as a JSON array for a job matrix:
#   [{"pkg":"./smpp","name":"FuzzDecodePDU"}, ...]
set -euo pipefail
{ grep -rE --include='*_test.go' '^func Fuzz[A-Za-z0-9_]*\(f \*testing\.F\)' . || true; } \
  | sed -E 's#^(.*)/[^/]*_test\.go:func (Fuzz[A-Za-z0-9_]*).*#{"pkg":"\1","name":"\2"}#' \
  | sort | paste -sd, - | sed 's/^/[/; s/$/]/'
