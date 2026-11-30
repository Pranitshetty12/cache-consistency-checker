#!/usr/bin/env bash
# Check the development corpus: every buggy app must be found and every fixed app must show
# nothing, with every strategy. Usage: scripts/corpus.sh [runs]. Needs bin/ and the servers.
set -u
runs=${1:-400}
bad=0
for strategy in random pct exhaustive; do
  for app in stale_fill delete_before_commit crash_invalidation partial_multi_key write_through_overwrite expired_lock negative_caching delayed_double_delete; do
    for variant in buggy fixed; do
      want=0; [ $variant = buggy ] && want=1
      out=$(bin/ccc check -scenario corpus/scenarios/$app.yaml -strategy $strategy -runs "$runs" -confirm 3 -reuse-app -- bin/corpusapp -app $app -variant $variant)
      got=$?
      line=$(echo "$out" | grep -E 'schedules run|shrunk from' | tr '\n' ' ')
      mark=ok; [ $got = $want ] || { mark=MISMATCH; bad=$((bad+1)); line="$line $(echo "$out" | sed -n '1p;4,6p' | tr '\n' ' ')"; }
      printf '%-8s %-11s %-24s %-6s exit %s  %s\n' $mark $strategy $app $variant $got "$line"
    done
  done
done
echo "$bad mismatches"
exit 0
