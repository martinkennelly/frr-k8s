#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""
Test the AUTO-VRF/hidden-default transition of the full re-leak guard.

The config uses "import vrf EVA" before any default instance exists.  That
auto-creates a hidden default instance and an AUTO VRF.  Configuring the
real default instance must unhide it and perform the deferred full
re-leak; later re-entry must not repeat it.
"""

import os
import sys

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


def test_auto_vrf_hidden_default_transition():
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")

    # "import vrf EVA" auto-creates a hidden default instance.  It must
    # still be hidden here so the command below exercises the transition.
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "default" not in summary, "default instance was preloaded"

    before = leak_count(r1)

    # Unhide/create the default instance through the -c child path.  The
    # deferred full re-leak must run once for each non-auto VRF and AFI.
    r1.run('vtysh -c "configure terminal" -c "router bgp 99" -c "end"')
    after_unhide = leak_count(r1)
    assert after_unhide - before == 4, "expected one full re-leak, got {} -> {}".format(
        before, after_unhide
    )

    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "default" in summary, "default instance did not become visible"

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

    for afi, prefixes in (
        ("ipv4", {"10.1.0.0/24", "10.2.0.0/24"}),
        ("ipv6", {"fd00:1::/64", "fd00:2::/64"}),
    ):
        output = r1.vtysh_cmd("show bgp {} vpn json".format(afi), isjson=True)
        routes = output.get("routes", {}).get("routeDistinguishers", {})
        vpn_prefixes = set()
        for rd_routes in routes.values():
            vpn_prefixes.update(rd_routes.keys())
        assert prefixes.issubset(vpn_prefixes), "{} VPN routes missing: {}".format(
            afi, prefixes - vpn_prefixes
        )
