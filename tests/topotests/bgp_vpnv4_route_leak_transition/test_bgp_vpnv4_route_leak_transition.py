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
from lib.topolog import logger

pytestmark = [pytest.mark.bgpd]

AB_MODE = os.environ.get("A105_AB_MODE") == "1"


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


def reenter_vrf(router, vrf):
    router.vtysh_cmd(
        "configure terminal\nrouter bgp 99 vrf {}\nend".format(vrf)
    )


def wait_for_vpn_routes(router, expected_by_afi, vrfs):
    """Retry VRF export until the zebra label manager is ready.

    VRFs configured while the default instance is hidden can be exported
    before bgpd's synchronous label-manager connection is up.  Re-entering
    the VRF context re-runs the per-VRF export without a full all-VRF walk.
    """

    def _ready():
        for vrf in vrfs:
            reenter_vrf(router, vrf)
        return all(
            expected.issubset(vpn_prefixes(router, afi))
            for afi, expected in expected_by_afi.items()
        )

    _, result = topotest.run_and_expect(_ready, True, count=60, wait=1)
    return result


def hidden_default_present(router):
    """The all-instance route-leak view includes hidden (but not AUTO) BGP."""
    output = router.vtysh_cmd(
        "show ip bgp vrf all ipv4 unicast route-leak json", isjson=True
    )
    return "default" in output.get("vrfs", {})


def config_section(path, start_marker, end_marker=None):
    with open(path) as config:
        content = config.read()
    start = content.index(start_marker)
    end = content.index(end_marker, start) if end_marker else len(content)
    return content[start:end]


def write_config(path, content):
    with open(path, "w") as config:
        config.write(content)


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

    # The dedicated V2V VRF keeps "import vrf default" separate from the
    # VPN-export VRFs and must install the default VRF's connected routes
    # in both address families.
    for afi, prefix in (("ipv4", "10.0.4.0/24"), ("ipv6", "fd00:4::/64")):
        test_func = partial(has_prefixes, r1, afi, {prefix}, vrf="V2V")
        _, result = topotest.run_and_expect(test_func, True, count=60, wait=1)
        assert result, "V2V is missing {} default-VRF route {}".format(
            afi, prefix
        )


def write_reentry_config(path, count):
    with open(path, "w") as config:
        for _ in range(count):
            config.write("router bgp 99\nexit\n")


def rib_snapshot(router, commands):
    return {command: router.vtysh_cmd(command, isjson=True) for command in commands}


def test_repeated_default_entry_f_no_full_releak():
    """vtysh -f re-entry of an active default context must be free."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    config = os.path.join(CWD, "r1/reenter-generated.conf")
    write_reentry_config(config, 5)

    before = leak_count(r1)
    r1.run("vtysh -f {}".format(config))
    after = leak_count(r1)
    assert after == before, "full re-leak count changed from {} to {}".format(
        before, after
    )


def test_repeated_default_entry_c_no_full_releak():
    """vtysh -c re-entry of an active default context must be free."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before = leak_count(r1)

    args = []
    for _ in range(5):
        args.extend(["-c", '"configure terminal"', "-c", '"router bgp 99"', "-c", '"exit"'])
    r1.run("vtysh {}".format(" ".join(args)))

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
    if AB_MODE:
        print(
            "A105_DELETE_JSON "
            + json.dumps({"delete_full_releak": after - before}, sort_keys=True)
        )
    else:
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
    before = rib_snapshot(r1, commands)

    config = os.path.join(CWD, "r1/reenter-generated.conf")
    write_reentry_config(config, 5)
    r1.run("vtysh -f {}".format(config))

    after = rib_snapshot(r1, commands)
    assert after == before


def test_soft_clear_no_full_releak():
    """Soft-clear side effects must not trigger the full re-leak walk."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    commands = [
        "show bgp ipv4 vpn json",
        "show bgp ipv6 vpn json",
        "show bgp vrf DONNA ipv4 unicast json",
        "show bgp vrf EVA ipv6 unicast json",
    ]
    before_rib = rib_snapshot(r1, commands)
    before = leak_count(r1)

    r1.vtysh_cmd("clear bgp vrf DONNA ipv4 unicast * soft")
    r1.vtysh_cmd("clear bgp vrf DONNA ipv6 unicast * soft")
    r1.vtysh_cmd("clear bgp ipv4 vpn * soft")
    r1.vtysh_cmd("clear bgp ipv6 vpn * soft")

    after = leak_count(r1)
    after_rib = rib_snapshot(r1, commands)
    assert after == before, "soft clear added full re-leaks: {} -> {}".format(
        before, after
    )
    assert after_rib == before_rib


def test_no_retain_route_target_reentry():
    """Re-entry must be free with retain-route-target disabled."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd(
        "configure terminal\n"
        "router bgp 99\n"
        " address-family ipv4 vpn\n"
        "  no bgp retain route-target all\n"
        " exit-address-family\n"
        "end"
    )
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    commands = ["show bgp ipv4 vpn json", "show bgp vrf DONNA ipv4 unicast json"]
    before_rib = rib_snapshot(r1, commands)
    before = leak_count(r1)

    config = os.path.join(CWD, "r1/reenter-generated.conf")
    write_reentry_config(config, 5)
    r1.run("vtysh -f {}".format(config))

    after = leak_count(r1)
    after_rib = rib_snapshot(r1, commands)
    assert after == before, "no-retain re-entry added full re-leaks: {} -> {}".format(
        before, after
    )
    assert after_rib == before_rib


def test_default_delete_readd_full_releak():
    """Deleting and re-adding the default must perform one full re-leak."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")

    # FRR refuses to delete the default while VRFs hold VPN import/export
    # flags (bgp_vty.c:1744-1795), so remove the VRF instances first.
    r1.vtysh_cmd(
        "configure terminal\n"
        "no router bgp 99 vrf DONNA\n"
        "no router bgp 99 vrf EVA\n"
        "no router bgp 99 vrf V2V\n"
        "end"
    )

    # A VPN-bearing default is retained as hidden rather than destroyed.
    r1.vtysh_cmd("configure terminal\nno router bgp 99\nend")
    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "default" not in summary, "deleted default is still visible"
    assert hidden_default_present(r1), "VPN-bearing default was not retained hidden"

    # Re-create the VRFs while the default is hidden so that the same-AS
    # hidden re-add below has a full all-VRF walk to perform.
    frr_conf = os.path.join(CWD, "r1/frr.conf")
    vrfs_config = os.path.join(CWD, "r1/vrfs-readd-generated.conf")
    # The deleted default instance is retained hidden and keeps its old
    # zebra label chunks, so re-use fresh explicit labels for the re-added
    # VRF instead of colliding with the stale allocation.
    vrfs = config_section(frr_conf, "router bgp 99 vrf DONNA\n", "router bgp 99\n")
    vrfs = vrfs.replace("label vpn export 101", "label vpn export 111")
    vrfs = vrfs.replace("label vpn export 201", "label vpn export 211")
    vrfs = vrfs.replace("label vpn export 102", "label vpn export 112")
    vrfs = vrfs.replace("label vpn export 202", "label vpn export 212")
    write_config(vrfs_config, vrfs)
    r1.run("vtysh -f {}".format(vrfs_config))

    before = leak_count(r1)
    r1.run('vtysh -c "configure terminal" -c "router bgp 99" -c "end"')
    after = leak_count(r1)
    assert after - before == 6, "hidden re-add full re-leak count {} -> {}".format(
        before, after
    )

    summary = r1.vtysh_cmd("show bgp vrf all summary json", isjson=True)
    assert "default" in summary, "re-added default did not become visible"

    # Restore the default's own AF/VPN configuration, which was removed with
    # the old instance, before checking route equivalence.
    default_config = os.path.join(CWD, "r1/default-readd-generated.conf")
    write_config(default_config, config_section(frr_conf, "router bgp 99\n"))
    r1.run("vtysh -f {}".format(default_config))

    expected = {
        "ipv4": {"10.0.0.0/24", "10.0.1.0/24"},
        "ipv6": {"fd00:1::/64", "fd00:2::/64"},
    }
    assert wait_for_vpn_routes(r1, expected, ("DONNA", "EVA")), (
        "VPN routes missing after re-add: {}".format(expected)
    )

    config = os.path.join(CWD, "r1/reenter-generated.conf")
    write_reentry_config(config, 5)
    before = leak_count(r1)
    r1.run("vtysh -f {}".format(config))
    after = leak_count(r1)
    assert after == before, "post-re-add re-entry added full re-leaks: {} -> {}".format(
        before, after
    )


def test_vrf_delete_readd_no_full_releak():
    """VRF delete/re-add must not trigger the all-VRF walk."""
    tgen = get_topogen()
    if tgen.routers_have_failure():
        pytest.skip(tgen.errors)

    r1 = tgen.gears["r1"]
    r1.vtysh_cmd("debug bgp vpn leak-from-vrf")
    before = leak_count(r1)

    r1.vtysh_cmd("configure terminal\nno router bgp 99 vrf EVA\nend")
    after_delete = leak_count(r1)
    assert after_delete - before < 4, "VRF delete caused a full re-leak: {} -> {}".format(
        before, after_delete
    )

    before_entries = leak_entries(r1)
    r1.vtysh_cmd(
        "configure terminal\n"
        "router bgp 99 vrf EVA\n"
        " no bgp ebgp-requires-policy\n"
        " address-family ipv4 unicast\n"
        "  redistribute connected\n"
        "  rd vpn export 10.0.4.1:1\n"
        "  rt vpn export 10.0.4.1:102\n"
        "  rt vpn import 10.0.4.1:101\n"
        "  label vpn export 102\n"
        "  export vpn\n"
        "  import vpn\n"
        " exit-address-family\n"
        " address-family ipv6 unicast\n"
        "  redistribute connected\n"
        "  rd vpn export 10.0.4.1:1\n"
        "  rt vpn export 10.0.4.1:102\n"
        "  rt vpn import 10.0.4.1:101\n"
        "  label vpn export 202\n"
        "  export vpn\n"
        "  import vpn\n"
        " exit-address-family\n"
        "end"
    )
    new_entries = leak_entries(r1)[len(before_entries):]
    assert new_entries, "EVA re-add did not re-leak"
    assert all("vrf=VRF EVA" in line for line in new_entries), (
        "VRF re-add walked other VRFs: {}"
    ).format(new_entries)

    for afi, prefix in (("ipv4", "10.0.1.0/24"), ("ipv6", "fd00:2::/64")):
        test_func = partial(has_prefixes, r1, afi, {prefix}, vrf="EVA")
        _, result = topotest.run_and_expect(test_func, True, count=60, wait=1)
        assert result, "EVA lost {} route {} after re-add".format(afi, prefix)
