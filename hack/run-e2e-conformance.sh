#!/bin/bash

here="$(dirname "$(readlink --canonicalize "${BASH_SOURCE[0]}")")"
root="$(readlink --canonicalize "$here/..")"

GOPATH="${GOPATH:-$HOME/go}"
JUNIT_OUTPUT="${JUNIT_OUTPUT:-/tmp/artifacts}"
GINKGO_TIMEOUT="${GINKGO_TIMEOUT:-3h}"
export PATH=$PATH:$GOPATH/bin

${root}/bin/ginkgo --timeout=$GINKGO_TIMEOUT -output-dir=$JUNIT_OUTPUT --junit-report "unit_report.xml" -v "$SUITE" -- -report=$JUNIT_OUTPUT
