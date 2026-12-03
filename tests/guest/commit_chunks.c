/* A sync of a file with more dirty ranges than one commit operation takes must
 * write all of them, even when some operations cannot be allocated.
 *
 * Boot with the root tuple option pagecache_fail_commit_ops:N (run.py
 * --option), which makes the next N allocations of a second or later commit
 * operation of a node fail as when the kernel is out of memory. The program
 * writes every other 4 KiB page of a preallocated file (RANGES separate dirty
 * ranges, several operations' worth) and fsyncs it: the fsync must succeed,
 * retrying the ranges left dirty. Boot the same disk again to check every
 * page. */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#define _GNU_SOURCE
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

#define PAGE 4096
#define RANGES 1024
#define PATH "/commit-chunks"

static void fill(unsigned char *b, long page)
{
    memset(b, 0, PAGE);
    if (page % 2 == 0)
        snprintf((char *)b, PAGE, "page %ld", page);
}

int main(void)
{
    setvbuf(stdout, 0, _IONBF, 0);
    unsigned char b[PAGE], want[PAGE];
    int fd = open(PATH, O_RDWR);
    if (fd >= 0) {
        for (long i = 0; i < 2 * RANGES; i++) {
            assert(pread(fd, b, PAGE, i * PAGE) == PAGE);
            fill(want, i);
            if (memcmp(b, want, PAGE)) {
                fprintf(stderr, "page %ld differs: %.32s\n", i, (char *)b);
                return 1;
            }
        }
        puts("COMMIT CHUNKS RESTART PASS");
        return 0;
    }
    assert(errno == ENOENT);
    fd = open(PATH, O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(fd >= 0);
    assert(fallocate(fd, 0, 0, 2 * RANGES * PAGE) == 0);
    assert(fsync(fd) == 0);
    for (long i = 0; i < 2 * RANGES; i += 2) {
        fill(b, i);
        assert(pwrite(fd, b, PAGE, i * PAGE) == PAGE);
    }
    int r = fsync(fd);
    if (r != 0) {
        fprintf(stderr, "fsync returned %d (%s), want 0\n", r, strerror(errno));
        return 1;
    }
    assert(close(fd) == 0);
    puts("COMMIT CHUNKS PASS");
    return 0;
}
