/* Random writes into sparse files must persist through the exit sync.
 *
 * Four threads write 4 KiB blocks at scattered offsets of their own 1 GiB
 * file, which is extended with ftruncate and never preallocated (fio
 * --rw=randwrite --fallocate=none). The program exits without syncing, so
 * the shutdown sync has to write every block: each one is a separate dirty
 * range, written back in many waves. Boot the same disk again to check every
 * block, written or not.
 *
 * The argument is the number of writes per thread (default 2048). With
 * 100000, the writes give the filesystem several hundred thousand extents to
 * track unless it maps them in larger windows. */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define THREADS 4
#define BLOCK 4096
#define FILE_BLOCKS (256L * 1024)
/* Odd, so i * STRIDE visits each block of the file at most once; the large
 * step keeps consecutive writes far apart so they cannot share an extent. */
#define STRIDE 40503L

static long writes = 2048;

static void fill(unsigned char *b, int file, long block)
{
    for (int i = 0; i < BLOCK; i += 16) {
        long v[2] = {file + 1, block * BLOCK + i};
        memcpy(b + i, v, sizeof(v));
    }
}

static void *writer(void *arg)
{
    int file = (int)(long)arg;
    char path[32];
    unsigned char b[BLOCK];
    snprintf(path, sizeof(path), "/sparse-%d", file);
    int fd = open(path, O_CREAT | O_EXCL | O_WRONLY, 0600);
    assert(fd >= 0);
    assert(ftruncate(fd, FILE_BLOCKS * BLOCK) == 0);
    for (long i = 0; i < writes; i++) {
        long block = i * STRIDE % FILE_BLOCKS;
        fill(b, file, block);
        if (pwrite(fd, b, BLOCK, block * BLOCK) != BLOCK) {
            fprintf(stderr, "file %d block %ld: write: %s\n", file, block, strerror(errno));
            abort();
        }
    }
    assert(close(fd) == 0);
    return 0;
}

static void *checker(void *arg)
{
    int file = (int)(long)arg;
    char path[32];
    unsigned char b[BLOCK], want[BLOCK], zero[BLOCK] = {0};
    char *written = calloc(FILE_BLOCKS, 1);
    assert(written);
    for (long i = 0; i < writes; i++)
        written[i * STRIDE % FILE_BLOCKS] = 1;
    snprintf(path, sizeof(path), "/sparse-%d", file);
    int fd = open(path, O_RDONLY);
    assert(fd >= 0);
    assert(lseek(fd, 0, SEEK_END) == FILE_BLOCKS * BLOCK);
    for (long block = 0; block < FILE_BLOCKS; block++) {
        assert(pread(fd, b, BLOCK, block * BLOCK) == BLOCK);
        if (written[block])
            fill(want, file, block);
        if (memcmp(b, written[block] ? want : zero, BLOCK)) {
            fprintf(stderr, "file %d block %ld differs (%s)\n", file, block,
                    written[block] ? "written" : "hole");
            abort();
        }
    }
    assert(close(fd) == 0);
    free(written);
    return 0;
}

int main(int argc, char **argv)
{
    setvbuf(stdout, 0, _IONBF, 0);
    if (argc > 1)
        writes = atol(argv[1]);
    assert(writes > 0 && writes <= FILE_BLOCKS);
    int existed = access("/sparse-0", F_OK) == 0;
    assert(existed || errno == ENOENT);
    pthread_t t[THREADS];
    /* No check before exit: reads would give writeback time to finish
     * before the shutdown sync, which is the part under test. */
    void *(*run)(void *) = existed ? checker : writer;
    for (long i = 0; i < THREADS; i++)
        assert(pthread_create(&t[i], 0, run, (void *)i) == 0);
    for (int i = 0; i < THREADS; i++)
        assert(pthread_join(t[i], 0) == 0);
    puts(existed ? "SPARSE RANDOM WRITE RESTART PASS" : "SPARSE RANDOM WRITE PASS");
    return 0;
}
