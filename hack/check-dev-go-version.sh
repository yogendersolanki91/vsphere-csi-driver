#!/bin/bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Development builds use the installed compiler, never an auto-downloaded toolchain.
set -o errexit
set -o nounset
set -o pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
expected="go$(awk '$1 == "go" { print $2; exit }' "${repo_root}/go.mod")"
if ! actual=$(GOEXPERIMENT= GOFIPS140=off GOTOOLCHAIN=local go env GOVERSION); then
  echo "DEV_BUILD requires ${expected} or newer installed locally and available on PATH." >&2
  exit 1
fi
# Compare numeric components: for example, 1.26.10 is newer than 1.26.7.
# Reject unrecognized/development versions rather than guessing compatibility.
if ! awk -v actual="${actual#go}" -v expected="${expected#go}" '
  BEGIN {
    if (actual !~ /^[0-9]+\.[0-9]+(\.[0-9]+)?$/) exit 1
    split(actual, installed, ".")
    split(expected, required, ".")
    for (i = 1; i <= 3; i++) {
      if (installed[i] + 0 > required[i] + 0) exit 0
      if (installed[i] + 0 < required[i] + 0) exit 1
    }
    exit 0
  }'; then
  echo "DEV_BUILD requires Go ${expected#go} or newer (go.mod); found ${actual}. Install a compatible stable Go version and update PATH." >&2
  exit 1
fi
