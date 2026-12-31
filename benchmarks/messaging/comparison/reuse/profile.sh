#!/usr/bin/env bash
set -euo pipefail
binary=$1
dest=$2
reports=${3:-reuse/profiles}
mkdir -p "$reports"
for size in 128 65536; do
    file=$dest-$size
    WEGO_PROFILE_SIZE=$size WEGO_PROFILE_WORKERS=128 "$binary" -test.run='^TestMemoryProfile$' \
      -test.cpuprofile="$file.cpu" -test.memprofile="$file.mem" -test.mutexprofile="$file.mutex" \
      -test.mutexprofilefraction=10 -test.blockprofile="$file.block" -test.blockprofilerate=100000
    for metric in cpu alloc_space alloc_objects mutex block; do
        kind=$metric
        if [[ $kind == alloc_* ]]; then kind=mem; fi
        opts=()
        if [[ $kind == mem ]]; then opts+=("-$metric"); fi
        go tool pprof -top -nodecount=15 "${opts[@]}" "$binary" "$file.$kind" > "$reports/$(basename "$file")-$metric.txt"
    done
done
