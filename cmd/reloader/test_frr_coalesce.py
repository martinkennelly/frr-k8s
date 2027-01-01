#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0

import importlib.util
import pathlib
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location(
    "frr_coalesce", pathlib.Path(__file__).with_name("frr-coalesce.py")
)
coalescer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(coalescer)


class TestCoalesce(unittest.TestCase):
    def test_order_and_empty_context(self):
        self.assertEqual(coalescer.coalesce_text("""router bgp 65000 vrf blue
 address-family ipv4 unicast
  network 192.0.2.0/24
 exit-address-family
exit
router bgp 65000 vrf blue
 address-family ipv4 unicast
  network 198.51.100.0/24
 exit
 address-family ipv6 unicast
 exit
exit
router bgp 65000 vrf red
exit
router bgp 65000 vrf blue
 address-family ipv4 unicast
  no network 192.0.2.0/24
 exit
exit
"""), """router bgp 65000 vrf blue
 address-family ipv4 unicast
  network 192.0.2.0/24
  network 198.51.100.0/24
 exit
 address-family ipv6 unicast
 exit
exit
router bgp 65000 vrf red
exit
router bgp 65000 vrf blue
 address-family ipv4 unicast
  no network 192.0.2.0/24
 exit
exit
""")

    def test_node_visits_grow_linearly(self):
        original = coalescer.coalesce

        def visits(count):
            source = "".join(
                f"router bgp 65000\n neighbor peer-{index} activate\nexit\n"
                for index in range(count)
            )
            visited = 0

            def count_nodes(nodes):
                nonlocal visited
                visited += len(nodes)
                return original(nodes)

            with patch.object(coalescer, "coalesce", count_nodes):
                output = coalescer.coalesce_text(source)
            self.assertEqual(output.count("router bgp 65000\n"), 1)
            self.assertEqual(output.count(" neighbor peer-"), count)
            return visited

        smaller, larger = visits(200), visits(400)
        self.assertLess(larger, 2.5 * smaller, (smaller, larger))


if __name__ == "__main__":
    unittest.main()
