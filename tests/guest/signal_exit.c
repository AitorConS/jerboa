/* A program killed by a signal's default action must stop the guest with the
 * signal number as its exit code, after the normal shutdown: no kernel
 * assertion, and data written (without fsync) before the signal survives a
 * reboot. Reader threads keep block reads in flight while the kernel shuts
 * down, so read completions run after the signal.
 *
 * Argument: abort (SIGABRT) or term (SIGUSR1). The first boot raises the
 * signal; booting the same disk again checks the data.
 */
/* The checks run in assert(): keep them in every build. */
#undef NDEBUG
#define _GNU_SOURCE
#include <assert.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define FILE_BYTES (192L << 20)
#define CHUNK (1L << 20)
#define READERS 8
#define NOTE "written before the signal\n"

static atomic_long reads;

static void *reader(void *arg)
{
    static __thread char buf[CHUNK];
    long id = (long)arg;
    int fd = open("/readdata", O_RDONLY);
    assert(fd >= 0);
    for (off_t off = id * (FILE_BYTES / READERS);; off = (off + CHUNK) % FILE_BYTES) {
        assert(pread(fd, buf, CHUNK, off) == CHUNK);
        atomic_fetch_add(&reads, 1);
    }
    return NULL;
}

static void check(void)
{
    char buf[sizeof(NOTE)] = {0};
    int fd = open("/note", O_RDONLY);
    assert(fd >= 0);
    assert(read(fd, buf, sizeof(buf)) == (ssize_t)strlen(NOTE));
    assert(!strcmp(buf, NOTE));
    puts("SIGNAL RESTART PASS");
}

int main(int argc, char **argv)
{
    setvbuf(stdout, NULL, _IONBF, 0);
    assert(argc == 2);
    if (!access("/note", F_OK)) {
        check();
        return 0;
    }
    int signum = !strcmp(argv[1], "abort") ? SIGABRT : SIGUSR1;
    assert(signum == SIGABRT || !strcmp(argv[1], "term"));

    /* A file larger than guest memory, so the readers miss the page cache. */
    static char chunk[CHUNK];
    memset(chunk, 0x5a, sizeof(chunk));
    int fd = open("/readdata", O_CREAT | O_TRUNC | O_WRONLY, 0600);
    assert(fd >= 0);
    for (off_t off = 0; off < FILE_BYTES; off += CHUNK)
        assert(write(fd, chunk, CHUNK) == CHUNK);
    assert(fsync(fd) == 0 && close(fd) == 0);

    /* Left to the shutdown sync: no fsync. */
    fd = open("/note", O_CREAT | O_TRUNC | O_WRONLY, 0600);
    assert(fd >= 0);
    assert(write(fd, NOTE, strlen(NOTE)) == (ssize_t)strlen(NOTE));
    assert(close(fd) == 0);

    pthread_t t[READERS];
    for (long i = 0; i < READERS; i++)
        assert(pthread_create(&t[i], NULL, reader, (void *)i) == 0);
    while (atomic_load(&reads) < 4 * READERS)
        usleep(1000);
    printf("RAISING SIGNAL %d\n", signum);
    if (signum == SIGABRT)
        abort();
    raise(signum);
    for (;;)
        pause();
}
