/* Free page reporting state machine, included by virtio_balloon.c. It is kept apart so that
 * tests/host/virtio_balloon_report can run it on the host against mocked queues, timers and
 * page heap. */

static void virtio_balloon_report_schedule(timestamp delay)
{
    register_timer(kernel_timers, &virtio_balloon.report_timer, CLOCK_ID_MONOTONIC, delay, false,
                   0, (timer_handler)&virtio_balloon.report_timer_task);
}

/* Sends a report of free pages to the device; called with report_lock held and report_busy set,
 * which is cleared if there is nothing to report. */
static void virtio_balloon_report_start(void)
{
    u64 count = pageheap_report_isolate(virtio_balloon.report_pages, VIRTIO_BALLOON_REPORT_BATCH,
                                        BALLOON_MEMORY_MINIMUM);
    virtio_balloon_debug("%s: %ld pages\n", func_ss, count);
    if (count == 0) {
        virtio_balloon.report_busy = false;
        return;
    }
    virtqueue vq = virtio_balloon.reportq;
    vqmsg m = allocate_vqmsg(vq);
    if ((m == INVALID_ADDRESS) || !vqmsg_reserve(m, count)) {
        if (m != INVALID_ADDRESS)
            deallocate_vqmsg(vq, m);
        msg_warn("%s: out of memory, retrying", func_ss);
        pageheap_report_return(virtio_balloon.report_pages, count, false);
        virtio_balloon_report_schedule(seconds(VIRTIO_BALLOON_REPORT_DELAY_SEC));
        return;
    }
    bytes page_size = pageheap_max_pagesize();
    for (u64 i = 0; i < count; i++)
        vqmsg_push(vq, m, virtio_balloon.report_pages[i], page_size, true);
    virtio_balloon.report_count = count;
    vqmsg_commit(vq, m, (vqfinish)&virtio_balloon.report_complete);
}

closure_func_basic(vqfinish, void, virtio_balloon_report_complete,
                   u64 len)
{
    spin_lock(&virtio_balloon.report_lock);
    u64 count = virtio_balloon.report_count;
    virtio_balloon_debug("%s: %ld pages\n", func_ss, count);
    pageheap_report_return(virtio_balloon.report_pages, count, true);
    virtio_balloon.report_count = 0;
    if (!pageheap_report_pending())
        virtio_balloon.report_busy = false;
    else if (count == VIRTIO_BALLOON_REPORT_BATCH)
        /* the batch was full: continue with the remaining pages */
        virtio_balloon_report_start();
    else
        /* memory has been freed while the report was in flight */
        virtio_balloon_report_schedule(seconds(VIRTIO_BALLOON_REPORT_DELAY_SEC));
    spin_unlock(&virtio_balloon.report_lock);
}

closure_func_basic(timer_handler, void, virtio_balloon_report_timer_task,
                   u64 expiry, u64 overruns)
{
    if (overruns == timer_disabled)
        return;
    spin_lock(&virtio_balloon.report_lock);
    virtio_balloon_report_start();
    spin_unlock(&virtio_balloon.report_lock);
}

closure_func_basic(thunk, void, virtio_balloon_report_kick)
{
    virtio_balloon.report_kick_queued = false;
    memory_barrier();
    spin_lock(&virtio_balloon.report_lock);
    if (!virtio_balloon.report_busy) {
        virtio_balloon.report_busy = true;
        virtio_balloon_report_schedule(seconds(VIRTIO_BALLOON_REPORT_DELAY_SEC));
    }
    spin_unlock(&virtio_balloon.report_lock);
}

/* Called by the page heap, possibly in interrupt context, when memory has been freed. */
closure_func_basic(thunk, void, virtio_balloon_report_notify)
{
    if (compare_and_swap_32(&virtio_balloon.report_kick_queued, false, true))
        async_apply_bh((thunk)&virtio_balloon.report_kick);
}

static void virtio_balloon_start_reporting(void)
{
    if (!pageheap_report_init((thunk)&virtio_balloon.report_notify)) {
        msg_err("vtbln: page heap does not support free page reporting");
        return;
    }
    /* report the memory that is already free */
    spin_lock(&virtio_balloon.report_lock);
    virtio_balloon.report_busy = true;
    virtio_balloon_report_schedule(seconds(VIRTIO_BALLOON_REPORT_DELAY_SEC));
    spin_unlock(&virtio_balloon.report_lock);
}
