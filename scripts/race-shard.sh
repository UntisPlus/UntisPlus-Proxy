#!/usr/bin/env bash
# Run a deterministic slice of a package's tests under the race detector.
# Every top-level Test* function belongs to exactly one shard, so the union of
# all shards is equivalent to an unsharded `go test -race` run.
set -euo pipefail

pkg=${1:?usage: race-shard.sh PACKAGE INDEX COUNT}
index=${2:?usage: race-shard.sh PACKAGE INDEX COUNT}
count=${3:?usage: race-shard.sh PACKAGE INDEX COUNT}

if ! [[ "$index" =~ ^[0-9]+$ && "$count" =~ ^[0-9]+$ ]] || [ "$count" -lt 1 ] || [ "$index" -ge "$count" ]; then
  echo "invalid shard $index of $count" >&2
  exit 2
fi

if [ "$count" -eq 1 ]; then
  exec go test -vet=off -buildvcs=false -race -count=1 -timeout=30m "$pkg"
fi

# Use -race for listing too so the compiler output is reused by the test run.
mapfile -t tests < <(go test -vet=off -buildvcs=false -race -list '^Test' "$pkg" | grep '^Test')
if [ "${#tests[@]}" -eq 0 ]; then
  echo "no tests listed for $pkg" >&2
  exit 1
fi

# Sort for reproducibility and distribute round-robin so adjacent tests from
# the same file do not cluster in one shard.
mapfile -t sorted < <(printf '%s\n' "${tests[@]}" | LC_ALL=C sort)
selected=()
for ((i = index; i < ${#sorted[@]}; i += count)); do
  selected+=("${sorted[i]}")
done
if [ "${#selected[@]}" -eq 0 ]; then
  echo "shard $index has no tests" >&2
  exit 1
fi

pattern="^($(IFS='|'; printf '%s' "${selected[*]}"))$"
echo "Shard $index/$count: ${#selected[@]} of ${#sorted[@]} tests in $pkg"
exec go test -vet=off -buildvcs=false -race -count=1 -timeout=30m -run "$pattern" "$pkg"
