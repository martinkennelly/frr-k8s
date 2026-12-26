// SPDX-License-Identifier: GPL-2.0-or-later
/*
 * Test for the per-VRF loopback cache used by if_get_vrf_loopback().
 *
 * The cache must return exactly the same interface as a fresh
 * natural-name-order scan after every interface lifecycle change.
 */

#include <zebra.h>

#include "hook.h"
#include "if.h"
#include "stream.h"
#include "zclient.h"
#include "vrf.h"
#include "qobj.h"

#define TEST_VRF_ID 10
#define TEST_VRF_NAME "red"
#define TEST_VRF2_ID 20
#define TEST_VRF2_NAME "blue"
#define TEST_VRF3_ID 30
#define TEST_VRF3_NAME "green"
#define TEST_VRF4_ID 40
#define TEST_VRF4_NAME "yellow"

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

/* Drive the production zclient interface-state parser.  This is the same
 * entry point used for ZEBRA_INTERFACE_ADD/UP/DOWN/DELETE messages.
 */
static void zclient_state_update(struct interface *ifp, ifindex_t ifindex,
				 uint8_t status, uint64_t flags)
{
	struct stream *s = stream_new(128);
	char name[IFNAMSIZ + 1] = {};

	strlcpy(name, ifp->name, sizeof(name));
	stream_put(s, name, IFNAMSIZ);
	stream_putl(s, ifindex);
	stream_putc(s, status);
	stream_putq(s, flags);
	stream_putc(s, 0); /* ptm_enable */
	stream_putc(s, 0); /* ptm_status */
	stream_putl(s, 0); /* metric */
	stream_putl(s, 0); /* speed */
	stream_putl(s, 0); /* txqlen */
	stream_putl(s, 0); /* mtu */
	stream_putl(s, 0); /* mtu6 */
	stream_putl(s, 0); /* bandwidth */
	stream_putl(s, 0); /* link_ifindex */
	stream_putl(s, 0); /* ll_type */
	stream_putl(s, 0); /* hw_addr_len */
	stream_putc(s, 0); /* link_params_status */
	stream_set_getp(s, 0);

	assert(zebra_interface_state_read(s, ifp->vrf->vrf_id) == ifp);
	stream_free(s);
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
	check_cache(TEST_VRF2_ID, "destination primed");
	if_update_to_new_vrf(vrf_lo, TEST_VRF2_ID);
	check_cache(TEST_VRF_ID, "old VRF after move");
	check_cache(TEST_VRF2_ID, "new VRF after move");

	if_update_to_new_vrf(vrf_lo, TEST_VRF_ID);
	check_cache(TEST_VRF_ID, "old VRF after move back");
	check_cache(TEST_VRF2_ID, "new VRF after move back");
}

static void test_zclient_invalidation(void)
{
	struct interface *ifp;

	printf("\n== zclient production invalidation ==\n");
	vrf_get(TEST_VRF3_ID, TEST_VRF3_NAME);
	check_cache(TEST_VRF3_ID, "zclient empty VRF");

	ifp = make_if("aa-zclient", TEST_VRF3_ID, TEST_VRF3_NAME);
	check_cache(TEST_VRF3_ID, "zclient non-loopback");

	zclient_state_update(ifp, 0, 0, IFF_LOOPBACK);
	check_cache(TEST_VRF3_ID, "zclient flags loopback");

	zclient_state_update(ifp, 42, ZEBRA_INTERFACE_VRF_LOOPBACK, 0);
	check_cache(TEST_VRF3_ID, "zclient VRF status loopback");

	zclient_state_update(ifp, 42, 0, 0);
	check_cache(TEST_VRF3_ID, "zclient loopback cleared");

	zclient_state_update(ifp, IFINDEX_INTERNAL, 0, 0);
	check_cache(TEST_VRF3_ID, "zclient ifindex internal");
}

static void test_add_after_negative_without_manual_flush(void)
{
	struct interface *ifp;

	printf("\n== add after negative cache ==\n");
	vrf_get(TEST_VRF4_ID, TEST_VRF4_NAME);
	check_cache(TEST_VRF4_ID, "negative cache primed");

	ifp = make_if("aa-new", TEST_VRF4_ID, TEST_VRF4_NAME);
	check_cache(TEST_VRF4_ID, "new non-loopback keeps negative cache");

	zclient_state_update(ifp, 0, 0, IFF_LOOPBACK);
	check_cache(TEST_VRF4_ID, "zclient makes new interface loopback");
}

static struct interface *del_hook_lookup_result;

static int del_hook_lookup(struct interface *ifp)
{
	del_hook_lookup_result = if_get_vrf_loopback(ifp->vrf->vrf_id);
	return 0;
}

static void test_delete_hook_lookup(void)
{
	struct interface *doomed;
	struct interface *victim;

	printf("\n== lookup from if_del hook ==\n");
	doomed = make_if("aa-00hook", TEST_VRF_ID, TEST_VRF_NAME);
	set_vrf_loopback_status(doomed, true);
	check_cache(TEST_VRF_ID, "hook victim cached");

	victim = doomed;
	hook_register(if_del, del_hook_lookup);
	del_hook_lookup_result = victim;
	if_delete(&doomed);
	hook_unregister(if_del, del_hook_lookup);

	if (del_hook_lookup_result == victim) {
		fprintf(stderr, "FAIL if_del hook saw freed interface\n");
		failures++;
		return;
	}

	printf("ok if_del hook did not re-cache deleted interface\n");
	check_cache(TEST_VRF_ID, "after hook delete");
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
	test_zclient_invalidation();
	test_add_after_negative_without_manual_flush();
	test_ifindex_change();
	test_delete_cached();
	test_delete_hook_lookup();
	test_flush_helper();

	if (failures) {
		fprintf(stderr, "\n%d failure(s)\n", failures);
		return 1;
	}

	printf("\nAll loopback cache tests passed.\n");
	return 0;
}
