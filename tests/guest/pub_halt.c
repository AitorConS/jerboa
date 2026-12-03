/* A fatal kernel error with the filesystem lock held must end the guest, not
 * hang it, and leave a volume that mounts with the data synced before it.
 *
 * Boot with the root tuple option tfs_halt_on_pub_entry:64 (run.py --option)
 * and --any-exit: the kernel halts when the filesystem creates its 64th
 * publication entry, inside the write path with the filesystem lock held.
 * The program first writes and syncs a reference file, then appends to a
 * second file, syncing each block, until the halt. The run passes when the
 * kernel's halt message appears and the VMM exits; a kernel that syncs the
 * volume on the way out waits for that lock forever. Boot the same disk again
 * to check the reference file (PUB HALT RESTART PASS). */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

#define BLOCK 4096
#define BLOCKS 8

static void fill(unsigned char *b, long block)
{
    memset(b, 0, BLOCK);
    snprintf((char *)b, BLOCK, "reference block %ld", block);
}

int main(void)
{
    setvbuf(stdout, 0, _IONBF, 0);
    unsigned char b[BLOCK], want[BLOCK];
    int fd = open("/reference", O_RDONLY);
    if (fd >= 0) {
        for (long i = 0; i < BLOCKS; i++) {
            assert(pread(fd, b, BLOCK, i * BLOCK) == BLOCK);
            fill(want, i);
            if (memcmp(b, want, BLOCK)) {
                fprintf(stderr, "reference block %ld differs\n", i);
                return 1;
            }
        }
        puts("PUB HALT RESTART PASS");
        return 0;
    }
    assert(errno == ENOENT);
    fd = open("/reference", O_CREAT | O_EXCL | O_WRONLY, 0600);
    assert(fd >= 0);
    for (long i = 0; i < BLOCKS; i++) {
        fill(b, i);
        assert(write(fd, b, BLOCK) == BLOCK);
    }
    assert(fsync(fd) == 0);
    assert(close(fd) == 0);
    puts("reference synced");
    fd = open("/append", O_CREAT | O_EXCL | O_WRONLY, 0600);
    assert(fd >= 0);
    memset(b, 'x', BLOCK);
    /* Spaced writes, each synced: every one needs an extent and a publication
     * entry of its own. */
    for (long i = 0; i < 100000; i++) {
        assert(pwrite(fd, b, BLOCK, i * 2 * BLOCK) == BLOCK);
        assert(fsync(fd) == 0);
    }
    puts("PUB HALT NOT REACHED");
    return 1;
}
