# SPDX-License-Identifier: GPL-2.0-or-later
import frrtest


class TestDlist(frrtest.TestMultiOut):
    program = "./test_dlist"


TestDlist.exit_cleanly()
