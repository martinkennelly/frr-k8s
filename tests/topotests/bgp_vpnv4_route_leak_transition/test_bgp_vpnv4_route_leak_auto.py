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
    before = leak_count(r1)

    # Unhide/create the default instance.  The deferred full re-leak must
    # run once for each non-auto VRF and each AFI (DONNA and EVA, IPv4/IPv6).
    r1.vtysh_cmd("configure terminal\nrouter bgp 99\nend")
    after_unhide = leak_count(r1)
    assert after_unhide - before == 4, "expected one full re-leak, got {} -> {}".format(
        before, after_unhide
    )

    # Re-entering the now active default context must be free.
    r1.vtysh_cmd("configure terminal\n" + "router bgp 99\nexit\n" * 5 + "end")
    after_reentry = leak_count(r1)
    assert after_reentry == after_unhide, "re-entry added full re-leaks: {} -> {}".format(
        after_unhide, after_reentry
    )

    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
