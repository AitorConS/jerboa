/* A failed allocation for a write's publication must fail that write, not the
 * kernel, and leave the file usable.
 *
 * Boot with the root tuple option tfs_fail_pub_entries:1 (run.py --option),
 * which makes the next publication entry the filesystem creates fail as when
 * the kernel is out of memory. The first write into a preallocated file needs
 * one: its fsync must report an error (EIO) and return. The same blocks are
 * then written again and synced. A kernel whose error path loses the write's
 * completion hangs in the first fsync. Boot the same disk again to check that
 * the rewritten blocks persisted. */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#define _GNU_SOURCE
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

#define BLOCK 4096
#define BLOCKS 16
#define PATH "/pub-enomem"

static void fill(unsigned char *b, long block, int pass)
{
    memset(b, 0, BLOCK);
    snprintf((char *)b, BLOCK, "block %ld pass %d", block, pass);
}

static int write_all(int fd, int pass)
{
    unsigned char b[BLOCK];
    for (long i = 0; i < BLOCKS; i++) {
        fill(b, i, pass);
        assert(pwrite(fd, b, BLOCK, i * BLOCK) == BLOCK);
    }
    return fsync(fd);
}

int main(void)
{
    setvbuf(stdout, 0, _IONBF, 0);
    unsigned char b[BLOCK], want[BLOCK];
    int fd = open(PATH, O_RDWR);
    if (fd >= 0) {
        for (long i = 0; i < BLOCKS; i++) {
            assert(pread(fd, b, BLOCK, i * BLOCK) == BLOCK);
            fill(want, i, 2);
            if (memcmp(b, want, BLOCK)) {
                fprintf(stderr, "block %ld differs: %.32s\n", i, (char *)b);
                return 1;
            }
        }
        puts("PUB ENOMEM RESTART PASS");
        return 0;
    }
    assert(errno == ENOENT);
    fd = open(PATH, O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(fd >= 0);
    assert(fallocate(fd, 0, 0, 1 << 20) == 0);
    assert(fsync(fd) == 0);
    int r = write_all(fd, 1);
    if (r != -1 || errno != EIO) {
        fprintf(stderr, "first fsync returned %d (%s), want EIO\n", r, strerror(errno));
        return 1;
    }
    assert(write_all(fd, 2) == 0);
    assert(close(fd) == 0);
    puts("PUB ENOMEM PASS");
    return 0;
}
