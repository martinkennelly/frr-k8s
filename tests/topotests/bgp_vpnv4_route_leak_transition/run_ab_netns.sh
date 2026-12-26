#!/bin/bash
# Real-vtysh A/B for the transition guard.  Run on a netns-capable host with
# pristine baseline and candidate FRR trees (both already configured/built).
#
#   BASELINE_TREE=/path/to/c25d901 CANDIDATE_TREE=/path/to/candidate \
#     ./run_ab_netns.sh 250 750
#
# The scale test prints A105_SCALE_JSON with full-walk counts and latency for
# the initial default add (-f), five -f re-entries, and five -c re-entries.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
: "${BASELINE_TREE:?set BASELINE_TREE}"
: "${CANDIDATE_TREE:?set CANDIDATE_TREE}"
OUT=${OUT:-/tmp/a105-netns-ab}
mkdir -p "$OUT"

for tree in "$BASELINE_TREE" "$CANDIDATE_TREE"; do
    mkdir -p "$tree/tests/topotests/bgp_vpnv4_route_leak_transition"
    cp -a "$HERE/." "$tree/tests/topotests/bgp_vpnv4_route_leak_transition/"
done

for size in "$@"; do
    for arm in baseline candidate; do
        if [ "$arm" = baseline ]; then
            tree=$BASELINE_TREE
        else
            tree=$CANDIDATE_TREE
        fi
        (
            cd "$tree/tests/topotests"
            A105_SCALE_VRFS=$size A105_AB_MODE=1 \
                pytest -q -s bgp_vpnv4_route_leak_transition/test_bgp_vpnv4_route_leak_scale.py
        ) | tee "$OUT/$arm-$size.log"
    done
done

# The scale test covers real vtysh -f add and -f/-c re-entry.  Run the
# child-delete test in A/B mode as well so the vtysh -c delete path is
# exercised on both arms.
for arm in baseline candidate; do
    if [ "$arm" = baseline ]; then
        tree=$BASELINE_TREE
    else
        tree=$CANDIDATE_TREE
    fi
    (
        cd "$tree/tests/topotests"
        A105_AB_MODE=1 \
            pytest -q -s \
                bgp_vpnv4_route_leak_transition/test_bgp_vpnv4_route_leak_transition.py \
                -k delete_child_c_path
    ) | tee "$OUT/$arm-delete.log"
done

grep -h "A105_SCALE_JSON" "$OUT"/*.log | sort
grep -h "A105_DELETE_JSON" "$OUT"/*-delete.log | sort
