#!/usr/bin/env bash
# Regenerate or verify the hash-pinned Python lock files for the aligner and
# yamnet-detector sidecars. This is the single copy of the per-lock resolution
# recipes: deploy/aligner/README.md, deploy/yamnet-detector/README.md, the lock
# headers, ci.yml, dependabot-auto-approve.yml and
# dependabot-sidecar-locks.yml all call this script.
#
# Usage:
#   scripts/regenerate-sidecar-locks.sh [options] [sidecar-dir...]
#
# sidecar-dir is a path to deploy/aligner or deploy/yamnet-detector (relative
# to the current directory). With none, both directories are processed.
#
# Options:
#   --check                 Verify each lock against its own recorded
#                           `# Generated: --exclude-newer <RFC3339>` cutoff.
#                           Exits nonzero if a lock is stale or lacks exactly
#                           one Generated header line.
#   --exclude-newer <time>  Regeneration cutoff passed to uv (RFC3339 UTC).
#                           Default: the current UTC time at script start, so
#                           a freshly released Dependabot bump is admitted.
#                           Written into each regenerated lock's Generated line.
#   -h, --help              Show this help.
#
# Environment:
#   UV=/path/to/uv   uv binary to use (default: uv on PATH). Must match the
#                    uv==X pin in this script's repository's
#                    .github/aligner-lock-tools.txt.
#
# Regeneration rules:
#   - Each lock is resolved from its .in source with the pinned uv version.
#   - Header rule: the leading run of blank or `#` lines is the hand-written
#     header; the requirement body starts at the first other line.
#   - The body is compared from that first requirement line through EOF.
#     When it is unchanged AND the committed Generated cutoff still reproduces
#     it, the lock file is left byte-for-byte untouched (idempotence: repeated
#     workflow runs push nothing). When it changed, or when the header no
#     longer reproduces the body (for example Dependabot edited the lock in
#     place at an older cutoff, or the header has no Generated line), the
#     header is preserved verbatim except that its old Generated line and any
#     immediately following comment continuation lines are replaced with one
#     canonical `# Generated: --exclude-newer <cutoff>` line, followed by the
#     freshly resolved body. All locks in every selected directory are
#     resolved and staged before any file is written, so a resolve failure
#     never leaves a partial regeneration behind.
#
# Check rules:
#   - The cutoff comes from each lock's own Generated line; the hand-written
#     header is skipped in the comparison. Resolution only, nothing installed.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd -P)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd -P)"
TOOLS_FILE="$REPO_ROOT/.github/aligner-lock-tools.txt"

CPU_INDEX="https://download.pytorch.org/whl/cpu"
CUDA_INDEX="https://download.pytorch.org/whl/cu132"
ALIGNER_BINARY_FLAGS=(--only-binary :all: --no-binary demucs --no-binary antlr4-python3-runtime)

usage() {
  sed -n '2,49p' "$0" | sed -E 's/^# ?//'
}

mode=regen
cutoff=""
dir_args=()

while [ "$#" -gt 0 ]; do
  case "$1" in
    --check)
      mode=check
      shift
      ;;
    --exclude-newer)
      if [ "$#" -lt 2 ]; then
        echo "error: --exclude-newer needs an RFC3339 timestamp" >&2
        exit 2
      fi
      cutoff="$2"
      shift 2
      ;;
    --exclude-newer=*)
      cutoff="${1#*=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      while [ "$#" -gt 0 ]; do
        dir_args+=("$1")
        shift
      done
      ;;
    -*)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      dir_args+=("$1")
      shift
      ;;
  esac
done

if [ "$mode" = check ] && [ -n "$cutoff" ]; then
  echo "error: --exclude-newer cannot be combined with --check (check reads each lock's own Generated cutoff)" >&2
  exit 2
fi

if [ "${#dir_args[@]}" -eq 0 ]; then
  dir_args=(deploy/aligner deploy/yamnet-detector)
fi

sidecar_dirs=()
sidecar_kinds=()
for arg in "${dir_args[@]}"; do
  if [ ! -d "$arg" ]; then
    echo "error: sidecar directory not found: $arg" >&2
    exit 2
  fi
  abs="$(cd "$arg" && pwd -P)"
  case "$abs" in
    */deploy/aligner) kind=aligner ;;
    */deploy/yamnet-detector) kind=yamnet-detector ;;
    *)
      echo "error: $arg is not deploy/aligner or deploy/yamnet-detector" >&2
      exit 2
      ;;
  esac
  duplicate=0
  for existing in "${sidecar_dirs[@]}"; do
    if [ "$existing" = "$abs" ]; then
      duplicate=1
      break
    fi
  done
  if [ "$duplicate" -eq 0 ]; then
    sidecar_dirs+=("$abs")
    sidecar_kinds+=("$kind")
  fi
done

if [ ! -f "$TOOLS_FILE" ]; then
  echo "error: pinned uv file not found: $TOOLS_FILE" >&2
  exit 2
fi
pinned_uv="$(sed -n -E 's/^uv==([^ ]+).*/\1/p' "$TOOLS_FILE" | head -n 1)"
if [ -z "$pinned_uv" ]; then
  echo "error: could not parse uv==<version> from $TOOLS_FILE" >&2
  exit 2
fi

UV="${UV:-uv}"
if ! command -v "$UV" >/dev/null 2>&1; then
  echo "error: uv not found ($UV). Install the hash-pinned uv with:" >&2
  echo "  pip install --require-hashes -r .github/aligner-lock-tools.txt" >&2
  echo "or set UV=/path/to/uv" >&2
  exit 2
fi
if ! uv_out="$("$UV" --version 2>/dev/null)"; then
  echo "error: could not run $UV --version" >&2
  exit 2
fi
uv_version="$(printf '%s\n' "$uv_out" | awk 'NR == 1 { print $2 }')"
if [ "$uv_version" != "$pinned_uv" ]; then
  echo "error: $UV reports uv $uv_version, but .github/aligner-lock-tools.txt pins uv==$pinned_uv" >&2
  echo "uv output format affects lock bytes, so the versions must match exactly." >&2
  echo "Install with: pip install --require-hashes -r .github/aligner-lock-tools.txt" >&2
  echo "or set UV=/path/to/uv==$pinned_uv" >&2
  exit 2
fi

if [ "$mode" = regen ] && [ -z "$cutoff" ]; then
  cutoff="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
fi
if [ "$mode" = regen ]; then
  case "$cutoff" in
    *[[:space:]]*|"")
      echo "error: invalid --exclude-newer timestamp: '$cutoff'" >&2
      exit 2
      ;;
  esac
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

strip_header() {
  awk 'started || ($0 != "" && $0 !~ /^#/) { started = 1; print }' "$1" > "$2"
}

extract_header() {
  awk '!started { if ($0 != "" && $0 !~ /^#/) { started = 1; exit } print }' "$1" > "$2"
}

strip_generated_block() {
  awk '
    skip && /^#/ { next }
    skip { skip = 0 }
    /^# Generated:/ { skip = 1; next }
    { print }
  ' "$1" > "$2"
}

header_cutoffs() {
  sed -n -E 's/^# Generated: --exclude-newer ([^ ]+).*/\1/p' "$1"
}

pins() {
  { grep -E '^[A-Za-z0-9][A-Za-z0-9._-]*==' "$1" || true; } | sed -E 's/ .*//' | sort -u
}

lock_specs() {
  case "$1" in
    aligner)
      LOCK_FILES=(requirements-linux-amd64.txt requirements-linux-arm64.txt requirements-linux-amd64-cuda.txt requirements-test.txt)
      LOCK_SRCS=(requirements.in requirements.in requirements-cuda.in requirements-test.in)
      ;;
    yamnet-detector)
      LOCK_FILES=(requirements.txt requirements-test.txt)
      LOCK_SRCS=(requirements.in requirements-test.in)
      ;;
    *)
      echo "internal error: unknown sidecar kind: $1" >&2
      return 2
      ;;
  esac
}

run_compile() {
  local kind="$1" dir="$2" lock="$3" src="$4" at="$5" out="$6"
  local -a args
  args=(pip compile --quiet --generate-hashes --no-header --no-emit-index-url --exclude-newer "$at")
  case "$kind" in
    aligner)
      args+=(--python-version 3.14)
      case "$lock" in
        requirements-linux-amd64.txt)
          args+=(--python-platform x86_64-manylinux_2_28 --extra-index-url "$CPU_INDEX" \
            --index-strategy unsafe-best-match "${ALIGNER_BINARY_FLAGS[@]}")
          ;;
        requirements-linux-arm64.txt)
          args+=(--python-platform aarch64-manylinux_2_28 --extra-index-url "$CPU_INDEX" \
            --index-strategy unsafe-best-match "${ALIGNER_BINARY_FLAGS[@]}")
          ;;
        requirements-linux-amd64-cuda.txt)
          args+=(--python-platform x86_64-manylinux_2_28 --extra-index-url "$CUDA_INDEX" \
            --index-strategy unsafe-best-match "${ALIGNER_BINARY_FLAGS[@]}")
          ;;
        requirements-test.txt)
          args+=(--python-platform x86_64-manylinux_2_28)
          ;;
        *)
          echo "internal error: no recipe for aligner lock $lock" >&2
          return 2
          ;;
      esac
      ;;
    yamnet-detector)
      args+=(--python-version 3.13 --python-platform x86_64-manylinux_2_28)
      ;;
  esac
  args+=("$src" -o "$out")
  (cd "$dir" && "$UV" "${args[@]}")
}

report_mismatch() {
  local committed="$1" lock="$2" src="$3" at="$4" committed_body="$5" fresh_body="$6" fresh_full="$7"
  local only_committed only_fresh
  pins "$committed_body" > "$fresh_body.cpins"
  pins "$fresh_full" > "$fresh_body.fpins"
  only_committed="$(comm -23 "$fresh_body.cpins" "$fresh_body.fpins" | paste -sd' ' -)"
  only_fresh="$(comm -13 "$fresh_body.cpins" "$fresh_body.fpins" | paste -sd' ' -)"
  diff -u --label "$lock (committed)" --label "$lock (regenerated)" \
    "$committed_body" "$fresh_body" | head -n 200 || true
  echo "::error file=$committed::$lock does not match a fresh resolution of $src at exclude-newer $at. Committed-only pins: ${only_committed:-none}. Resolver's pins: ${only_fresh:-none} (if both are none, only hashes/annotations differ). Never edit this lock by hand: run scripts/regenerate-sidecar-locks.sh on this directory to regenerate it and record the new cutoff in its header."
}

staged_files=()
target_files=()
failed=0

for idx in "${!sidecar_dirs[@]}"; do
  dir="${sidecar_dirs[$idx]}"
  kind="${sidecar_kinds[$idx]}"
  lock_specs "$kind"
  workdir="$tmp/sidecar-$idx"
  mkdir -p "$workdir"

  for lock_idx in "${!LOCK_FILES[@]}"; do
    lock="${LOCK_FILES[$lock_idx]}"
    src="${LOCK_SRCS[$lock_idx]}"
    committed="$dir/$lock"

    if [ ! -f "$committed" ]; then
      echo "::error file=$committed::missing lock file $lock"
      if [ "$mode" = check ]; then
        failed=1
        continue
      fi
      exit 1
    fi

    if [ "$mode" = check ]; then
      cutoff_count="$(header_cutoffs "$committed" | grep -c . || true)"
      if [ "$cutoff_count" -ne 1 ]; then
        echo "::error file=$committed::expected exactly one '# Generated: --exclude-newer <date>' header line in $lock; cannot reproduce its resolution"
        failed=1
        continue
      fi
      lock_cutoff="$(header_cutoffs "$committed" | sed -n '1p')"
      fresh_full="$workdir/$lock.fresh"
      if ! run_compile "$kind" "$dir" "$lock" "$src" "$lock_cutoff" "$fresh_full"; then
        echo "::error file=$committed::uv could not resolve $src (exclude-newer $lock_cutoff) -- see output above"
        failed=1
        continue
      fi
      strip_header "$committed" "$workdir/$lock.committed"
      strip_header "$fresh_full" "$workdir/$lock.freshbody"
      if [ ! -s "$workdir/$lock.committed" ] || [ ! -s "$workdir/$lock.freshbody" ]; then
        echo "::error file=$committed::no requirement lines found after stripping the header of $lock"
        failed=1
        continue
      fi
      if cmp -s "$workdir/$lock.committed" "$workdir/$lock.freshbody"; then
        echo "$lock: fresh (matches $src resolved at $lock_cutoff)"
      else
        report_mismatch "$committed" "$lock" "$src" "$lock_cutoff" \
          "$workdir/$lock.committed" "$workdir/$lock.freshbody" "$fresh_full"
        failed=1
      fi
      continue
    fi

    fresh_full="$workdir/$lock.fresh"
    if ! run_compile "$kind" "$dir" "$lock" "$src" "$cutoff" "$fresh_full"; then
      echo "::error file=$committed::uv could not resolve $src (exclude-newer $cutoff) -- see output above"
      exit 1
    fi
    strip_header "$committed" "$workdir/$lock.committed"
    strip_header "$fresh_full" "$workdir/$lock.freshbody"
    if [ ! -s "$workdir/$lock.committed" ] || [ ! -s "$workdir/$lock.freshbody" ]; then
      echo "::error file=$committed::no requirement lines found after stripping the header of $lock"
      exit 1
    fi

    unchanged=0
    if cmp -s "$workdir/$lock.committed" "$workdir/$lock.freshbody"; then
      cutoff_count="$(header_cutoffs "$committed" | grep -c . || true)"
      if [ "$cutoff_count" -eq 1 ]; then
        recorded="$(header_cutoffs "$committed" | sed -n '1p')"
        if [ "$recorded" = "$cutoff" ]; then
          unchanged=1
        elif run_compile "$kind" "$dir" "$lock" "$src" "$recorded" "$workdir/$lock.at-recorded" >/dev/null 2>&1; then
          strip_header "$workdir/$lock.at-recorded" "$workdir/$lock.at-recorded.body"
          if [ -s "$workdir/$lock.at-recorded.body" ] && cmp -s "$workdir/$lock.committed" "$workdir/$lock.at-recorded.body"; then
            unchanged=1
          fi
        fi
      fi
    fi

    if [ "$unchanged" -eq 1 ]; then
      echo "$lock: unchanged"
      continue
    fi

    extract_header "$committed" "$workdir/$lock.header"
    strip_generated_block "$workdir/$lock.header" "$workdir/$lock.header.clean"
    new_lock="$workdir/$lock.new"
    cp "$workdir/$lock.header.clean" "$new_lock"
    printf '# Generated: --exclude-newer %s\n' "$cutoff" >> "$new_lock"
    cat "$fresh_full" >> "$new_lock"

    if cmp -s "$new_lock" "$committed"; then
      echo "$lock: unchanged"
      continue
    fi
    staged_files+=("$new_lock")
    target_files+=("$committed")
    echo "$lock: staged regeneration at --exclude-newer $cutoff"
  done
done

if [ "$mode" = check ]; then
  exit "$failed"
fi

if [ "${#staged_files[@]}" -eq 0 ]; then
  echo "No sidecar lock changes at --exclude-newer $cutoff."
  exit 0
fi

for idx in "${!staged_files[@]}"; do
  cp "${staged_files[$idx]}" "${target_files[$idx]}"
  echo "regenerated ${target_files[$idx]}"
done
