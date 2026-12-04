/* tests for a read-only root filesystem */

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <sys/xattr.h>
#include <unistd.h>

#include "../test_utils.h"

#define PROG    "/readonly"

/* Changing a file's timestamps or extended attributes changes its metadata, which a read-only
 * filesystem must refuse. */
int main(int argc, char **argv)
{
    struct timeval tv[2] = {{1, 0}, {2, 0}};
    struct timespec ts[2] = {{1, 0}, {2, 0}};
    struct stat before, after;
    int fd;

    test_assert(stat(PROG, &before) == 0);
    test_assert((open(PROG, O_WRONLY) == -1) && (errno == EROFS));

    test_assert((utimes(PROG, tv) == -1) && (errno == EROFS));
    test_assert((utimensat(AT_FDCWD, PROG, ts, 0) == -1) && (errno == EROFS));
    fd = open(PROG, O_RDONLY);
    test_assert(fd >= 0);
    test_assert((futimens(fd, ts) == -1) && (errno == EROFS));

    test_assert((setxattr(PROG, "user.test", "v", 1, 0) == -1) && (errno == EROFS));
    test_assert((lsetxattr(PROG, "user.test", "v", 1, 0) == -1) && (errno == EROFS));
    test_assert((fsetxattr(fd, "user.test", "v", 1, 0) == -1) && (errno == EROFS));
    close(fd);

    test_assert(stat(PROG, &after) == 0);
    test_assert((after.st_mtim.tv_sec == before.st_mtim.tv_sec) &&
                (after.st_mtim.tv_nsec == before.st_mtim.tv_nsec));
    test_assert((after.st_atim.tv_sec == before.st_atim.tv_sec) &&
                (after.st_atim.tv_nsec == before.st_atim.tv_nsec));

    printf("read-only filesystem test passed\n");
    return EXIT_SUCCESS;
}
