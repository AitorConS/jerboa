/* Host regression for the virtio-balloon free page reporting state machine.
 * It includes the production virtio_balloon_report.inc with mocked timers, bottom halves,
 * virtqueue and page heap, and drives the kick, timer and completion paths by hand. */
#include <assert.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef uint32_t u32;
typedef uint64_t u64;
typedef size_t bytes;
typedef bool boolean;
typedef u64 timestamp;
typedef void *thunk;
typedef void *timer_handler;
typedef void *vqfinish;
typedef struct mock_queue { int id; } *virtqueue;

#define INVALID_ADDRESS ((void *)-1)
#define PAGE_2M (2ull << 20)
#define VIRTIO_BALLOON_REPORT_DELAY_SEC 2
#define VIRTIO_BALLOON_REPORT_BATCH 16
#define BALLOON_MEMORY_MINIMUM (16ull << 20)

/* Kernel primitives used by the state machine. */
#define closure_func_basic(type, ret, name, ...) static ret name(void *self, ##__VA_ARGS__)
#define func_ss __func__
#define virtio_balloon_debug(x, ...) ((void)0)
#define seconds(s) ((timestamp)(s) * 1000000000ull)
#define memory_barrier() __sync_synchronize()
#define compare_and_swap_32(p, old, new) __sync_bool_compare_and_swap((p), (old), (new))
#define CLOCK_ID_MONOTONIC 1
#define timer_disabled ((u64)-1)
static void *kernel_timers = (void *)1;
static int warnings, errors;
#define msg_warn(...) (warnings++)
#define msg_err(...) (errors++)

struct spinlock { int held; };
struct timer { int armed; timestamp delay; timer_handler handler; };

static struct {
    virtqueue reportq;
    struct spinlock report_lock;
    boolean report_busy;
    u32 report_kick_queued;
    struct timer report_timer;
    int report_timer_task, report_notify, report_kick, report_complete;
    u64 report_count;
    u64 report_pages[VIRTIO_BALLOON_REPORT_BATCH];
} virtio_balloon;

/* The lock is never taken twice: the three paths that take it run from the runloop. */
static void spin_lock(struct spinlock *l) { assert(!l->held); l->held = 1; }
static void spin_unlock(struct spinlock *l) { assert(l->held); l->held = 0; }

static void register_timer(void *timers, struct timer *t, int clock, timestamp delay,
                           boolean absolute, timestamp interval, timer_handler h)
{
    assert(timers == kernel_timers && clock == CLOCK_ID_MONOTONIC);
    assert(!absolute && interval == 0);
    assert(t == &virtio_balloon.report_timer);
    assert(h == (timer_handler)&virtio_balloon.report_timer_task);
    assert(!t->armed); /* the report timer is never armed twice */
    t->armed = 1;
    t->delay = delay;
    t->handler = h;
}

static int bh_queued;
static void async_apply_bh(thunk t)
{
    assert(t == (thunk)&virtio_balloon.report_kick);
    bh_queued++;
}

/* Page heap model: maximum order pages are free and not reported, isolated for a report, or
 * reported. */
static u64 free_pages[1024];
static u64 nfree, nisolated, nreported, next_page = 0x40000000;
static thunk notify_thunk;
static boolean init_fails;

static boolean pageheap_report_init(thunk notify)
{
    if (init_fails)
        return false;
    notify_thunk = notify;
    return true;
}

static bytes pageheap_max_pagesize(void) { return PAGE_2M; }

static u64 pageheap_report_isolate(u64 *pages, u64 max, bytes reserve)
{
    assert(virtio_balloon.report_lock.held);
    assert(reserve == BALLOON_MEMORY_MINIMUM);
    u64 n = 0;
    while (n < max && nfree > 0)
        pages[n++] = free_pages[--nfree];
    nisolated += n;
    return n;
}

static void pageheap_report_return(u64 *pages, u64 count, boolean reported)
{
    assert(virtio_balloon.report_lock.held);
    assert(count <= nisolated);
    nisolated -= count;
    if (reported) {
        nreported += count;
    } else {
        for (u64 i = 0; i < count; i++)
            free_pages[nfree++] = pages[i];
    }
}

static boolean pageheap_report_pending(void) { return nfree > 0; }

/* Virtqueue model: at most one report request is in flight. */
struct mock_msg { u64 reserved, pushed; u64 phys[VIRTIO_BALLOON_REPORT_BATCH]; vqfinish done; };
typedef struct mock_msg *vqmsg;
static struct mock_queue reportq;
static vqmsg inflight;
static int live_msgs;
static boolean fail_alloc, fail_reserve;

static vqmsg allocate_vqmsg(virtqueue vq)
{
    assert(vq == &reportq);
    if (fail_alloc)
        return INVALID_ADDRESS;
    live_msgs++;
    return calloc(1, sizeof(struct mock_msg));
}

static void deallocate_vqmsg(virtqueue vq, vqmsg m)
{
    assert(vq == &reportq);
    live_msgs--;
    free(m);
}

static boolean vqmsg_reserve(vqmsg m, u64 count)
{
    if (fail_reserve)
        return false;
    assert(count <= VIRTIO_BALLOON_REPORT_BATCH);
    m->reserved = count;
    return true;
}

static void vqmsg_push(virtqueue vq, vqmsg m, u64 phys, bytes len, boolean write)
{
    assert(vq == &reportq);
    assert(write); /* the device writes (discards) the reported pages */
    assert(len == PAGE_2M);
    assert(m->pushed < m->reserved);
    m->phys[m->pushed++] = phys;
}

static void vqmsg_commit(virtqueue vq, vqmsg m, vqfinish done)
{
    assert(vq == &reportq);
    assert(m->pushed == m->reserved && m->pushed > 0);
    assert(done == (vqfinish)&virtio_balloon.report_complete);
    assert(!inflight); /* never two reports at once */
    m->done = done;
    inflight = m;
}

#include "virtio_balloon_report.inc"

/* Test drivers for the events the kernel would deliver. */
static void free_memory(u64 n)
{
    for (u64 i = 0; i < n; i++) {
        assert(nfree < sizeof(free_pages) / sizeof(free_pages[0]));
        free_pages[nfree++] = next_page;
        next_page += PAGE_2M;
    }
    virtio_balloon_report_notify(notify_thunk);
}

static void run_bh(void)
{
    assert(bh_queued == 1); /* notifies before the kick are coalesced */
    bh_queued = 0;
    virtio_balloon_report_kick(&virtio_balloon.report_kick);
}

static void fire_timer(void)
{
    assert(virtio_balloon.report_timer.armed);
    assert(virtio_balloon.report_timer.delay == seconds(VIRTIO_BALLOON_REPORT_DELAY_SEC));
    virtio_balloon.report_timer.armed = 0;
    virtio_balloon_report_timer_task(&virtio_balloon.report_timer_task, 0, 0);
}

static u64 device_complete(void)
{
    vqmsg m = inflight;
    assert(m);
    u64 n = m->pushed;
    assert(n == nisolated);
    for (u64 i = 0; i < n; i++)
        assert(m->phys[i] == virtio_balloon.report_pages[i]);
    inflight = NULL;
    deallocate_vqmsg(&reportq, m);
    virtio_balloon_report_complete(&virtio_balloon.report_complete, 0);
    return n;
}

static void assert_idle(void)
{
    assert(!virtio_balloon.report_busy);
    assert(!virtio_balloon.report_timer.armed);
    assert(!inflight && live_msgs == 0);
    assert(nisolated == 0);
    assert(!virtio_balloon.report_lock.held);
}

static void reset(u64 initially_free)
{
    memset(&virtio_balloon, 0, sizeof(virtio_balloon));
    virtio_balloon.reportq = &reportq;
    nfree = nisolated = nreported = 0;
    bh_queued = warnings = errors = live_msgs = 0;
    inflight = NULL;
    notify_thunk = NULL;
    init_fails = fail_alloc = fail_reserve = false;
    for (u64 i = 0; i < initially_free; i++) {
        free_pages[nfree++] = next_page;
        next_page += PAGE_2M;
    }
    virtio_balloon_start_reporting();
}

/* Memory free at attach time is reported once the delay passes. */
static void test_reports_memory_free_at_start(void)
{
    reset(5);
    assert(notify_thunk == (thunk)&virtio_balloon.report_notify);
    assert(virtio_balloon.report_busy && virtio_balloon.report_timer.armed);
    assert(!inflight); /* nothing is reported before the delay */
    fire_timer();
    assert(inflight && inflight->pushed == 5 && nisolated == 5 && nfree == 0);
    assert(device_complete() == 5);
    assert(nreported == 5);
    assert_idle();
}

/* A device without page heap support leaves reporting off. */
static void test_heap_without_reporting(void)
{
    init_fails = true;
    memset(&virtio_balloon, 0, sizeof(virtio_balloon));
    errors = 0;
    virtio_balloon_start_reporting();
    assert(errors == 1);
    assert(!virtio_balloon.report_busy && !virtio_balloon.report_timer.armed);
    init_fails = false;
}

/* Frees while idle coalesce into one kick, which arms the timer once. */
static void test_notify_coalesces(void)
{
    reset(0);
    fire_timer();
    assert_idle();
    free_memory(1);
    free_memory(1);
    free_memory(1);
    assert(bh_queued == 1);
    run_bh();
    assert(virtio_balloon.report_busy && virtio_balloon.report_timer.armed);
    /* A free after the kick ran queues a new kick, which finds the report busy. */
    free_memory(1);
    run_bh();
    assert(virtio_balloon.report_timer.armed);
    fire_timer();
    assert(device_complete() == 4);
    assert(nreported == 4);
    assert_idle();
}

/* A full batch is followed at once by the next one; the last partial batch ends the cycle. */
static void test_full_batch_continues(void)
{
    reset(2 * VIRTIO_BALLOON_REPORT_BATCH + 8);
    fire_timer();
    assert(device_complete() == VIRTIO_BALLOON_REPORT_BATCH);
    assert(inflight && !virtio_balloon.report_timer.armed);
    assert(device_complete() == VIRTIO_BALLOON_REPORT_BATCH);
    assert(inflight);
    assert(device_complete() == 8);
    assert(nreported == 2 * VIRTIO_BALLOON_REPORT_BATCH + 8);
    assert_idle();
}

/* Memory freed while a partial report is in flight is reported after another delay. */
static void test_free_during_report_reschedules(void)
{
    reset(3);
    fire_timer();
    assert(inflight);
    free_memory(2);
    run_bh();
    assert(!virtio_balloon.report_timer.armed); /* busy: the kick does nothing */
    assert(device_complete() == 3);
    assert(virtio_balloon.report_busy && virtio_balloon.report_timer.armed && !inflight);
    fire_timer();
    assert(device_complete() == 2);
    assert(nreported == 5);
    assert_idle();
}

/* Out of memory for the request: the pages go back unreported and the report is retried. */
static void test_out_of_memory_retries(boolean reserve)
{
    reset(4);
    if (reserve)
        fail_reserve = true;
    else
        fail_alloc = true;
    fire_timer();
    assert(!inflight && live_msgs == 0);
    assert(warnings == 1);
    assert(nisolated == 0 && nfree == 4 && nreported == 0);
    assert(virtio_balloon.report_busy && virtio_balloon.report_timer.armed);
    fail_alloc = fail_reserve = false;
    fire_timer();
    assert(device_complete() == 4);
    assert(nreported == 4);
    assert_idle();
}

/* Nothing to report ends the cycle, and the next free starts a new one. */
static void test_nothing_to_report(void)
{
    reset(0);
    fire_timer();
    assert_idle();
    assert(nreported == 0);
    free_memory(2);
    run_bh();
    assert(virtio_balloon.report_busy && virtio_balloon.report_timer.armed);
    fire_timer();
    assert(device_complete() == 2);
    assert_idle();
}

/* A device that never completes a request holds the isolated pages and stops reporting; no
 * second request is sent and the timer is not armed again. */
static void test_device_never_completes(void)
{
    reset(6);
    fire_timer();
    assert(inflight && nisolated == 6);
    for (int i = 0; i < 10; i++) {
        free_memory(1);
        run_bh();
    }
    assert(!virtio_balloon.report_timer.armed);
    assert(inflight && nisolated == 6 && nfree == 10);
    assert(virtio_balloon.report_busy);
    /* Completing late resumes reporting with the memory freed meanwhile. */
    assert(device_complete() == 6);
    assert(virtio_balloon.report_timer.armed);
    fire_timer();
    assert(device_complete() == 10);
    assert(nreported == 16);
    assert_idle();
}

/* A cancelled timer does nothing. */
static void test_disabled_timer(void)
{
    reset(2);
    virtio_balloon.report_timer.armed = 0;
    virtio_balloon_report_timer_task(&virtio_balloon.report_timer_task, 0, timer_disabled);
    assert(!inflight && nisolated == 0 && nfree == 2);
}

int main(void)
{
    test_reports_memory_free_at_start();
    test_heap_without_reporting();
    test_notify_coalesces();
    test_full_batch_continues();
    test_free_during_report_reschedules();
    test_out_of_memory_retries(false);
    test_out_of_memory_retries(true);
    test_nothing_to_report();
    test_device_never_completes();
    test_disabled_timer();
    return 0;
}
