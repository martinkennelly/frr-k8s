# SPDX-License-Identifier: ISC
import frrtest


class TestIfLoopback(frrtest.TestMultiOut):
    program = "./test_if_loopback"


TestIfLoopback.exit_cleanly()
