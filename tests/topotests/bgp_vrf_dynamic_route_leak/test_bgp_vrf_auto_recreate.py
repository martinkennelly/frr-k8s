#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""Regression for the A-073/B-037 hidden BGP_VRF_AUTO recreation bug.

A prior lifecycle can leave a hidden BGP_VRF_AUTO instance behind:
"no router bgp ASN vrf X" followed by "no import vrf X" creates the AUTO
placeholder while the kernel VRF still exists. Deleting the kernel VRF
unlinks it, VRF_ADD cannot select the AUTO instance, and the first explicit
"router bgp ASN vrf X" must finish the adoption by linking and bringing up
the existing lib VRF.

Each case starts from a freshly reconciled topology and covers one ordering
of VRF_ADD and explicit router configuration, plus the linked-but-never-up
import-time AUTO state.
"""

import ipaddress
import os
import sys
import time

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))
sys.path.append(os.path.join(CWD, "../lib/"))

# pylint: disable=C0413
from lib.bgp import verify_bgp_convergence
from lib.common_config import (
    start_topology,
    write_test_footer,
    write_test_header,
)
from lib.topogen import Topogen, get_topogen
from lib.topojson import build_config_from_json
from lib.topotest import run_and_expect

pytestmark = [pytest.mark.bgpd, pytest.mark.staticd]

VRF = "ISR"
VRF_TABLE = "1"
AS = "100"
ADDRESS_FAMILIES = ("ipv4", "ipv6")


def setup_module(mod):
    """Set up the topology used by the dynamic route-leak tests."""

    json_file = f"{CWD}/bgp_vrf_dynamic_route_leak_topo1.json"
    tgen = Topogen(json_file, mod.__name__)
    global topo
    topo = tgen.json_topo

    start_topology(tgen)
    build_config_from_json(tgen, topo)


def teardown_module():
    """Tear down the pytest environment."""

    tgen = get_topogen()
    tgen.stop_topology()


def _r1():
    return get_topogen().gears["r1"]


def _vrf_link():
    return topo["routers"]["r1"]["links"]["r2-link1"]["interface"]


def _neighbor_addresses():
    link = topo["routers"]["r2"]["links"]["r1-link1"]
    return {
        "ipv4": str(ipaddress.ip_interface(link["ipv4"]).ip),
        "ipv6": str(ipaddress.ip_interface(link["ipv6"]).ip),
    }


def _ensure_kernel_vrf():
    _r1().cmd(
        f"ip link show {VRF} >/dev/null 2>&1 || "
        f"ip link add {VRF} type vrf table {VRF_TABLE}"
    )
    _r1().cmd(f"ip link set {VRF} up")
    _r1().cmd(f"ip link set {_vrf_link()} master {VRF}")
    _r1().cmd(f"ip link set {_vrf_link()} up")


def _configure_baseline():
    # The topology supplies VRF neighbors but not redistribution or the
    # default-VRF import. Both are required for the operational checks.
    _r1().vtysh_cmd(f"""
configure
router bgp {AS} vrf {VRF}
 address-family ipv4 unicast
  redistribute static
 address-family ipv6 unicast
  redistribute static
router bgp {AS}
 address-family ipv4 unicast
  import vrf {VRF}
 address-family ipv6 unicast
  import vrf {VRF}
""")


def _remove_vrf_bgp_and_import():
    # The order is the A-073 trigger: removing the configured source first
    # makes the subsequent "no import vrf" recreate it as a hidden AUTO
    # instance while the kernel VRF still exists.
    _r1().vtysh_cmd(f"""
configure
no router bgp {AS} vrf {VRF}
router bgp {AS}
 address-family ipv4 unicast
  no import vrf {VRF}
 address-family ipv6 unicast
  no import vrf {VRF}
""")


def _adopt_vrf_bgp():
    # This is the first explicit configuration of the AUTO instance. It must
    # complete the lib-VRF link/bring-up that VRF_ADD skipped.
    neighbors = _neighbor_addresses()
    _r1().vtysh_cmd(
        """
configure
router bgp {as_num} vrf {vrf}
 neighbor {ipv4_nbr} remote-as {as_num}
 neighbor {ipv6_nbr} remote-as {as_num}
 address-family ipv4 unicast
  redistribute static
  neighbor {ipv4_nbr} activate
 address-family ipv6 unicast
  redistribute static
  neighbor {ipv6_nbr} activate
router bgp {as_num}
 address-family ipv4 unicast
  import vrf {vrf}
 address-family ipv6 unicast
  import vrf {vrf}
""".format(
            as_num=AS,
            vrf=VRF,
            ipv4_nbr=neighbors["ipv4"],
            ipv6_nbr=neighbors["ipv6"],
        )
    )


def _delete_kernel_vrf():
    _r1().cmd(f"ip link delete {VRF}")
    time.sleep(1)


def _create_kernel_vrf():
    _ensure_kernel_vrf()
    # Allow zebra to emit VRF_ADD and bgpd to process it.
    time.sleep(2)


def _vrf_summary_entry():
    summary = _r1().vtysh_cmd("show bgp vrf all summary json", isjson=True)
    return summary.get(VRF)


def _vrf_identity_ok():
    entry = _vrf_summary_entry()
    if not entry:
        return False

    for address_family in ("ipv4Unicast", "ipv6Unicast"):
        afi = entry.get(address_family)
        if not afi:
            return False
        if afi.get("vrfId", -1) <= 0:
            return False
        if afi.get("routerId") in (None, "0.0.0.0"):
            return False

    return True


def _vrf_identity_unlinked():
    entry = _vrf_summary_entry()
    if not entry:
        return False

    return all(
        entry.get(address_family, {}).get("vrfId") == -1
        for address_family in ("ipv4Unicast", "ipv6Unicast")
    )


def _route_present(address_family, prefix, vrf):
    rib = _r1().vtysh_cmd(
        f"show bgp vrf {vrf} {address_family} unicast json",
        isjson=True,
    )
    return prefix in rib.get("routes", {})


def _vrf_operational():
    if not _vrf_identity_ok():
        return False

    # Static routes redistributed into the VRF, then leaked into default.
    for address_family, vrf_prefix, default_prefix in (
        ("ipv4", "11.11.11.1/32", "11.11.11.11/32"),
        ("ipv6", "11:11::1/128", "11:11::11/128"),
    ):
        if not _route_present(address_family, vrf_prefix, VRF):
            return False
        if not _route_present(address_family, default_prefix, "default"):
            return False

    return True


def _peer_generations():
    generations = {}
    for address_family in ADDRESS_FAMILIES:
        summary = _r1().vtysh_cmd(
            f"show bgp vrf {VRF} {address_family} unicast summary json",
            isjson=True,
        )
        for neighbor, data in summary.get("peers", {}).items():
            generations[(address_family, neighbor)] = (
                data.get("state"),
                data.get("connectionsEstablished"),
            )
    return generations


def _wait_for_operational(context):
    result, diff = run_and_expect(_vrf_operational, True, count=30, wait=1)
    assert result, f"{context}: VRF did not become operational\n{diff}"


def _wait_for_convergence(context):
    def _converged():
        return verify_bgp_convergence(get_topogen(), topo) is True

    result, diff = run_and_expect(_converged, True, count=30, wait=2)
    assert result, f"{context}: BGP did not converge\n{diff}"


def _reset_baseline(context):
    # Each case reconciles the full topology first so dynamic BGP config and
    # kernel VRF state from a previous case cannot leak into it.
    _ensure_kernel_vrf()
    build_config_from_json(get_topogen(), topo)
    _configure_baseline()
    _wait_for_operational(f"{context} baseline")


def _check_repeated_router_is_noop(context):
    before = _peer_generations()
    assert before, f"{context}: no VRF peers to compare"

    _r1().vtysh_cmd(f"""
configure
router bgp {AS} vrf {VRF}
""")
    time.sleep(2)

    after = _peer_generations()
    assert (
        after == before
    ), f"{context}: repeated router bgp reset peers\n{before} -> {after}"
    _wait_for_operational(f"{context} after repeated router bgp")


def test_bgp_vrf_auto_recreate_stale_unlinked(request):
    """VRF_ADD arrives while the stale instance is still AUTO."""

    tgen = get_topogen()
    tc_name = request.node.name
    write_test_header(tc_name)

    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    _reset_baseline(tc_name)
    _remove_vrf_bgp_and_import()
    _delete_kernel_vrf()
    _create_kernel_vrf()
    _adopt_vrf_bgp()

    _wait_for_operational(tc_name)
    _wait_for_convergence(tc_name)
    _check_repeated_router_is_noop(tc_name)

    write_test_footer(tc_name)


def test_bgp_vrf_auto_recreate_linked_never_up(request):
    """Import-time AUTO is linked but has never been brought up."""

    tgen = get_topogen()
    tc_name = request.node.name
    write_test_header(tc_name)

    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    _reset_baseline(tc_name)
    _remove_vrf_bgp_and_import()
    _adopt_vrf_bgp()

    _wait_for_operational(tc_name)
    _wait_for_convergence(tc_name)
    _check_repeated_router_is_noop(tc_name)

    write_test_footer(tc_name)


def test_bgp_vrf_auto_recreate_router_before_vrf_add(request):
    """Explicit config clears AUTO before VRF_ADD; callback links normally."""

    tgen = get_topogen()
    tc_name = request.node.name
    write_test_header(tc_name)

    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    _reset_baseline(tc_name)
    _remove_vrf_bgp_and_import()
    _delete_kernel_vrf()
    _adopt_vrf_bgp()

    result, diff = run_and_expect(_vrf_identity_unlinked, True, count=10, wait=1)
    assert result, f"{tc_name}: instance must stay unlinked until VRF_ADD\n{diff}"

    _create_kernel_vrf()
    _wait_for_operational(tc_name)
    _wait_for_convergence(tc_name)
    _check_repeated_router_is_noop(tc_name)

    write_test_footer(tc_name)


if __name__ == "__main__":
    args = ["-s"] + sys.argv[1:]
    sys.exit(pytest.main(args))
