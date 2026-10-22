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

# Exercise image build routing without downloading dependencies or running Docker.
set -o errexit
set -o nounset
set -o pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
test_dir=$(mktemp -d)
trap 'rm -rf "${test_dir}"' EXIT
mkdir -p "${test_dir}/hack/make" "${test_dir}/bin"
cp "${repo_root}/Makefile" "${repo_root}/go.mod" "${test_dir}/"
cp "${repo_root}/hack/release.sh" "${repo_root}/hack/check-dev-go-version.sh" "${test_dir}/hack/"
cp "${repo_root}/hack/make/ldflags.txt" "${test_dir}/hack/make/"
cp -R "${repo_root}/images" "${test_dir}/images"
export TEST_LOG="${test_dir}/commands.log"
export TEST_GO_VERSION="go$(awk '$1 == "go" { print $2; exit }' "${test_dir}/go.mod")"

cat > "${test_dir}/bin/go" <<'EOF'
#!/bin/bash
echo "go ${*} toolchain=${GOTOOLCHAIN:-} os=${GOOS:-} arch=${GOARCH:-} cgo=${CGO_ENABLED:-} experiment=${GOEXPERIMENT:-} proxy=${GOPROXY:-}" >> "${TEST_LOG}"
case "$1 $2" in
  'env GOVERSION') echo "${TEST_GO_VERSION}" ;;
  'env GOPATH') echo /tmp/dev-build-test-gopath ;;
  'version ') echo "go version ${TEST_GO_VERSION} darwin/arm64" ;;
  build*)
    if [[ "${TEST_EDIT_RELEASE:-}" == true ]]; then
      printf '\n: "${IMAGE_TAG}"\n' >> hack/release.sh
    fi
    exit "${TEST_BUILD_EXIT:-0}"
    ;;
esac
EOF
cat > "${test_dir}/bin/docker" <<'EOF'
#!/bin/bash
echo "docker ${*}" >> "${TEST_LOG}"
if [[ "$1 $2" == 'image inspect' ]]; then
  exit "${TEST_RUNTIME_MISSING:-0}"
fi
if [[ "$1 $2" == 'context show' ]]; then
  echo test-context
fi
EOF
cat > "${test_dir}/bin/git" <<'EOF'
#!/bin/bash
echo test-version
EOF
chmod +x "${test_dir}/bin/"*
export PATH="${test_dir}/bin:${PATH}"
export BUILD_RELEASE_TYPE=ci DO_WINDOWS_BUILD_ENV=false
export GOPROXY=https://proxy.example.test BASE_IMAGE=example.test/base:dev
cd "${test_dir}"

function run_release() {
  : > "${TEST_LOG}"
  bash hack/release.sh "$@" > output.log 2>&1
}

function contains() {
  grep -F -- "$1" "${TEST_LOG}" > /dev/null
}

function excludes() {
  if contains "$1"; then
    echo "Unexpected command: $1" >&2
    exit 1
  fi
}

export DEV_BUILD=TRUE
run_release
[[ $(grep -c '^go build ' "${TEST_LOG}") == 2 ]]
contains 'toolchain=local os=linux arch=amd64 cgo=0 experiment=boringcrypto proxy=https://proxy.example.test'
contains 'pkg/csi/service.Version=test-version'
contains 'pkg/syncer.Version=test-version'
contains '--file images/driver/Dockerfile.dev'
contains '-f images/syncer/Dockerfile.dev'
contains 'BASE_IMAGE=example.test/base:dev'
contains '--builder test-context'
excludes 'go mod download'
excludes 'go build -a'
excludes 'windows/driver'
excludes 'docker push '
excludes 'docker manifest '

# A running build must not execute text appended to the script during compilation.
export TEST_EDIT_RELEASE=true
run_release
excludes 'docker push '
excludes 'docker manifest '
unset TEST_EDIT_RELEASE
cp "${repo_root}/hack/release.sh" hack/release.sh

excludes 'images/driver/Dockerfile '
excludes 'images/syncer/Dockerfile '
excludes 'docker image inspect'

export DEV_BUILD=true
run_release -t syncer
[[ $(grep -c '^go build ' "${TEST_LOG}") == 1 ]]
excludes './cmd/vsphere-csi'

run_release -t driver-windows
contains 'toolchain=local os=windows arch=amd64'
contains '--file images/windows/driver/Dockerfile.dev'
excludes './cmd/syncer'

export DEV_BUILD=false
run_release
contains '--file images/driver/Dockerfile '
contains '-f images/syncer/Dockerfile '
excludes 'go build'
excludes 'env GOVERSION'
excludes 'Dockerfile.dev'

# A failed compile must stop before packaging a stale binary.
export DEV_BUILD=TRUE TEST_BUILD_EXIT=1
if run_release; then
  echo 'Expected compilation failure' >&2
  exit 1
fi
excludes 'docker buildx build'
unset TEST_BUILD_EXIT

export TEST_GO_VERSION=go1.0.0
if run_release; then
  echo 'Expected Go version rejection' >&2
  exit 1
fi
excludes 'docker '
excludes 'go build'

# The Makefile must reject a mismatch before go list can download modules.
: > "${TEST_LOG}"
if make images DEV_BUILD=TRUE > output.log 2>&1; then
  echo 'Expected Makefile Go version rejection' >&2
  exit 1
fi
contains 'go env GOVERSION toolchain=local'
excludes 'go list'
excludes 'docker '

export TEST_GO_VERSION="go$(awk '$1 == "go" { print $2; exit }' go.mod)"
unset DEV_BUILD
unset BUILD_RELEASE_TYPE
: > "${TEST_LOG}"
make images DEV_BUILD=TRUE > output.log 2>&1
contains '--file images/driver/Dockerfile.dev'
contains '-f images/syncer/Dockerfile.dev'

# Numeric comparison must handle newer patches/minors/majors, and reject older
# toolchains and unrecognized development versions without downloading anything.
cat > go.mod <<'EOF'
module example.test/dev-build

go 1.26.7
EOF
for TEST_GO_VERSION in go1.26.7 go1.26.8 go1.26.10 go1.27.0 go2.0.0; do
  export TEST_GO_VERSION
  bash hack/check-dev-go-version.sh
done
for TEST_GO_VERSION in go1.26.6 go1.26 go1.25.99 go1.9.99 devel unknown; do
  export TEST_GO_VERSION
  if bash hack/check-dev-go-version.sh > output.log 2>&1; then
    echo "Expected rejection of ${TEST_GO_VERSION}" >&2
    exit 1
  fi
done

# A newer installed compiler is also accepted through the Make entry point.
export TEST_GO_VERSION=go1.27.0
: > "${TEST_LOG}"
make images DEV_BUILD=TRUE > output.log 2>&1
contains '--file images/driver/Dockerfile.dev'
excludes 'docker push '
excludes 'docker manifest '

echo 'Development image build checks passed.'
