#!/bin/bash
# Copyright 2024 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

#
# Build script that will get the module dependencies and build Linux and
# Windows binaries. The google_cloud_sap_agent binary will be built into
# the buildoutput/ dir.
#

# Use the following command to build the sapagent if there are outstanding protocol
# buffer changes in the protos directory:
#
# ./build.sh -c
#

set -exu

POSITIONAL_ARGS=()
COMPILE_PROTOS="FALSE"

while [[ $# -gt 0 ]]; do
  case $1 in
    -c|--compileprotos)
      COMPILE_PROTOS="TRUE"
      shift # past argument
      ;;
    -*|--*)
      echo "Unknown option $1"
      exit 1
      ;;
    *)
      POSITIONAL_ARGS+=("$1") # save positional arg
      shift # past argument
      ;;
  esac
done

echo "Starting the build process for the SAP Agent..."

if [ "${COMPILE_PROTOS}" == "TRUE" ] && [ ! -d "workloadagentplatform" ]; then
  echo "**************  Adding the workloadagent submodule"
    git submodule add https://github.com/GoogleCloudPlatform/workloadagentplatform
    cd workloadagentplatform
    # this is the hash of the workloadagentplatform submodule
    # get the hash by running: go list -m -json github.com/GoogleCloudPlatform/workloadagentplatform@main
    git checkout f1305de549a8d00392f0dbd89bd438ef1b5361d3
    cd ..
    # replace the proto imports in the platform that reference the platform
    find workloadagentplatform/sharedprotos -type f -exec sed -i 's|"sharedprotos|"workloadagentplatform/sharedprotos|g' {} +
fi

TMP_DIR="$(mktemp -d)"
cleanup() {
  chmod -fR u+rwx "${TMP_DIR}" || :
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

echo "**************  Getting go 1.25.8"
GO_ARCHIVE="${TMP_DIR}/go1.25.8.linux-amd64.tar.gz"
curl -fsSLo "${GO_ARCHIVE}" https://go.dev/dl/go1.25.8.linux-amd64.tar.gz
# Verify against official Go 1.25.8 SHA-256 from https://go.dev/dl/ (update alongside version bumps).
echo "ceb5e041bbc3893846bd1614d76cb4681c91dadee579426cf21a63f2d7e03be6  ${GO_ARCHIVE}" | sha256sum -c -
tar -C "${TMP_DIR}" -xzf "${GO_ARCHIVE}"

export GOROOT="${TMP_DIR}/go"
export GOPATH="${TMP_DIR}/gopath"
mkdir -p "${GOPATH}"
mkdir -p "${GOROOT}/.cache"
mkdir -p "${GOROOT}/pkg/mod"
export GOMODCACHE="${GOROOT}/pkg/mod"
export GOCACHE="${GOROOT}/.cache"
export GOBIN="${GOROOT}/bin"

PATH="${GOBIN}:${GOROOT}/packages/bin:${PATH}"

if [ "${COMPILE_PROTOS}" == "TRUE" ]; then
  echo "**************  Getting protoc 28.2"
  pb_rel="https://github.com/protocolbuffers/protobuf/releases"
  pb_archive="${TMP_DIR}/protoc-28.2-linux-x86_64.zip"
  pb_dest="${TMP_DIR}/protobuf"
  curl -fsSLo "${pb_archive}" "${pb_rel}/download/v28.2/protoc-28.2-linux-x86_64.zip"
  # Verify against official protoc 28.2 SHA-256 (update alongside version bumps).
  echo "2febfd42b59ce93a28eb789019a470a3dd0449619bc04f84dad1333da261dec1  ${pb_archive}" | sha256sum -c -
  mkdir -p "${pb_dest}"
  if command -v unzip >/dev/null 2>&1; then
    unzip -q "${pb_archive}" -d "${pb_dest}"
  else
    python3 -m zipfile -e "${pb_archive}" "${pb_dest}"
    chmod u+x "${pb_dest}/bin/protoc"
  fi
  PATH="${pb_dest}/bin:${PATH}"

  go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11

  echo "**************  Compiling protobufs"
  protoc --go_opt=paths=source_relative protos/**/*.proto workloadagentplatform/sharedprotos/**/*.proto --go_out=.
fi

mkdir -p buildoutput
echo "**************  Generating the latest go.mod and go.sum dependencies"
cp go.mod go.mod.orig
cp go.sum go.sum.orig
go clean -modcache
go mod tidy
mv go.mod buildoutput/go.mod.latest
mv go.sum buildoutput/go.sum.latest
mv go.mod.orig go.mod
mv go.sum.orig go.sum

echo "**************  Getting the repo module dependencies using go mod vendor"
go clean -modcache
go mod vendor

echo "**************  Running all tests"
go test ./...

pushd cmd
echo "**************  Building Linux binary"
env GOOS=linux GOARCH=amd64 go build -mod=vendor -v -o ../buildoutput/google_cloud_sap_agent

echo "**************  Building Windows binary"
env GOOS=windows GOARCH=amd64 go build -mod=vendor -v -o ../buildoutput/google_cloud_sap_agent.exe
popd

echo "**************  Finished building the SAP Agent, the binaries and latest go.mod/go.sum are available in the buildoutput directory"
