#ifndef _PAGE_HEAP_H_
#define _PAGE_HEAP_H_

heap pageheap_init(heap meta);
boolean pageheap_add_range(u64 base, u64 length);
void pageheap_init_done(void *virt_base, u64 max_page_size);
bytes pageheap_max_pagesize(void);
void pageheap_set_reserve(bytes reserve);
heap pageheap_unreserved(void);
void pageheap_range_foreach(range_handler rh);

boolean pageheap_report_init(thunk notify);
u64 pageheap_report_isolate(u64 *pages, u64 max, bytes reserve);
void pageheap_report_return(u64 *pages, u64 count, boolean reported);
boolean pageheap_report_pending(void);

#endif
