#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""Scale re-entry coverage for the transition-only full re-leak guard.

Set A105_SCALE_VRFS to the VRF count (default 250).  Run once per size:

    A105_SCALE_VRFS=250 pytest test_bgp_vpnv4_route_leak_scale.py
    A105_SCALE_VRFS=750 pytest test_bgp_vpnv4_route_leak_scale.py
"""

import json
import os
import sys
import time

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))

# pylint: disable=C0413
from lib.topogen import Topogen, get_topogen

pytestmark = [pytest.mark.bgpd]

VRF_COUNT = int(os.environ.get("A105_SCALE_VRFS", "250"))
AB_MODE = os.environ.get("A105_AB_MODE") == "1"


def build_topo(tgen):
    tgen.add_router("r1")


def write_scale_config(path, count):
    with open(path, "w") as config:
        for index in range(1, count + 1):
            config.write(
                "router bgp 99 vrf VRF{:04d}\n"
                " no bgp network import-check\n"
                " address-family ipv4 unicast\n"
                "  network 10.{}.{}.0/24\n"
                "  rd vpn export 10.0.0.1:{}\n"
                "  rt vpn export 99:100\n"
                "  rt vpn import 99:100\n"
                "  label vpn export auto\n"
                "  export vpn\n"
                "  import vpn\n"
                " exit-address-family\n"
                " address-family ipv6 unicast\n"
                "  network fd00:{:x}::/64\n"
                "  rd vpn export 10.0.0.1:{}\n"
                "  rt vpn export 99:100\n"
                "  rt vpn import 99:100\n"
                "  label vpn export auto\n"
                "  export vpn\n"
                "  import vpn\n"
                " exit-address-family\n"
                "!\n".format(
                    index,
                    index // 256,
                    index % 256,
                    index,
                    index,
                    index + count,
                )
            )


def write_default_config(path):
    with open(path, "w") as config:
        config.write(
            "router bgp 99\n"
            " no bgp ebgp-requires-policy\n"
            " address-family ipv4 vpn\n"
            " exit-address-family\n"
            " address-family ipv6 vpn\n"
            " exit-address-family\n"
        )


def setup_module(mod):
    tgen = Topogen(build_topo, mod.__name__)
    tgen.start_topology()

    r1 = tgen.gears["r1"]
    config = os.path.join(CWD, "r1/scale-generated.conf")
    write_scale_config(config, VRF_COUNT)

    setup_script = os.path.join(CWD, "r1/setup-scale-generated.sh")
    with open(setup_script, "w") as script:
        for index in range(1, VRF_COUNT + 1):
            script.write(
                "ip link add VRF{:04d} type vrf table {}\n"
                "ip link set VRF{:04d} up\n".format(index, 1000 + index, index)
            )
    r1.run("/bin/bash {}".format(setup_script))
    r1.load_frr_config(config)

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


def test_scale_reentry_f_and_c():
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    # Enable debug before the default instance is created so the one-time
    # creation walk is counted.  VRF-only config was loaded at setup.
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before = leak_count(r1)

    default_config = os.path.join(CWD, "r1/default-scale-generated.conf")
    write_default_config(default_config)
    start = time.monotonic()
    r1.run("vtysh -f {}".format(default_config))
    initial_seconds = time.monotonic() - start
    after_default = leak_count(r1)
    initial = after_default - before
    if not AB_MODE:
        assert initial == 2 * VRF_COUNT, (
            "initial full re-leak count {} != 2 x {} VRFs"
        ).format(initial, VRF_COUNT)

    config = os.path.join(CWD, "r1/reenter-scale-generated.conf")
    with open(config, "w") as output:
        for _ in range(5):
            output.write("router bgp 99\nexit\n")

    start = time.monotonic()
    r1.run("vtysh -f {}".format(config))
    f_seconds = time.monotonic() - start
    after_f = leak_count(r1)
    if not AB_MODE:
        assert after_f == after_default, "-f re-entry added full re-leaks: {} -> {}".format(
            after_default, after_f
        )

    args = []
    for _ in range(5):
        args.extend(
            ["-c", '"configure terminal"', "-c", '"router bgp 99"', "-c", '"exit"']
        )
    start = time.monotonic()
    r1.run("vtysh {}".format(" ".join(args)))
    c_seconds = time.monotonic() - start
    after_c = leak_count(r1)
    if not AB_MODE:
        assert after_c == after_f, "-c re-entry added full re-leaks: {} -> {}".format(
            after_f, after_c
        )

    print(
        "A105_SCALE_JSON "
        + json.dumps(
            {
                "vrfs": VRF_COUNT,
                "ab_mode": AB_MODE,
                "initial_full_releak": initial,
                "f_reentry_full_releak": after_f - after_default,
                "c_reentry_full_releak": after_c - after_f,
                "initial_seconds": round(initial_seconds, 3),
                "f_seconds": round(f_seconds, 3),
                "c_seconds": round(c_seconds, 3),
            },
            sort_keys=True,
        )
    )
