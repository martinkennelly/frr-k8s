// SPDX-License-Identifier: GPL-2.0-or-later
/*
 * Regression test for dplane result requeue ordering.
 *
 * rib_process_dplane_results() drains the global result queue into a local
 * list, dispatches from the local head, and may yield while producers append
 * newer results to the global queue.  The requeue must put older local
 * results ahead of newer global results, otherwise same-route results can be
 * applied out of order and stale state can overwrite newer state.
 */

#include <zebra.h>

#include "typesafe.h"

PREDECL_DLIST(testlist);
struct item {
	uint32_t route;
	uint32_t seq;
	uint32_t state;
	struct testlist_item link;
};
DECLARE_DLIST(testlist, struct item, link);

static struct item items[8];

static struct item *make_item(int index, uint32_t route, uint32_t seq)
{
	struct item *item = &items[index];

	memset(item, 0, sizeof(*item));
	item->route = route;
	item->seq = seq;
	item->state = seq;
	return item;
}

/* Same O(1) splice used by dplane_ctx_list_append(). */
static void test_append(struct testlist_head *to, struct testlist_head *from)
{
	typesafe_dlist_concat(&to->dh, &from->dh);
}

/* Requeue sequence used by rib_process_dplane_results() on yield. */
static void requeue_older_first(struct testlist_head *global,
				struct testlist_head *local)
{
	test_append(local, global);
	test_append(global, local);
}

static void check_order(struct testlist_head *global, const uint32_t *expected,
			int count, uint32_t expected_final_state)
{
	struct item *item;
	uint32_t final_state = 0;
	int i = 0;

	while ((item = testlist_pop(global)) != NULL) {
		assert(i < count);
		assert(item->route == 1);
		assert(item->seq == expected[i]);
		final_state = item->state;
		i++;
	}
	assert(i == count);
	assert(final_state == expected_final_state);
}

static void test_requeue_preserves_fifo(void)
{
	struct testlist_head global, local;
	static const uint32_t expected[] = {11, 12};

	testlist_init(&global);
	testlist_init(&local);

	/* Consumer drained R1(seq10), R2(seq11) before dispatching R1. */
	testlist_add_tail(&local, make_item(0, 1, 10));
	testlist_add_tail(&local, make_item(1, 1, 11));
	/* Producer appended newer R3(seq12) while the consumer was busy. */
	testlist_add_tail(&global, make_item(2, 1, 12));

	/* Consumer yields after R1; R2 must stay ahead of R3. */
	(void)testlist_pop(&local);
	requeue_older_first(&global, &local);

	check_order(&global, expected, 2, 12);
	assert(testlist_count(&local) == 0);
}

static void test_requeue_with_empty_global(void)
{
	struct testlist_head global, local;
	static const uint32_t expected[] = {11};

	testlist_init(&global);
	testlist_init(&local);
	testlist_add_tail(&local, make_item(0, 1, 10));
	testlist_add_tail(&local, make_item(1, 1, 11));

	(void)testlist_pop(&local);
	requeue_older_first(&global, &local);

	check_order(&global, expected, 1, 11);
}

static void test_requeue_with_empty_local(void)
{
	struct testlist_head global, local;
	static const uint32_t expected[] = {12};

	testlist_init(&global);
	testlist_init(&local);
	testlist_add_tail(&global, make_item(0, 1, 12));

	requeue_older_first(&global, &local);

	check_order(&global, expected, 1, 12);
}

/*
 * The old tail-append requeue inverted the order: older R2 landed behind
 * newer R3, so stale same-route state (seq11) was applied after seq12.
 * Keep this case to prove the regression test distinguishes the two.
 */
static void test_old_tail_append_inverts_fifo(void)
{
	struct testlist_head global, local;
	static const uint32_t expected[] = {12, 11};

	testlist_init(&global);
	testlist_init(&local);
	testlist_add_tail(&local, make_item(0, 1, 10));
	testlist_add_tail(&local, make_item(1, 1, 11));
	testlist_add_tail(&global, make_item(2, 1, 12));

	(void)testlist_pop(&local);
	test_append(&global, &local);

	check_order(&global, expected, 2, 11);
}

int main(void)
{
	test_requeue_preserves_fifo();
	test_requeue_with_empty_global();
	test_requeue_with_empty_local();
	test_old_tail_append_inverts_fifo();
	return 0;
}
