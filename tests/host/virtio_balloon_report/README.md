# Virtio-balloon free page reporting tests

Run `tests/host/virtio_balloon_report/run.sh` from the repository checkout. A
host C compiler with AddressSanitizer and UndefinedBehaviorSanitizer is
required; `CC` can select it. Build products are temporary and removed on exit.

The harness includes the production `virtio_balloon_report.inc` directly, with
mocked timers, bottom halves, virtqueue and page heap, and drives the page heap
notify, the kick, the report timer and the device completion by hand. It checks
that notifies coalesce into one kick, that the timer is never armed twice and
only one request is in flight, that full batches continue at once and partial
ones wait for the delay, that an out-of-memory request returns its pages
unreported and retries, that a device which never completes a request holds
its pages without a second request, and that the report lock is never taken
twice. The page heap side is covered by `ph_test_report` in
`kernel/test/unit/pageheap_test.c`.

The ordering is deterministic and does not replace a guest run: feature
negotiation, the queue index and the discard by Firecracker or QEMU are only
exercised by booting the kernel with a reporting balloon device.
