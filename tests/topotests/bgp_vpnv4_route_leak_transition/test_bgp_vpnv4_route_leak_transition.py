#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""
Test the transition-only full VRF-VPN re-leak guard.

VRFs are configured before the default instance so that the deferred
VRF-VPN leak is exercised when the default instance is created.  The
guard must keep that creation-time full re-leak while avoiding a full
all-VRF walk when an already active default context is re-entered, either
through a config file or through vtysh -c child deletion.
"""

import os
import sys
from functools import partial

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))

# pylint: disable=C0413
from lib import topotest
from lib.topogen import Topogen, get_topogen
from lib.topolog import logger

pytestmark = [pytest.mark.bgpd]


def build_topo(tgen):
    tgen.add_router("r1")


def setup_module(mod):
    tgen = Topogen(build_topo, mod.__name__)
    tgen.start_topology()

    r1 = tgen.gears["r1"]
    r1.run("/bin/bash {}/setup_vrfs".format(CWD))
    r1.load_frr_config(os.path.join(CWD, "r1/frr.conf"))

    tgen.start_router()


def teardown_module(mod):
    tgen = get_topogen()
    tgen.stop_topology()


def vpn_prefixes(router, afi):
    output = router.vtysh_cmd("show bgp {} vpn json".format(afi), isjson=True)
    routes = output.get("routes", {}).get("routeDistinguishers", {})
    prefixes = set()
    for rd_routes in routes.values():
        prefixes.update(rd_routes.keys())
    return prefixes


def vrf_prefixes(router, vrf, afi):
    output = router.vtysh_cmd(
        "show bgp vrf {} {} unicast json".format(vrf, afi), isjson=True
    )
    return set(output.get("routes", {}).keys())

def has_prefixes(router, afi, expected, vrf=None):
    if vrf is None:
        actual = vpn_prefixes(router, afi)
    else:
        actual = vrf_prefixes(router, vrf, afi)
    return expected.issubset(actual)


def leak_count(router):
    log_path = os.path.join(router.tgen.logdir, router.name, "bgpd.log")
    try:
        with open(log_path) as log:
            return sum(
                1 for line in log if "vpn_leak_from_vrf_update_all: entry" in line
            )
    except FileNotFoundError:
        return 0


def test_vrf_before_default_deferred_leak():
    """VRFs configured before the default must still leak at creation."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    expected = {
        "ipv4": {"10.0.0.0/24", "10.0.1.0/24"},
        "ipv6": {"fd00:1::/64", "fd00:2::/64"},
    }
    for afi, prefixes in expected.items():
        test_func = partial(has_prefixes, r1, afi, prefixes)
        _, result = topotest.run_and_expect(test_func, True, count=60, wait=1)
        assert result, "{} VPN routes missing: {}".format(afi, prefixes)

    for afi, prefix in (("ipv4", "10.0.1.0/24"), ("ipv6", "fd00:2::/64")):
        test_func = partial(has_prefixes, r1, afi, {prefix}, vrf="DONNA")
        _, result = topotest.run_and_expect(test_func, True, count=60, wait=1)
        assert result, "DONNA is missing {} leaked route {}".format(afi, prefix)


def test_repeated_default_entry_no_full_releak():
    """Re-entering an active default context must not walk every VRF."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before = leak_count(r1)

    r1.vtysh_cmd("configure terminal\n" + "router bgp 99\nexit\n" * 5 + "end")

    after = leak_count(r1)
    assert after == before, "full re-leak count changed from {} to {}".format(
        before, after
    )


def test_delete_child_c_path_no_full_releak():
    """The vtysh -c delete path must not re-leak on context re-entry."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before = leak_count(r1)

    r1.run(
        'vtysh -c "configure terminal" -c "router bgp 99" '
        '-c "bgp ebgp-requires-policy"'
    )
    r1.run(
        'vtysh -c "configure terminal" -c "router bgp 99" '
        '-c "no bgp ebgp-requires-policy"'
    )

    after = leak_count(r1)
    assert after == before, "full re-leak count changed from {} to {}".format(
        before, after
    )




def test_route_state_unchanged_by_reentry():
    """Repeated default-context entry must not change VPN/per-VRF RIBs."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    commands = [
        "show bgp ipv4 vpn json",
        "show bgp ipv6 vpn json",
        "show bgp vrf DONNA ipv4 unicast json",
        "show bgp vrf DONNA ipv6 unicast json",
        "show bgp vrf EVA ipv4 unicast json",
        "show bgp vrf EVA ipv6 unicast json",
    ]
    before = {command: r1.vtysh_cmd(command, isjson=True) for command in commands}

    r1.vtysh_cmd("configure terminal\n" + "router bgp 99\nexit\n" * 5 + "end")

    after = {command: r1.vtysh_cmd(command, isjson=True) for command in commands}
    assert after == before
