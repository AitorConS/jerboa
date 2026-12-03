/* Edge cases of the 1 MiB windows that map writes into holes of a file with
 * many extents (tfs_sparse_window() in kernel/src/fs/tfs.c).
 *
 * The file is extended with ftruncate to 64 MiB plus 100 bytes, then gets
 * 1100 single-block writes three blocks apart, so it has more extents than
 * the window threshold. Then: writes spanning a window boundary, a write
 * right before an existing extent and one right after it (the window is
 * clipped to the hole), the partial last block (clipped to the file length),
 * a truncate into the middle of a window followed by an extension and writes
 * on both sides of the cut, and scattered writes into the regrown range.
 * Every byte is compared with a model of the file: written data, zeros
 * elsewhere. The file must also take more than 16 MiB of storage: the
 * windows allocate whole MiBs (about 29 MiB here), while exact mapping of
 * the same writes takes about 5 MiB, so a kernel that stopped mapping
 * windows fails. The program exits without syncing; boot the same disk again for
 * the same check after the shutdown sync (SPARSE WINDOW RESTART PASS). */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define B 4096L
#define MIB (1024L * 1024)
#define LEN (64 * MIB + 100)
#define CUT (40 * MIB + 5 * B + 123)
#define PATH "/sparse-window"

static unsigned char want[LEN];
static int fd = -1;     /* -1: only build the model */

static void put(long off, long len, int tag)
{
    unsigned char b[3 * B];
    assert(len <= (long)sizeof(b));
    for (long i = 0; i < len; i++)
        b[i] = (unsigned char)(tag + i / B);
    if (fd >= 0)
        assert(pwrite(fd, b, len, off) == len);
    memcpy(want + off, b, len);
}

static void resize(long len, long old)
{
    if (fd >= 0)
        assert(ftruncate(fd, len) == 0);
    if (len < old)
        memset(want + len, 0, old - len);
}

static void run(void)
{
    if (fd >= 0)
        assert(ftruncate(fd, LEN) == 0);
    /* Past the threshold of extents. */
    for (long i = 0; i < 1100; i++)
        put(i * 3 * B, B, 1 + i % 200);
    /* Writes spanning window boundaries, inside holes. */
    put(20 * MIB - B, 2 * B, 201);
    put(24 * MIB - B - 100, B + 200, 203);
    /* Right before and right after an existing extent (block 30 MiB). */
    put(30 * MIB, B, 205);
    put(30 * MIB - B, B, 206);
    put(30 * MIB + B, B, 207);
    /* The partial last block, then the last full one. */
    put(LEN - 100, 100, 208);
    put(LEN - 100 - B, B, 209);
    /* Into a window, then cut in the middle of it and extend again. */
    put(CUT - 3 * B, 2 * B, 210);
    put(CUT + 2 * B, B, 211);
    resize(CUT, LEN);
    resize(LEN, CUT);
    put(CUT + B, B, 212);
    put(CUT - 2 * B - 7, 2 * B, 213);
    /* Scattered writes into the regrown range. */
    for (long i = 0; i < 300; i++)
        put(CUT + 3 * B + (i * 7919 % 5000) * B, B, 214 + i % 30);
}

static void check(int f)
{
    static unsigned char b[MIB];
    struct stat st;
    assert(fstat(f, &st) == 0);
    if (st.st_blocks * 512L <= 16 * MIB) {
        fprintf(stderr, "file takes %ld KiB: no windows mapped\n", (long)st.st_blocks / 2);
        exit(1);
    }
    assert(lseek(f, 0, SEEK_END) == LEN);
    for (long off = 0; off < LEN; off += MIB) {
        long n = LEN - off < MIB ? LEN - off : MIB;
        assert(pread(f, b, n, off) == n);
        if (memcmp(b, want + off, n)) {
            for (long i = 0; i < n; i++)
                if (b[i] != want[off + i]) {
                    fprintf(stderr, "byte %ld is %d, want %d\n", off + i, b[i], want[off + i]);
                    break;
                }
            exit(1);
        }
    }
}

int main(void)
{
    setvbuf(stdout, 0, _IONBF, 0);
    int f = open(PATH, O_RDONLY);
    if (f >= 0) {
        run();
        check(f);
        puts("SPARSE WINDOW RESTART PASS");
        return 0;
    }
    assert(errno == ENOENT);
    fd = open(PATH, O_CREAT | O_EXCL | O_RDWR, 0600);
    assert(fd >= 0);
    run();
    check(fd);
    puts("SPARSE WINDOW PASS");
    return 0;
}
