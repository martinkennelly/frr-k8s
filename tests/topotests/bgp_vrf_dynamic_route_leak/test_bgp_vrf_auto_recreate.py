#!/usr/bin/env python
# SPDX-License-Identifier: ISC

"""Regression for the A-073/B-037 hidden BGP_VRF_AUTO recreation bug.

A prior lifecycle can leave a hidden BGP_VRF_AUTO instance behind:
"no router bgp ASN vrf X" followed by "no import vrf X" creates the AUTO
placeholder while the kernel VRF still exists. Deleting the kernel VRF
unlinks it, VRF_ADD cannot select the AUTO instance, and the first explicit
"router bgp ASN vrf X" must finish the adoption by linking and bringing up
the existing lib VRF.

The three cases cover the possible orderings of VRF_ADD and explicit router
configuration, plus the linked-but-never-up import-time AUTO state.
"""

import os
import sys
import time

import pytest

CWD = os.path.dirname(os.path.realpath(__file__))
sys.path.append(os.path.join(CWD, "../"))
sys.path.append(os.path.join(CWD, "../lib/"))

# pylint: disable=C0413
from lib.topogen import Topogen, get_topogen
from lib.topotest import run_and_expect
from lib.common_config import (
    start_topology,
    write_test_header,
    write_test_footer,
    step,
)
from lib.bgp import verify_bgp_convergence
from lib.topojson import build_config_from_json


pytestmark = [pytest.mark.bgpd, pytest.mark.staticd]

VRF = "ISR"
VRF_TABLE = "1"
AS = "100"


def setup_module(mod):
    """Set up the topology used by the dynamic route-leak tests."""

    json_file = "{}/bgp_vrf_dynamic_route_leak_topo1.json".format(CWD)
    tgen = Topogen(json_file, mod.__name__)
    global topo
    topo = tgen.json_topo

    start_topology(tgen)
    build_config_from_json(tgen, topo)

    convergence = verify_bgp_convergence(tgen, topo)
    assert convergence is True, "BGP did not converge: {}".format(convergence)


def teardown_module():
    """Tear down the pytest environment."""

    tgen = get_topogen()
    tgen.stop_topology()


def _r1():
    return get_topogen().gears["r1"]


def _vrf_link():
    return topo["routers"]["r1"]["links"]["r2-link1"]["interface"]


def _configure_import():
    _r1().vtysh_cmd(
        """
configure
router bgp {as_num}
 address-family ipv4 unicast
  import vrf {vrf}
 address-family ipv6 unicast
  import vrf {vrf}
""".format(
            as_num=AS, vrf=VRF
        )
    )


def _remove_vrf_bgp_and_import():
    # The order is the A-073 trigger: removing the configured source first
    # makes the subsequent "no import vrf" recreate it as a hidden AUTO
    # instance while the kernel VRF still exists.
    _r1().vtysh_cmd(
        """
configure
no router bgp {as_num} vrf {vrf}
router bgp {as_num}
 address-family ipv4 unicast
  no import vrf {vrf}
 address-family ipv6 unicast
  no import vrf {vrf}
""".format(
            as_num=AS, vrf=VRF
        )
    )


def _adopt_vrf_bgp():
    # This is the first explicit configuration of the AUTO instance. It must
    # complete the lib-VRF link/bring-up that VRF_ADD skipped.
    _r1().vtysh_cmd(
        """
configure
router bgp {as_num} vrf {vrf}
 address-family ipv4 unicast
  redistribute static
 address-family ipv6 unicast
  redistribute static
router bgp {as_num}
 address-family ipv4 unicast
  import vrf {vrf}
 address-family ipv6 unicast
  import vrf {vrf}
""".format(
            as_num=AS, vrf=VRF
        )
    )


def _delete_kernel_vrf():
    _r1().cmd("ip link delete {}".format(VRF))
    time.sleep(1)


def _create_kernel_vrf():
    _r1().cmd("ip link add {} type vrf table {}".format(VRF, VRF_TABLE))
    _r1().cmd("ip link set {} up".format(VRF))
    _r1().cmd("ip link set {} master {}".format(_vrf_link(), VRF))
    _r1().cmd("ip link set {} up".format(_vrf_link()))
    # Allow zebra to emit VRF_ADD and bgpd to process it.
    time.sleep(2)


def _vrf_identity_ok():
    summary = _r1().vtysh_cmd("show bgp vrf all summary json", isjson=True)
    entry = summary.get(VRF)
    if not entry:
        return False
    return entry.get("vrfId", -1) > 0 and entry.get("routerId") not in (
        None,
        "0.0.0.0",
    )


def _vrf_identity_unlinked():
    summary = _r1().vtysh_cmd("show bgp vrf all summary json", isjson=True)
    entry = summary.get(VRF)
    return bool(entry) and entry.get("vrfId") == -1


def _route_present(address_family, prefix, vrf):
    rib = _r1().vtysh_cmd(
        "show bgp vrf {} {} unicast json".format(vrf, address_family),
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


def _wait_for_operational(context):
    result, diff = run_and_expect(_vrf_operational, True, count=30, wait=1)
    assert result, "{}: VRF did not become operational\n{}".format(context, diff)


def test_bgp_vrf_auto_recreate(request):
    """Explicit router bgp must adopt AUTO in every VRF_ADD ordering."""

    tgen = get_topogen()
    tc_name = request.node.name
    write_test_header(tc_name)

    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    cases = (
        "stale-unlinked-vrf-add-before-router",
        "linked-never-up-router-before-vrf-add",
        "router-before-vrf-add-control",
    )

    for case in cases:
        step("Case: {}".format(case))
        build_config_from_json(tgen, topo)
        _configure_import()
        _wait_for_operational("{} baseline".format(case))

        _remove_vrf_bgp_and_import()

        if case == "stale-unlinked-vrf-add-before-router":
            # A-073: VRF_ADD arrives while the stale instance is still AUTO,
            # then explicit router configuration adopts it.
            _delete_kernel_vrf()
            _create_kernel_vrf()
            _adopt_vrf_bgp()
        elif case == "linked-never-up-router-before-vrf-add":
            # Import-time AUTO is linked to the still-present kernel VRF but
            # has never been brought up.
            _adopt_vrf_bgp()
        else:
            # Control: explicit configuration clears AUTO before VRF_ADD, so
            # the ordinary callback path must link and bring it up.
            _delete_kernel_vrf()
            _adopt_vrf_bgp()
            result, diff = run_and_expect(
                _vrf_identity_unlinked, True, count=10, wait=1
            )
            assert result, (
                "{}: instance must stay unlinked until VRF_ADD\n{}".format(
                    case, diff
                )
            )
            _create_kernel_vrf()

        _wait_for_operational(case)

    write_test_footer(tc_name)


if __name__ == "__main__":
    args = ["-s"] + sys.argv[1:]
    sys.exit(pytest.main(args))
