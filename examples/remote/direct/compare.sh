#!/usr/bin/env bash
# From the repository root. Keep binaries, logs and profiles outside the repo.
set -euo pipefail
export GOMAXPROCS=4
out=$(mktemp -d "${TMPDIR:-/tmp}/wego-compare.XXXXXXXX")
echo "$out"
go test -c -o "$out/orders.test" ./examples/remote
cd "$out"
echo 'round,path,scenario,calls,ns_op,gc_kop,gc_us_op,bytes_op,allocs_op' > throughput.csv
echo 'round,path,scenario,calls,p50_ns,p95_ns,p99_ns' > latency.csv
echo 'path,calls,live_bytes,goroutines,fd,dials,open' > retention.csv
echo 'round,path,scenario,experiment' > failures.csv

bench=(-test.v -test.run='^$' -test.bench='^BenchmarkTransportCompare$' -test.benchmem)
for round in {1..6}; do
    export WEGO_COMPARE=direct
    for scenario in Simple Large Multi Unique Parallel; do
        export WEGO_SCENARIO=$scenario
        key="$round,direct,$scenario"
        echo "$key"
        if ./orders.test "${bench[@]}" -test.benchtime=1s > "$key.bench" 2>&1 &&
            awk -v k="$key" '$4=="ns/op" && $12=="allocs/op" {print k","$2","$3","$5","$7","$9","$11; ok=1} END{exit !ok}' "$key.bench" >> throughput.csv; then
            :
        else
            echo "$key,throughput" >> failures.csv
        fi
        if ./orders.test -test.v -test.run='^TestTransportLatency$' > "$key.latency" 2>&1 &&
            awk -F 'latency,' -v k="$key" 'NF==2{print k","$2; ok=1} END{exit !ok}' "$key.latency" >> latency.csv; then
            :
        else
            echo "$key,latency" >> failures.csv
        fi
    done
done

path=direct
./orders.test -test.v -test.run='^TestTransportRetention$' > "$path.retention" 2>&1
awk -F 'retention,' -v k="$path" 'NF==2{print k","$2}' "$path.retention" >> retention.csv
for scenario in Simple Multi; do
    export WEGO_SCENARIO=$scenario
    key="$path.$scenario"
    ./orders.test "${bench[@]}" -test.benchtime=2s -test.cpuprofile="$key.cpu" -test.memprofile="$key.mem" > "$key.profile" 2>&1
    go tool pprof -top -nodecount=20 orders.test "$key.cpu" > "$key.cpu.txt"
    go tool pprof -top -alloc_space -nodecount=20 orders.test "$key.mem" > "$key.alloc.txt"
done
./orders.test -test.run='^$' -test.bench='^BenchmarkDirectPayload$' -test.benchmem -test.benchtime=500ms -test.count=3 > payload.log 2>&1
awk 'BEGIN{print "codec,bytes,calls,ns_op,MB_s,bytes_op,allocs_op"} /^BenchmarkDirectPayload\// {split($1,a,"/");sub(/-.*/,"",a[3]); print a[2]","a[3]","$2","$3","$5","$7","$9}' payload.log > payload.csv
test "$(wc -l < failures.csv)" -eq 1
echo 'profile,flat_percent,cumulative_percent,function' > profiles.csv
for profile in *.cpu.txt *.alloc.txt; do
    awk -v name="${profile%.txt}" '/flat  flat%/{start=1;next} start && NF>=6 {gsub(/%/,""); print name","$2","$5","$6; if(++n==3)exit}' "$profile" >> profiles.csv
done
