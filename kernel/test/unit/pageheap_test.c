#include <runtime.h>
#include <sys/mman.h>

#include "../test_utils.h"

#define PH_TEST_MAX_PAGESIZE    PAGESIZE_2M

static u64 ph_test_range(heap h, void *mem_base, range r, u64 max_page_size)
{
    heap ph = pageheap_init(h);
    u64 len = range_span(r);
    u64 addrs[4096];
    u64 last_allocated = 0, max_allocated = 0;
    boolean heap_filled = false;

    test_assert(pageheap_add_range(r.start, len));
    test_assert(!pageheap_add_range(r.start, PAGESIZE));    /* overlaps the already-added range */
    pageheap_init_done(mem_base, max_page_size);
    for (u64 alloc_size = PAGESIZE; alloc_size > 0; alloc_size <<= 1) {
        u64 align = MAX(alloc_size, max_page_size) / PAGESIZE - 1;
        int page_count;
        u64 allocated = 0;

        for (page_count = 0; page_count < _countof(addrs); page_count++) {
            u64 p = allocate_u64(ph, alloc_size);

            if (p != INVALID_PHYSICAL) {
                test_assert((p >= r.start) && (p + alloc_size <= r.end));
                test_assert(!(p & align));
                addrs[page_count] = p;
                allocated += alloc_size;
            } else {
                break;
            }
        }
        test_assert(heap_allocated(ph) == allocated);
        test_assert(allocated < len);   /* there is a non-null overhead in the heap */
        if (last_allocated != 0)
            test_assert(allocated <= last_allocated);   /* due to the larger alloc size */
        if (page_count < _countof(addrs)) {
            /* The last allocation request failed, i.e. all available pages of the current alloc
             * size have been allocated. */
            if (alloc_size == PAGESIZE)
                heap_filled = true;
            last_allocated = allocated;
        }
        if (allocated > max_allocated)
            max_allocated = allocated;

        for (int page = page_count - 1; page >= 0; page--)
            deallocate_u64(ph, addrs[page], alloc_size);
        test_assert(heap_allocated(ph) == 0);

        /* Re-do the same allocation requests as above, and verify that the same amount of memory
         * can be allocated (i.e. no memory has been leaked). */
        for (page_count = 0; page_count < _countof(addrs); page_count++) {
            u64 p = allocate_u64(ph, alloc_size);

            if (p != INVALID_PHYSICAL)
                addrs[page_count] = p;
            else
                break;
        }
        test_assert(page_count * alloc_size == allocated);

        for (int page = 0; page < page_count; page++)
            deallocate_u64(ph, addrs[page], alloc_size);
        test_assert(heap_allocated(ph) == 0);
    }

    if (heap_filled) {
        u64 sizes[_countof(addrs)];
        u64 p;
        int page_count = 0;

        /* Allocate all heap memory, starting with the largest alloc size and falling back to
         * smaller sizes on allocation failure. */
        last_allocated = 0;
        for (u64 alloc_size = max_page_size; alloc_size >= PAGESIZE; alloc_size >>= 1) {
            while ((p = allocate_u64(ph, alloc_size)) != INVALID_PHYSICAL) {
                addrs[page_count] = p;
                sizes[page_count] = alloc_size;
                page_count++;
                last_allocated += alloc_size;
            }
        }
        test_assert(last_allocated >= max_allocated);
        max_allocated = last_allocated;
        for (int page = 0; page < page_count; page++)
            deallocate_u64(ph, addrs[page], sizes[page]);
        test_assert(heap_allocated(ph) == 0);

        /* Allocate all heap memory using the smallest alloc size, and verify that the same amount
         * of memory as above can be allocated. */
        page_count = 0;
        last_allocated = 0;
        while ((p = allocate_u64(ph, PAGESIZE)) != INVALID_PHYSICAL) {
            addrs[page_count++] = p;
            last_allocated += PAGESIZE;
        }
        test_assert(last_allocated == max_allocated);
        for (int page = 0; page < page_count; page++)
            deallocate_u64(ph, addrs[page], PAGESIZE);
    }

    return max_allocated;
}

static void ph_test_basic(heap h, void *mem_base, u64 mem_size, u64 max_page_size)
{
    range r;

    for (r.start = 0; r.start <= max_page_size;) {
        u64 max_allocated[find_order(mem_size)];
        int range_len = 0;

        for (r.end = r.start + PAGESIZE; r.end <= mem_size; r.end *= 2) {
            max_allocated[range_len] = ph_test_range(h, mem_base, r, max_page_size);
            if (range_len > 0)
                test_assert(max_allocated[range_len] >= max_allocated[range_len - 1]);
            range_len++;
        }
        if (r.start == 0)
            r.start = PAGESIZE;
        else
            r.start *= 2;
    }
}

/* Test the most-recently-used allocation algorithm. */
static void ph_test_mru(heap h, void *mem_base, u64 mem_size)
{
    heap ph = pageheap_init(h);
    u64 addrs[2048];
    u64 p;
    u64 unaligned_base = 0, unaligned_len = 0;

    test_assert(pageheap_add_range(0, 3 * PH_TEST_MAX_PAGESIZE));
    pageheap_init_done(mem_base, PH_TEST_MAX_PAGESIZE);

    for (u64 alloc_size = PAGESIZE; alloc_size <= PH_TEST_MAX_PAGESIZE; alloc_size <<= 1) {
        int page_count;

        for (page_count = 0; page_count < _countof(addrs); page_count++) {
            p = allocate_u64(ph, alloc_size);

            if (p != INVALID_PHYSICAL)
                addrs[page_count] = p;
            else
                break;
        }
        test_assert(page_count >= 2);
        for (int page = page_count - 1; page >= 0; page--)
            deallocate_u64(ph, addrs[page], alloc_size);
        /* Verify that memory areas are allocated in reverse order compared to the oder of the last
         * deallocations. */
        for (page_count = 0; page_count < _countof(addrs); page_count++) {
            p = allocate_u64(ph, alloc_size);

            if (p != INVALID_PHYSICAL)
                test_assert(p == addrs[page_count]);
            else
                break;
        }
        for (int page = 0; page < page_count; page++)
            deallocate_u64(ph, addrs[page], alloc_size);
    }

    /* Verify that the same memory area is reused across different allocation sizes. */
    while (true) {
        /* To ensure the heap does not have free pages smaller than the maximum page size, allocate
         * small pages until an address aligned to the maximum page sizes is returned. */
        p = allocate_u64(ph, PAGESIZE);
        if (p & (PH_TEST_MAX_PAGESIZE - 1)) {
            if (unaligned_len == 0)
                unaligned_base = p;
            unaligned_len += PAGESIZE;
        } else {
            deallocate_u64(ph, p, PAGESIZE);
            break;
        }
    }
    for (u64 alloc_size = PH_TEST_MAX_PAGESIZE; alloc_size >= PAGESIZE; alloc_size >>= 1) {
        int alloc_count = PH_TEST_MAX_PAGESIZE / alloc_size;

        for (int i = 0; i < alloc_count; i++)
            test_assert(allocate_u64(ph, alloc_size) == p + i * alloc_size);
        for (int i = alloc_count - 1; i >= 0; i--)
            deallocate_u64(ph, p + i * alloc_size, alloc_size);
    }
    for (u64 alloc_size = PAGESIZE * 2; alloc_size <= PH_TEST_MAX_PAGESIZE; alloc_size <<= 1) {
        int alloc_count = PH_TEST_MAX_PAGESIZE / alloc_size;

        for (int i = 0; i < alloc_count; i++)
            test_assert(allocate_u64(ph, alloc_size) == p + i * alloc_size);
        for (int i = alloc_count - 1; i >= 0; i--)
            deallocate_u64(ph, p + i * alloc_size, alloc_size);
    }
    if (unaligned_len != 0)
        deallocate_u64(ph, unaligned_base, unaligned_len);
}

/* Test allocation and deallocation size values that are not power-of-2 (and thus are split into
 * multiple pages with different sizes). */
static void ph_test_multipage(heap h, void *mem_base, u64 mem_size)
{
    heap ph = pageheap_init(h);
    u64 base;

    test_assert(pageheap_add_range(0, 2 * PH_TEST_MAX_PAGESIZE));
    pageheap_init_done(mem_base, PH_TEST_MAX_PAGESIZE);

    /* Allocate a non-power-of-2 size and verify that the next memory area is still available for
     * subsequent allocations. */
    for (u64 alloc_size = 3 * PAGESIZE; alloc_size < PH_TEST_MAX_PAGESIZE; alloc_size += PAGESIZE) {
        u64 total_size = U64_FROM_BIT(find_order(alloc_size));
        u64 next_offset, next_size;

        if (alloc_size == total_size)
            continue;
        base = allocate_u64(ph, alloc_size);
        next_offset = alloc_size;
        do {
            next_size = 1 << lsb(next_offset);
            test_assert(allocate_u64(ph, next_size) == base + next_offset);
            next_offset += next_size;
        } while (next_offset < total_size);
        deallocate_u64(ph, base, total_size);
        test_assert(heap_allocated(ph) == 0);
    }

    /* Allocate a single large page and deallocate it in smaller chunks. */
    for (u64 boundary = PAGESIZE; boundary < PH_TEST_MAX_PAGESIZE; boundary += PAGESIZE) {
        base = allocate_u64(ph, PH_TEST_MAX_PAGESIZE);
        deallocate_u64(ph, base, boundary);
        test_assert(heap_allocated(ph) == PH_TEST_MAX_PAGESIZE - boundary);
        deallocate_u64(ph, base + boundary, PH_TEST_MAX_PAGESIZE - boundary);
        test_assert(heap_allocated(ph) == 0);
    }
    for (u64 offset = 0; offset < PH_TEST_MAX_PAGESIZE; offset += PAGESIZE) {
        test_assert(allocate_u64(ph, PH_TEST_MAX_PAGESIZE) == base);
        deallocate_u64(ph, base + offset, PAGESIZE);
        test_assert(heap_allocated(ph) == PH_TEST_MAX_PAGESIZE - PAGESIZE);
        if (offset > 0)
            deallocate_u64(ph, base, offset);
        if (offset + PAGESIZE < PH_TEST_MAX_PAGESIZE)
            deallocate_u64(ph, base + offset + PAGESIZE, PH_TEST_MAX_PAGESIZE - offset - PAGESIZE);
        test_assert(heap_allocated(ph) == 0);
    }
}

closure_function(1, 0, void, ph_test_report_notify,
                 int *, count)
{
    (*bound(count))++;
}

static boolean ph_test_contains(u64 *pages, u64 count, u64 p)
{
    for (u64 i = 0; i < count; i++)
        if (pages[i] == p)
            return true;
    return false;
}

/* Test free page reporting. */
static void ph_test_report(heap h, void *mem_base, u64 mem_size)
{
    const u64 page_size = PH_TEST_MAX_PAGESIZE;
    u64 allocs[64], reported[64];
    int notifications = 0;
    heap ph;
    u64 n, count, p;

    /* Reporting needs maximum-order pages of at least 2 MB. */
    ph = pageheap_init(h);
    test_assert(pageheap_add_range(0, 8 * MB));
    pageheap_init_done(mem_base, page_size / 2);
    test_assert(!pageheap_report_init(closure(h, ph_test_report_notify, &notifications)));

    ph = pageheap_init(h);
    test_assert(pageheap_add_range(0, 32 * page_size));
    pageheap_init_done(mem_base, page_size);
    test_assert(pageheap_report_init(closure(h, ph_test_report_notify, &notifications)));
    /* memory that was free before reporting was enabled is pending */
    test_assert(pageheap_report_pending());
    for (n = 0; n < _countof(allocs); n++) {
        p = allocate_u64(ph, page_size);
        if (p == INVALID_PHYSICAL)
            break;
        allocs[n] = p;
    }
    test_assert(n > 4);
    count = pageheap_report_isolate(reported, _countof(reported), 0);
    test_assert(count == 0);
    test_assert(!pageheap_report_pending());

    /* Freeing pages notifies once until the next isolation. */
    for (u64 i = 0; i < n; i++)
        deallocate_u64(ph, allocs[i], page_size);
    test_assert(notifications == 1);
    test_assert(pageheap_report_pending());

    /* Isolation in batches: the report stays pending until all pages have been isolated. */
    count = pageheap_report_isolate(reported, 2, 0);
    test_assert(count == 2);
    test_assert(pageheap_report_pending());
    test_assert(heap_allocated(ph) == 2 * page_size);
    count += pageheap_report_isolate(reported + 2, _countof(reported) - 2, 0);
    test_assert(count == n);
    test_assert(!pageheap_report_pending());
    test_assert(heap_allocated(ph) == n * page_size);
    for (u64 i = 0; i < n; i++) {
        test_assert(!(reported[i] & (page_size - 1)));
        test_assert(ph_test_contains(allocs, n, reported[i]));
        for (u64 j = 0; j < i; j++)
            test_assert(reported[i] != reported[j]);
    }
    /* isolated pages cannot be allocated */
    test_assert(allocate_u64(ph, page_size) == INVALID_PHYSICAL);
    pageheap_report_return(reported, count, true);
    test_assert(heap_allocated(ph) == 0);
    test_assert(notifications == 1);

    /* Reported pages are not reported again. */
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 0);

    /* Pages that could not be reported are reported again. */
    p = allocate_u64(ph, page_size);
    deallocate_u64(ph, p, page_size);
    test_assert(notifications == 2);
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 1);
    test_assert(!pageheap_report_pending());
    pageheap_report_return(reported, 1, false);
    test_assert(pageheap_report_pending());
    test_assert(heap_allocated(ph) == 0);
    test_assert(allocate_u64(ph, page_size) == p);  /* unreported pages come first */
    deallocate_u64(ph, p, page_size);
    test_assert(notifications == 2);
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 1);
    test_assert(reported[0] == p);
    pageheap_report_return(reported, 1, true);
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 0);

    /* A reported page that is allocated and freed must be reported again. */
    p = allocate_u64(ph, page_size);
    test_assert(p != INVALID_PHYSICAL);
    deallocate_u64(ph, p, page_size);
    test_assert(notifications == 3);
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 1);
    test_assert(reported[0] == p);
    pageheap_report_return(reported, 1, true);

    /* Same for a page that is split by a small allocation and coalesces again when freed. Small
     * pages next to the area header are used first: allocate until a page of the maximum order is
     * split. */
    u64 small_base = INVALID_PHYSICAL, small_len = 0;
    while (true) {
        p = allocate_u64(ph, PAGESIZE);
        test_assert(p != INVALID_PHYSICAL);
        if (!(p & (page_size - 1)))
            break;
        if (small_base == INVALID_PHYSICAL)
            small_base = p;
        test_assert(p == small_base + small_len);
        small_len += PAGESIZE;
    }
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 0);
    deallocate_u64(ph, p, PAGESIZE);
    test_assert(notifications == 4);
    test_assert(pageheap_report_isolate(reported, _countof(reported), 0) == 1);
    test_assert(reported[0] == p);
    pageheap_report_return(reported, 1, true);
    if (small_len)
        deallocate_u64(ph, small_base, small_len);

    /* Allocations prefer pages that have not been reported. */
    for (u64 i = 0; i < n; i++) {
        allocs[i] = allocate_u64(ph, page_size);
        test_assert(allocs[i] != INVALID_PHYSICAL);
    }
    test_assert(allocate_u64(ph, page_size) == INVALID_PHYSICAL);
    for (u64 i = 0; i < n; i++)
        deallocate_u64(ph, allocs[i], page_size);
    count = pageheap_report_isolate(reported, n / 2, 0);
    test_assert(count == n / 2);
    pageheap_report_return(reported, count, true);
    for (u64 i = 0; i < n - count; i++) {
        p = allocate_u64(ph, page_size);
        test_assert(p != INVALID_PHYSICAL);
        test_assert(!ph_test_contains(reported, count, p));
        allocs[i] = p;
    }
    p = allocate_u64(ph, page_size);
    test_assert(ph_test_contains(reported, count, p));
    deallocate_u64(ph, p, page_size);
    for (u64 i = 0; i < n - count; i++)
        deallocate_u64(ph, allocs[i], page_size);

    /* Isolation keeps the requested amount of memory free. */
    test_assert(heap_allocated(ph) == 0);
    u64 free = heap_total(ph);
    count = pageheap_report_isolate(reported, _countof(reported), free - 3 * page_size);
    test_assert(count == 3);
    test_assert(heap_total(ph) - heap_allocated(ph) == free - 3 * page_size);
    test_assert(!pageheap_report_pending());
    pageheap_report_return(reported, count, true);
    test_assert(heap_allocated(ph) == 0);
}

/* The unreserved view must leave the reserved max-size pages free, and only them, to the heap
 * itself. */
static void ph_test_reserve(heap h, void *mem_base, u64 mem_size)
{
#define PH_TEST_RESERVED_BLOCKS 4
    const int reserved = PH_TEST_RESERVED_BLOCKS;
    const u64 pages_per_block = PH_TEST_MAX_PAGESIZE / PAGESIZE;
    heap ph = pageheap_init(h);
    test_assert(pageheap_add_range(0, 16 * PH_TEST_MAX_PAGESIZE));
    pageheap_init_done(mem_base, PH_TEST_MAX_PAGESIZE);
    pageheap_set_reserve(reserved * PH_TEST_MAX_PAGESIZE);
    heap uh = pageheap_unreserved();

    /* Scattered allocations take every page but the reserved blocks. */
    u64 *addrs = malloc(16 * pages_per_block * sizeof(u64));
    test_assert(addrs);
    u64 count = 0, p;
    while ((p = allocate_u64(uh, PAGESIZE)) != INVALID_PHYSICAL)
        addrs[count++] = p;
    test_assert(heap_allocated(ph) == count * PAGESIZE);
    test_assert(allocate_u64(uh, PH_TEST_MAX_PAGESIZE) == INVALID_PHYSICAL);
    u64 blocks[PH_TEST_RESERVED_BLOCKS];
    for (int i = 0; i < reserved; i++) {
        blocks[i] = allocate_u64(ph, PH_TEST_MAX_PAGESIZE);
        test_assert(blocks[i] != INVALID_PHYSICAL);
    }
    test_assert(allocate_u64(ph, PAGESIZE) == INVALID_PHYSICAL);    /* nothing else was left */

    /* A block given back is reserved again; a scattered page given back is not. */
    deallocate_u64(ph, blocks[0], PH_TEST_MAX_PAGESIZE);
    test_assert(allocate_u64(uh, PAGESIZE) == INVALID_PHYSICAL);
    deallocate_u64(uh, addrs[--count], PAGESIZE);
    test_assert(allocate_u64(uh, PAGESIZE) == addrs[count]);
    count++;

    /* Pages freed into a whole block above the reserve can be taken again. */
    for (int i = 1; i < reserved; i++)
        deallocate_u64(ph, blocks[i], PH_TEST_MAX_PAGESIZE);
    u64 per_block[16] = {0};
    u64 full = 16;
    for (u64 i = 0; i < count; i++) {
        if (++per_block[addrs[i] / PH_TEST_MAX_PAGESIZE] == pages_per_block)
            full = addrs[i] / PH_TEST_MAX_PAGESIZE;
    }
    test_assert(full < 16);
    u64 freed = 0;
    for (u64 i = 0; i < count; i++) {
        if (addrs[i] / PH_TEST_MAX_PAGESIZE == full) {
            deallocate_u64(uh, addrs[i], PAGESIZE);
            addrs[i] = INVALID_PHYSICAL;
            freed++;
        }
    }
    test_assert(freed == pages_per_block);
    p = allocate_u64(uh, PH_TEST_MAX_PAGESIZE);
    test_assert(p != INVALID_PHYSICAL);
    test_assert(allocate_u64(uh, PAGESIZE) == INVALID_PHYSICAL);
    deallocate_u64(uh, p, PH_TEST_MAX_PAGESIZE);

    /* Without a reserve, the view takes everything. */
    pageheap_set_reserve(0);
    u64 taken = 0;
    while ((p = allocate_u64(uh, PAGESIZE)) != INVALID_PHYSICAL)
        taken++;
    test_assert(taken == (reserved + 1) * pages_per_block);
    free(addrs);
}

int main(int argc, char **argv)
{
    heap h = init_process_runtime();
    const u64 mem_size = 512 * MB;
    void *mem_base = mmap(NULL, mem_size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS,
                          -1, 0);

    test_assert(mem_base != MAP_FAILED);
    for (u64 max_page_size = PAGESIZE; max_page_size <= PH_TEST_MAX_PAGESIZE; max_page_size <<= 1)
        ph_test_basic(h, mem_base, mem_size, max_page_size);
    ph_test_mru(h, mem_base, mem_size);
    ph_test_multipage(h, mem_base, mem_size);
    ph_test_report(h, mem_base, mem_size);
    ph_test_reserve(h, mem_base, mem_size);
    munmap(mem_base, mem_size);
    return 0;
}
