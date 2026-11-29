#!/usr/bin/env bash
# Lints, checks compatibility and generates the ipcam contract (spec 7.4,
# CTR-02, CTR-03). Run from anywhere; it works in ipcam/contract.
#
#   gen-contract.sh          lint, breaking (when BUF_AGAINST is set), generate
#   gen-contract.sh --check  the same, then fail if generation changed a file
#
# BUF_AGAINST is a git ref (for example origin/main). The breaking check runs
# only when that ref already holds ipcam/contract/proto.
set -euo pipefail
# A failed step exits 1, whatever its own code (buf exits 100 on findings).
trap 'exit 1' ERR

check=0
case "${1:-}" in
  --check) check=1 ;;
  '') ;;
  *) echo "usage: gen-contract.sh [--check]" >&2; exit 2 ;;
esac

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ipcam="$(cd "${here}/../.." && pwd)"
cd "${ipcam}/contract"
# The tools live in their own module (tools/contract/go.mod), outside go.work:
# buf's dependencies conflict with golangci-lint's in tools/go.mod.
bin="${ipcam}/.cache/contract-bin"
mkdir -p "${bin}"
GOWORK=off go -C "${ipcam}/tools/contract" build -o "${bin}/" \
  github.com/bufbuild/buf/cmd/buf \
  google.golang.org/protobuf/cmd/protoc-gen-go \
  connectrpc.com/connect/cmd/protoc-gen-connect-go
export PATH="${bin}:${PATH}"
buf=(buf)

if [[ ! -x ../apps/packages/api/node_modules/.bin/protoc-gen-es ]]; then
  echo "gen-contract: run pnpm install first (protoc-gen-es is missing)" >&2
  exit 1
fi

echo "gen-contract: buf lint"
"${buf[@]}" lint

if [[ -n "${BUF_AGAINST:-}" ]]; then
  repo="$(git rev-parse --show-toplevel)"
  if git -C "${repo}" cat-file -e "${BUF_AGAINST}:ipcam/contract/proto" 2>/dev/null; then
    echo "gen-contract: buf breaking against ${BUF_AGAINST}"
    "${buf[@]}" breaking --against "${repo}/.git#ref=${BUF_AGAINST},subdir=ipcam/contract"
  else
    echo "gen-contract: ${BUF_AGAINST} has no contract yet; breaking check skipped"
  fi
fi

echo "gen-contract: buf generate"
# Remove only generated files, so a file of a removed .proto disappears;
# hand-written tests next to them stay.
find gen/go -name '*.pb.go' -delete -o -name '*.connect.go' -delete
[[ -d ../apps/packages/api/src/gen ]] && find ../apps/packages/api/src/gen -name '*_pb.ts' -delete
"${buf[@]}" generate --path proto/ipcam

if [[ "${check}" == 1 ]]; then
  changed="$(git status --porcelain -- gen/go ../apps/packages/api/src/gen)"
  if [[ -n "${changed}" ]]; then
    echo "gen-contract: the generated code is not up to date; run tools/scripts/gen-contract.sh and commit:" >&2
    echo "${changed}" >&2
    exit 1
  fi
fi
echo "gen-contract: ok"
