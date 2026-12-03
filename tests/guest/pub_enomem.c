/* A failed allocation for a write's publication must fail that write, not the
 * kernel or the sync that issued it.
 *
 * Boot with the root tuple option tfs_fail_pub_entries:1 (run.py --option),
 * which makes the next publication entry the filesystem creates fail as when
 * the kernel is out of memory. The first write into a preallocated file needs
 * one. Its data stays dirty, and fsync, which retries a sync that ran out of
 * memory once it has reclaimed some, must succeed. A kernel whose error path
 * loses the write's completion hangs in the fsync; one whose sync does not
 * retry returns EIO. Boot the same disk again to check that the blocks
 * persisted.
 *
 * With argument "exhaust" and tfs_fail_pub_entries large enough to fail every
 * attempt, the sync must give up after its retries and return EIO, not hang;
 * there is no second boot. */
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

int main(int argc, char **argv)
{
    int exhaust = argc > 1 && !strcmp(argv[1], "exhaust");
    setvbuf(stdout, 0, _IONBF, 0);
    unsigned char b[BLOCK], want[BLOCK];
    int fd = open(PATH, O_RDWR);
    if (fd >= 0) {
        for (long i = 0; i < BLOCKS; i++) {
            assert(pread(fd, b, BLOCK, i * BLOCK) == BLOCK);
            fill(want, i, 1);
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
    if (exhaust) {
        if (r != -1 || errno != EIO) {
            fprintf(stderr, "fsync returned %d (%s), want EIO\n", r, strerror(errno));
            return 1;
        }
        puts("PUB ENOMEM EXHAUST PASS");
        return 0;
    }
    if (r != 0) {
        fprintf(stderr, "fsync returned %d (%s), want 0\n", r, strerror(errno));
        return 1;
    }
    assert(close(fd) == 0);
    puts("PUB ENOMEM PASS");
    return 0;
}
