#!/bin/bash

here="$(dirname "$(readlink --canonicalize "${BASH_SOURCE[0]}")")"
root="$(readlink --canonicalize "$here/..")"

GOPATH="${GOPATH:-$HOME/go}"
JUNIT_OUTPUT="${JUNIT_OUTPUT:-/tmp/artifacts}"
export PATH=$PATH:$GOPATH/bin

# GINKGO_ARGS holds extra ginkgo CLI flags, e.g. GINKGO_ARGS='--focus=DRA --fail-fast'.
# noglob keeps a regex such as --focus=[A-Z]* from being expanded into file names.
set -o noglob
${root}/bin/ginkgo --timeout=3h -output-dir=$JUNIT_OUTPUT --junit-report "unit_report.xml" -v $GINKGO_ARGS "$SUITE" -- -report=$JUNIT_OUTPUT
