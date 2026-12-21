#!/bin/sh
# Print the Go packages in CI test shard INDEX of TOTAL (1-based).
#
# Every package `go list ./...` returns lands in exactly one shard, so a new
# package is never skipped. Shards are balanced by the measured times in
# scripts/test-weights.txt (longest first, each into the lightest shard); a
# package missing from that file weighs 5.
#
#   scripts/test-shard.sh 2 3          packages of shard 2 of 3
#   scripts/test-shard.sh --all 3      every shard, with its total weight
#   scripts/test-shard.sh --weights    weights from a `go test` log on stdin
set -eu
here=$(dirname "$0")
mod=$(go list -m)

if [ "${1:-}" = "--weights" ]; then
	grep -oE "ok[[:space:]]+$mod/[^[:space:]]+[[:space:]]+[0-9.]+s" |
		awk -v m="$mod/" '{sub(m, "", $2); sub(/s$/, "", $3); printf "%s %d\n", $2, $3 + 0.5}' |
		sort -k2,2nr
	exit 0
fi

all=0
if [ "${1:-}" = "--all" ]; then all=1; shift; index=0; else index=${1:?index}; shift; fi
total=${1:?total}

go list ./... | awk -v m="$mod/" -v w="$here/test-weights.txt" -v n="$total" -v want="$index" -v all="$all" '
BEGIN {
	while ((getline line < w) > 0) { if (line ~ /^#/ || line == "") continue; split(line, f, " "); weight[f[1]] = f[2] }
}
{
	rel = $0; sub("^" m, "", rel); if (rel == $0) rel = "."
	pkg[++np] = $0; wt[np] = (rel in weight) ? weight[rel] : 5
}
END {
	# Longest first (ties by name, so the split is stable), each into the lightest shard.
	for (i = 1; i <= np; i++) order[i] = i
	for (i = 2; i <= np; i++) { k = order[i]; j = i - 1
		while (j >= 1 && (wt[order[j]] < wt[k] || (wt[order[j]] == wt[k] && pkg[order[j]] > pkg[k]))) { order[j+1] = order[j]; j-- }
		order[j+1] = k }
	for (s = 1; s <= n; s++) load[s] = 0
	for (i = 1; i <= np; i++) { k = order[i]; best = 1
		for (s = 2; s <= n; s++) if (load[s] < load[best]) best = s
		load[best] += wt[k]; shard[k] = best }
	for (i = 1; i <= np; i++) { k = order[i]
		if (all) printf "%d %s\n", shard[k], pkg[k]; else if (shard[k] == want) print pkg[k] }
	if (all) for (s = 1; s <= n; s++) printf "shard %d weight %d\n", s, load[s] > "/dev/stderr"
}'
