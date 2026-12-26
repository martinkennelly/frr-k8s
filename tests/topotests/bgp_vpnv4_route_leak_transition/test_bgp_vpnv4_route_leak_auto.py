#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""
Test the AUTO-VRF/hidden-default transition of the full re-leak guard.

The config uses "import vrf EVA" before any default instance exists.  That
auto-creates a hidden default instance and an AUTO VRF.  Configuring the
real default instance must unhide it and perform the deferred full
re-leak for the non-AUTO VRF only; later re-entry must not repeat it.
Explicitly configuring EVA then adopts the AUTO VRF, and removing/re-adding
the import recreates the AUTO state.
"""

import os
import sys

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))

# pylint: disable=C0413
from lib import topotest
from lib.topogen import Topogen, get_topogen

pytestmark = [pytest.mark.bgpd]


def build_topo(tgen):
    tgen.add_router("r1")


def setup_module(mod):
    tgen = Topogen(build_topo, mod.__name__)
    tgen.start_topology()

    r1 = tgen.gears["r1"]
    r1.run("/bin/bash {}/setup_vrfs".format(CWD))
    r1.load_frr_config(os.path.join(CWD, "r1/frr-auto.conf"))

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


def leak_entries(router):
    log_path = os.path.join(router.tgen.logdir, router.name, "bgpd.log")
    try:
        with open(log_path) as log:
            return [
                line
                for line in log
                if "vpn_leak_from_vrf_update_all: entry" in line
            ]
    except FileNotFoundError:
        return []


def vpn_prefixes(router, afi):
    output = router.vtysh_cmd("show bgp {} vpn json".format(afi), isjson=True)
    routes = output.get("routes", {}).get("routeDistinguishers", {})
    prefixes = set()
    for rd_routes in routes.values():
        prefixes.update(rd_routes.keys())
    return prefixes


def hidden_default_present(router):
    """The all-instance route-leak view includes hidden (but not AUTO) BGP."""
    output = router.vtysh_cmd(
        "show ip bgp vrf all ipv4 unicast route-leak json", isjson=True
    )
    return "default" in output.get("vrfs", {})


def test_auto_vrf_hidden_default_transition():
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")

    # EVA is AUTO and the default is hidden, so both are omitted from the
    # all-instance summary.  The all-instance route-leak view includes the
    # hidden default but skips AUTO VRFs, proving both states.
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "DONNA" in summary
    assert "EVA" not in summary, "EVA is not AUTO/hidden"
    assert "default" not in summary, "default instance was preloaded"
    assert hidden_default_present(r1), "hidden default instance is missing"

    before = leak_count(r1)

    # Unhide/create the default instance through the -c child path.  DONNA
    # and the dedicated V2V VRF are non-AUTO, so the deferred full walk
    # covers both for both AFIs.
    r1.run('vtysh -c "configure terminal" -c "router bgp 99" -c "end"')
    after_unhide = leak_count(r1)
    assert after_unhide - before == 4, (
        "expected DONNA + V2V x2 AFIs, got {} -> {}"
    ).format(before, after_unhide)

    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "default" in summary, "default instance did not become visible"
    assert "EVA" not in summary, "EVA was adopted without explicit config"

    # Re-entering the now active default context must be free.
    config = os.path.join(CWD, "r1/reenter-auto-generated.conf")
    with open(config, "w") as output:
        for _ in range(5):
            output.write("router bgp 99\nexit\n")
    r1.run("vtysh -f {}".format(config))
    after_reentry = leak_count(r1)
    assert after_reentry == after_unhide, "re-entry added full re-leaks: {} -> {}".format(
        after_unhide, after_reentry
    )

    # DONNA exports its own networks once the label manager is ready.  EVA
    # has no configured AF, so its networks must not appear in the VPN RIB.
    def _donna_vpn_ready():
        # The VRF is configured before the default instance, so its first
        # export can race bgpd's label-manager connection.  Re-apply the
        # explicit labels to retry the allocation once zebra is ready.
        r1.vtysh_cmd(
            "configure terminal\n"
            "router bgp 99 vrf DONNA\n"
            " address-family ipv4 unicast\n"
            "  no label vpn export\n"
            "  label vpn export 101\n"
            " exit-address-family\n"
            " address-family ipv6 unicast\n"
            "  no label vpn export\n"
            "  label vpn export 201\n"
            " exit-address-family\n"
            "end"
        )
        return {"10.1.0.0/24"}.issubset(
            vpn_prefixes(r1, "ipv4")
        ) and {"fd00:1::/64"}.issubset(vpn_prefixes(r1, "ipv6"))

    _, result = topotest.run_and_expect(_donna_vpn_ready, True, count=60, wait=1)
    assert result, "DONNA VPN routes missing after label-manager retry"

    for afi, unexpected in (("ipv4", {"10.2.0.0/24"}), ("ipv6", {"fd00:2::/64"})):
        prefixes = vpn_prefixes(r1, afi)
        assert not unexpected.intersection(prefixes), "unexpected AUTO routes: {}".format(
            unexpected.intersection(prefixes)
        )

    # Explicit EVA config adopts the AUTO instance.  This is per-VRF
    # bring-up, not an all-VRF full re-leak.
    before_entries = leak_entries(r1)
    before = leak_count(r1)
    r1.vtysh_cmd("configure terminal\nrouter bgp 99 vrf EVA\nend")
    after_adopt = leak_count(r1)
    new_entries = leak_entries(r1)[len(before_entries):]
    assert after_adopt - before == 4, (
        "expected EVA x2 AFIs x2 directions, got {} -> {}"
    ).format(before, after_adopt)
    assert all("vrf=VRF EVA" in line for line in new_entries), (
        "AUTO adoption walked other VRFs: {}"
    ).format(new_entries)
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "EVA" in summary, "EVA was not adopted"

    # Remove the import and EVA, then recreate the AUTO state through
    # "import vrf EVA" and adopt it again.
    r1.vtysh_cmd(
        "configure terminal\n"
        "router bgp 99 vrf DONNA\n"
        " address-family ipv4 unicast\n"
        "  no import vrf EVA\n"
        " exit-address-family\n"
        " address-family ipv6 unicast\n"
        "  no import vrf EVA\n"
        " exit-address-family\n"
        "exit\n"
        "no router bgp 99 vrf EVA\n"
        "end"
    )
    r1.vtysh_cmd(
        "configure terminal\n"
        "router bgp 99 vrf DONNA\n"
        " address-family ipv4 unicast\n"
        "  import vrf EVA\n"
        " exit-address-family\n"
        " address-family ipv6 unicast\n"
        "  import vrf EVA\n"
        " exit-address-family\n"
        "end"
    )
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "EVA" not in summary, "recreated EVA is not AUTO/hidden"

    before_entries = leak_entries(r1)
    r1.vtysh_cmd("configure terminal\nrouter bgp 99 vrf EVA\nend")
    new_entries = leak_entries(r1)[len(before_entries):]
    assert new_entries, "AUTO re-adoption did not re-leak EVA"
    assert all("vrf=VRF EVA" in line for line in new_entries), (
        "AUTO re-adoption walked other VRFs: {}"
    ).format(new_entries)
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "EVA" in summary, "recreated EVA was not adopted"
