#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""Peer/label/side-effect coverage for the transition-only re-leak guard."""

import json
import os
import sys
from functools import partial

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))

# pylint: disable=C0413
from lib import topotest
from lib.topogen import Topogen, get_topogen

pytestmark = [pytest.mark.bgpd]


def build_topo(tgen):
    tgen.add_router("r1")
    tgen.add_router("r2")
    tgen.add_link(tgen.gears["r1"], tgen.gears["r2"], "eth0", "eth0")


def setup_module(mod):
    tgen = Topogen(build_topo, mod.__name__)
    tgen.start_topology()

    for name in ("r1", "r2"):
        router = tgen.gears[name]
        router.run("/bin/bash {}/setup_peer_vrfs".format(CWD))
        router.load_frr_config(os.path.join(CWD, "{}/peer.conf".format(name)))

    tgen.start_router()


def teardown_module(mod):
    tgen = get_topogen()
    tgen.stop_topology()


def leak_count(router):
    log_path = os.path.join(router.tgen.logdir, router.name, "bgpd.log")
    try:
        with open(log_path) as log:
            return sum(
                1 for line in log if "vpn_leak_from_vrf_update_all: entry" in line
            )
    except FileNotFoundError:
        return 0


def peer_summary(router, afi):
    output = router.vtysh_cmd("show bgp {} vpn summary json".format(afi), isjson=True)
    return output.get("ipv{}Vpn".format(afi), output).get("peers", {})


def peer_established(router, afi):
    peers = peer_summary(router, afi)
    return bool(peers) and all(
        peer.get("state") == "Established" for peer in peers.values()
    )


def vpn_prefixes(router, afi):
    output = router.vtysh_cmd("show bgp {} vpn json".format(afi), isjson=True)
    routes = output.get("routes", {}).get("routeDistinguishers", {})
    prefixes = set()
    for rd_routes in routes.values():
        prefixes.update(rd_routes.keys())
    return prefixes


def json_keys(value):
    """Return every key in a decoded JSON value."""
    keys = set()
    if isinstance(value, dict):
        for key, child in value.items():
            keys.add(key)
            keys.update(json_keys(child))
    elif isinstance(value, list):
        for child in value:
            keys.update(json_keys(child))
    return keys


def strip_volatile(value):
    """Drop timestamps that legitimately change when routes are re-exported."""
    if isinstance(value, dict):
        return {
            key: strip_volatile(child)
            for key, child in value.items()
            if key != "lastUpdate"
        }
    if isinstance(value, list):
        return [strip_volatile(child) for child in value]
    return value


def rib_snapshot(router):
    commands = [
        "show bgp ipv4 vpn json",
        "show bgp ipv6 vpn json",
        "show bgp vrf DONNA ipv4 unicast json",
        "show bgp vrf DONNA ipv6 unicast json",
        "show bgp ipv4 vpn 10.0.0.0/24 json",
        "show bgp ipv4 vpn 10.0.1.0/24 json",
        "show bgp ipv6 vpn fd00:1::/64 json",
        "show bgp ipv6 vpn fd00:2::/64 json",
    ]
    return {command: router.vtysh_cmd(command, isjson=True) for command in commands}


def test_peer_sessions_and_vpn_routes():
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    for name in ("r1", "r2"):
        router = tgen.gears[name]
        for afi in ("ipv4", "ipv6"):
            test_func = partial(peer_established, router, afi)
            _, result = topotest.run_and_expect(test_func, True, count=90, wait=1)
            assert result, "{} {} VPN peer did not establish".format(name, afi)

    for afi, prefixes in (
        ("ipv4", {"10.0.0.0/24", "10.0.1.0/24"}),
        ("ipv6", {"fd00:1::/64", "fd00:2::/64"}),
    ):
        test_func = partial(
            lambda router, afi, expected: expected.issubset(vpn_prefixes(router, afi)),
            tgen.gears["r1"],
            afi,
            prefixes,
        )
        _, result = topotest.run_and_expect(test_func, True, count=90, wait=1)
        assert result, "r1 missing {} VPN routes {}".format(afi, prefixes)


def test_peer_reentry_no_flap_or_full_releak():
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before_count = leak_count(r1)
    before_peers = {
        afi: {
            peer: (data.get("state"), data.get("peerUptimeMsec", 0))
            for peer, data in peer_summary(r1, afi).items()
        }
        for afi in ("ipv4", "ipv6")
    }
    before_rib = rib_snapshot(r1)

    # The equivalence check must be non-vacuous for label/SID state.
    assert "remoteLabel" in json_keys(before_rib["show bgp ipv4 vpn 10.0.1.0/24 json"])
    assert "remoteSid" in json_keys(before_rib["show bgp ipv4 vpn 10.0.1.0/24 json"])
    assert "remoteSid" in json_keys(before_rib["show bgp ipv6 vpn fd00:2::/64 json"])

    config = os.path.join(CWD, "r1/reenter-peer-generated.conf")
    with open(config, "w") as output:
        for _ in range(5):
            output.write("router bgp 99\nexit\n")
    r1.run("vtysh -f {}".format(config))
    args = []
    for _ in range(5):
        args.extend(
            ["-c", '"configure terminal"', "-c", '"router bgp 99"', "-c", '"exit"']
        )
    r1.run("vtysh {}".format(" ".join(args)))

    after_count = leak_count(r1)
    assert after_count == before_count, "re-entry added full re-leaks: {} -> {}".format(
        before_count, after_count
    )

    for afi in ("ipv4", "ipv6"):
        after_peers = {
            peer: (data.get("state"), data.get("peerUptimeMsec", 0))
            for peer, data in peer_summary(r1, afi).items()
        }
        assert after_peers.keys() == before_peers[afi].keys()
        for peer, (state, uptime) in before_peers[afi].items():
            after_state, after_uptime = after_peers[peer]
            assert after_state == "Established", "{} peer {} flapped".format(afi, peer)
            assert after_uptime >= uptime, "{} peer {} uptime reset".format(afi, peer)
    after_rib = rib_snapshot(r1)
    assert json.dumps(strip_volatile(after_rib), sort_keys=True) == json.dumps(
        strip_volatile(before_rib), sort_keys=True
    ), "VPN/per-VRF RIB, label, or SID state changed across re-entry"
