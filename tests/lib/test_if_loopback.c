// SPDX-License-Identifier: GPL-2.0-or-later
/*
 * Test for the per-VRF loopback cache used by if_get_vrf_loopback().
 *
 * The cache must return exactly the same interface as a fresh
 * natural-name-order scan after every interface lifecycle change.
 */

#include <zebra.h>

#include "if.h"
#include "vrf.h"
#include "qobj.h"

#define TEST_VRF_ID 10
#define TEST_VRF_NAME "red"
#define TEST_VRF2_ID 20
#define TEST_VRF2_NAME "blue"

static int failures;

static struct interface *fresh_scan(vrf_id_t vrf_id)
{
	struct vrf *vrf = vrf_lookup_by_id(vrf_id);
	struct interface *ifp;

	if (!vrf)
		return NULL;

	FOR_ALL_INTERFACES (vrf, ifp) {
		if (if_is_loopback(ifp))
			return ifp;
	}

	return NULL;
}

static void check_cache(vrf_id_t vrf_id, const char *what)
{
	struct vrf *vrf = vrf_lookup_by_id(vrf_id);
	struct interface *cached = if_get_vrf_loopback(vrf_id);
	struct interface *fresh = fresh_scan(vrf_id);

	if (cached != fresh) {
		fprintf(stderr, "FAIL %s: cached %s, fresh scan %s\n", what,
			cached ? cached->name : "(null)",
			fresh ? fresh->name : "(null)");
		failures++;
		return;
	}

	if (vrf && (!vrf->loopback_cache_valid || vrf->loopback_cache != fresh)) {
		fprintf(stderr, "FAIL %s: cache fields not populated\n", what);
		failures++;
		return;
	}

	printf("ok %s -> %s\n", what, fresh ? fresh->name : "(null)");
}

static struct interface *make_if(const char *name, vrf_id_t vrf_id,
				 const char *vrf_name)
{
	struct interface *ifp = if_get_by_name(name, vrf_id, vrf_name);

	assert(ifp);
	return ifp;
}

static void set_loopback_flags(struct interface *ifp, uint64_t flags)
{
	ifp->flags = flags;
	if_vrf_loopback_cache_flush(ifp->vrf);
}

static void set_vrf_loopback_status(struct interface *ifp, bool enable)
{
	if (enable)
		SET_FLAG(ifp->status, ZEBRA_INTERFACE_VRF_LOOPBACK);
	else
		UNSET_FLAG(ifp->status, ZEBRA_INTERFACE_VRF_LOOPBACK);

	if_vrf_loopback_cache_flush(ifp->vrf);
}

static void test_empty_and_negative_cache(void)
{
	struct vrf *vrf;

	printf("\n== empty and negative cache ==\n");
	check_cache(TEST_VRF_ID, "missing VRF");

	vrf = vrf_get(TEST_VRF_ID, TEST_VRF_NAME);
	assert(vrf);
	check_cache(TEST_VRF_ID, "empty VRF");
	assert(vrf->loopback_cache_valid);
	assert(vrf->loopback_cache == NULL);

	make_if("eth0", TEST_VRF_ID, TEST_VRF_NAME);
	check_cache(TEST_VRF_ID, "non-loopback only");
	assert(vrf->loopback_cache_valid);
	assert(vrf->loopback_cache == NULL);
}

static void test_name_order_and_flag_transitions(void)
{
	struct interface *lo, *aa, *zz;

	printf("\n== name order and flag transitions ==\n");
	lo = make_if("lo", TEST_VRF_ID, TEST_VRF_NAME);
	set_loopback_flags(lo, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "ordinary loopback");

	/* Create in reverse natural-name order to prove selection is by name,
	 * not creation order.
	 */
	zz = make_if("zz-loop", TEST_VRF_ID, TEST_VRF_NAME);
	set_loopback_flags(zz, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "later-sorting loopback");

	aa = make_if("aa-loop", TEST_VRF_ID, TEST_VRF_NAME);
	set_loopback_flags(aa, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "earlier-sorting loopback");

	set_loopback_flags(aa, 0);
	check_cache(TEST_VRF_ID, "earlier loopback became non-loopback");

	set_loopback_flags(aa, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "earlier loopback restored");

	set_loopback_flags(lo, 0);
	check_cache(TEST_VRF_ID, "middle loopback became non-loopback");

	set_loopback_flags(zz, 0);
	check_cache(TEST_VRF_ID, "last loopback became non-loopback");

	set_loopback_flags(zz, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "last loopback restored");
}

static void test_vrf_device_loopback(void)
{
	struct interface *vrf_lo;

	printf("\n== VRF device loopback ==\n");
	vrf_lo = make_if("aa-0vrf-red", TEST_VRF_ID, TEST_VRF_NAME);
	set_vrf_loopback_status(vrf_lo, true);
	check_cache(TEST_VRF_ID, "VRF device loopback");

	set_vrf_loopback_status(vrf_lo, false);
	check_cache(TEST_VRF_ID, "VRF device loopback cleared");

	set_vrf_loopback_status(vrf_lo, true);
	check_cache(TEST_VRF_ID, "VRF device loopback restored");
}

static void test_vrf_move(void)
{
	struct interface *vrf_lo;

	printf("\n== VRF move ==\n");
	vrf_lo = make_if("aa-0vrf-move", TEST_VRF_ID, TEST_VRF_NAME);
	set_vrf_loopback_status(vrf_lo, true);
	check_cache(TEST_VRF_ID, "before move");

	vrf_get(TEST_VRF2_ID, TEST_VRF2_NAME);
	if_update_to_new_vrf(vrf_lo, TEST_VRF2_ID);
	check_cache(TEST_VRF_ID, "old VRF after move");
	check_cache(TEST_VRF2_ID, "new VRF after move");

	if_update_to_new_vrf(vrf_lo, TEST_VRF_ID);
	check_cache(TEST_VRF_ID, "old VRF after move back");
	check_cache(TEST_VRF2_ID, "new VRF after move back");
}

static void test_ifindex_change(void)
{
	struct interface *lo = if_get_vrf_loopback(TEST_VRF_ID);

	printf("\n== ifindex change ==\n");
	assert(lo);
	set_loopback_flags(lo, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "before ifindex change");

	assert(if_set_index(lo, 42) == 0);
	check_cache(TEST_VRF_ID, "after ifindex change");

	assert(if_set_index(lo, IFINDEX_INTERNAL) == 0);
	check_cache(TEST_VRF_ID, "after ifindex back to internal");
}

static void test_delete_cached(void)
{
	struct interface *doomed;

	printf("\n== delete while cached ==\n");
	doomed = make_if("aa-00doomed", TEST_VRF_ID, TEST_VRF_NAME);
	set_vrf_loopback_status(doomed, true);
	check_cache(TEST_VRF_ID, "doomed loopback cached");

	if_delete(&doomed);
	assert(doomed == NULL);
	check_cache(TEST_VRF_ID, "after cached loopback delete");
}

static void test_flush_helper(void)
{
	struct vrf *vrf = vrf_lookup_by_id(TEST_VRF_ID);
	struct interface *lo = if_lookup_by_name("lo", TEST_VRF_ID);

	printf("\n== explicit flush helper ==\n");
	assert(vrf && lo);
	set_loopback_flags(lo, IFF_LOOPBACK);
	check_cache(TEST_VRF_ID, "before explicit flush");

	vrf->loopback_cache = NULL;
	vrf->loopback_cache_valid = false;
	check_cache(TEST_VRF_ID, "after manual invalidation");

	if_vrf_loopback_cache_flush(NULL);
	check_cache(TEST_VRF_ID, "NULL flush is harmless");
}

int main(void)
{
	qobj_init();
	vrf_init(NULL, NULL, NULL, NULL);

	test_empty_and_negative_cache();
	test_name_order_and_flag_transitions();
	test_vrf_device_loopback();
	test_vrf_move();
	test_ifindex_change();
	test_delete_cached();
	test_flush_helper();

	if (failures) {
		fprintf(stderr, "\n%d failure(s)\n", failures);
		return 1;
	}

	printf("\nAll loopback cache tests passed.\n");
	return 0;
}
