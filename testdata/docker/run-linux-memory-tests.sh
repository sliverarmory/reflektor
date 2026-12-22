#!/usr/bin/env bash

# Run inside linux-memmod.Dockerfile's image with the current checkout mounted
# at /workspace. This suite uses generated fixtures, not the external BOF corpus.
set -euo pipefail
cd /workspace

export GOCACHE=/tmp/go-build-cache
export GOMODCACHE=/tmp/go-mod-cache
export ZIG_GLOBAL_CACHE_DIR=/tmp/zig-global-cache
export ZIG_LOCAL_CACHE_DIR=/tmp/zig-local-cache
export CC="zig cc"
export CXX="zig c++"

log_dir="${REFLEKTOR_TEST_LOG_DIR:-/tmp/reflektor-memory-tests}"
mkdir -p "${log_dir}"
echo "runtime: $(uname -a)"
go version
zig version
rustc --version

excluded='TestBuild(CSharedLibraryMatrix|RecursiveCSharedLibraryMatrix|BOFMatrix)|TestSituationalAwarenessBOFCorpus(Child)?'
bof_execution='TestLoadAndExecuteGeneratedBOF|TestLoadAndExecuteLegacyDarwinELFBOF|TestBOFLoadWithOptions|TestBOFJobs(Child)?|TestConcurrentBOFStreaming|TestSameImageBOFExecutionIsSerialized|TestCooperativeBOFStop'

for cgo_enabled in 1 0; do
  skip="${excluded}"
  if [[ "${cgo_enabled}" == 1 ]]; then
    skip="${skip}|${bof_execution}"
  else
    # Go c-shared loading requires the cgo-enabled static TLS provider.
    skip="${skip}|TestLoadGeneratedGo(LinuxSOAndCallStartW|SharedLibraryRecursiveMode)"
  fi
  log_file="${log_dir}/cgo-${cgo_enabled}.log"
  CGO_ENABLED="${cgo_enabled}" go test ./... -skip "${skip}" -count=1 -timeout 30m -v | tee "${log_file}"
  if grep -Eq '^[[:space:]]*--- SKIP:' "${log_file}"; then
    echo "unexpected skipped test in ${log_file}" >&2
    exit 1
  fi
  for test_name in TestMapELFImageBacked TestAllocateMemoryBacked TestRecursiveFreeReleasesImageBacking TestAllocateProcessExitRemovesBacking; do
    if ! grep -Fq -- "--- PASS: ${test_name} " "${log_file}"; then
      echo "required memory regression did not pass: ${test_name}" >&2
      exit 1
    fi
  done
  if [[ "$(grep -Fc -- '--- PASS: TestMapELFImageBacked ' "${log_file}")" != 2 ]]; then
    echo "both ELF backends must pass their mapping regression" >&2
    exit 1
  fi
done

case "$(go env GOARCH)" in
  386) zig_target=x86-linux-gnu ;;
  amd64) zig_target=x86_64-linux-gnu ;;
  arm64) zig_target=aarch64-linux-gnu ;;
  *) echo "unsupported CLI fixture target" >&2; exit 1 ;;
esac
cli_dir="$(mktemp -d /tmp/reflektor-memory-cli.XXXXXX)"
trap 'rm -rf "${cli_dir}"' EXIT
zig cc -target "${zig_target}" -shared -fPIC -O2 -g0 \
  -o "${cli_dir}/basic.so" testdata/c/basic.c
for cgo_enabled in 1 0; do
  CGO_ENABLED="${cgo_enabled}" go build -buildvcs=false -o "${cli_dir}/reflektor" ./cli
  marker="${cli_dir}/marker-${cgo_enabled}"
  output="$(REFLEKTOR_MARKER="${marker}" "${cli_dir}/reflektor" "${cli_dir}/basic.so" --call-export StartW)"
  if [[ "${output}" != ok || "$(cat "${marker}")" != ok ]]; then
    echo "CLI fixture failed with CGO_ENABLED=${cgo_enabled}" >&2
    exit 1
  fi
  echo "CLI fixture passed with CGO_ENABLED=${cgo_enabled}"
done

echo "Linux memory allocation, library fixtures, and CLI E2E passed with and without cgo."
