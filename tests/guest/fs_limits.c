/* Filesystem limits a guest program must not get past.
 *
 * links:    symbolic links are followed at most 40 times while one path is
 *           resolved, nested links included, as on Linux. A deep chain of
 *           links used as intermediate components fails with ELOOP instead of
 *           exhausting the kernel stack.
 * readonly: on a read-only root (manifest readonly_rootfs:t), changing a
 *           file's timestamps or extended attributes fails with EROFS and
 *           leaves the file unchanged.
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <sys/xattr.h>
#include <unistd.h>

static void check(int ok, const char *what)
{
    if (!ok) {
        printf("FS LIMITS FAIL: %s (errno %d: %s)\n", what, errno, strerror(errno));
        fflush(stdout);
        exit(1);
    }
}

static void check_eloop(int ret, const char *what)
{
    check(ret == -1 && errno == ELOOP, what);
}

static void make_link(const char *target, const char *name)
{
    check(symlink(target, name) == 0, name);
}

/* count copies of "hop2/" followed by tail. hop2 -> hop1 -> ".", so each copy
 * follows two links and stays in the same directory. */
static char *hops_path(int count, const char *tail)
{
    size_t len = (size_t)count * 5 + strlen(tail) + 1;
    char *p = malloc(len);
    check(p != NULL, "malloc");
    p[0] = '\0';
    for (int i = 0; i < count; i++)
        strcat(p, "hop2/");
    strcat(p, tail);
    return p;
}

static void test_links(void)
{
    char name[32], target[32];
    struct stat s;

    check(mkdir("/fslimits", 0755) == 0, "mkdir /fslimits");
    check(chdir("/fslimits") == 0, "chdir /fslimits");
    check(mkdir("depth", 0755) == 0, "mkdir depth");
    int fd = open("depth/f", O_CREAT | O_WRONLY, 0644);
    check(fd >= 0, "create depth/f");
    close(fd);

    /* nest<i> -> nest<i-1>/. : resolving nest<i>/f nests i + 1 resolutions. */
    make_link("depth", "nest0");
    for (int i = 1; i <= 1000; i++) {
        snprintf(name, sizeof(name), "nest%d", i);
        snprintf(target, sizeof(target), "nest%d/.", i - 1);
        make_link(target, name);
    }
    check(stat("nest20/f", &s) == 0 && S_ISREG(s.st_mode), "stat nest20/f (21 links)");
    check(stat("nest39/f", &s) == 0, "stat nest39/f (40 links)");
    check_eloop(stat("nest40/f", &s), "stat nest40/f (41 links) is not ELOOP");
    /* A kernel without a bound on nesting overflows its stack here. */
    check_eloop(stat("nest1000/f", &s), "stat nest1000/f is not ELOOP");

    /* chain<i> -> chain<i-1> -> ... -> chain1 -> depth/f */
    make_link("depth/f", "chain1");
    for (int i = 2; i <= 41; i++) {
        snprintf(name, sizeof(name), "chain%d", i);
        snprintf(target, sizeof(target), "chain%d", i - 1);
        make_link(target, name);
    }
    check(stat("chain40", &s) == 0 && S_ISREG(s.st_mode), "stat chain40 (40 links)");
    check_eloop(stat("chain41", &s), "stat chain41 (41 links) is not ELOOP");
    check(lstat("chain41", &s) == 0 && S_ISLNK(s.st_mode), "lstat chain41");

    /* The budget is for the whole path, not for each component: twenty
     * components of two links each use it up, a twenty-first fails, as do the
     * links of a final component on top of it. */
    make_link(".", "hop1");
    make_link("hop1", "hop2");
    char *p = hops_path(20, "depth/f");
    check(stat(p, &s) == 0 && S_ISREG(s.st_mode), "stat 20 x hop2/depth/f (40 links)");
    free(p);
    p = hops_path(21, "depth/f");
    check_eloop(stat(p, &s), "stat 21 x hop2/depth/f (42 links) is not ELOOP");
    free(p);
    p = hops_path(19, "chain2");
    check(stat(p, &s) == 0 && S_ISREG(s.st_mode), "stat 19 x hop2/chain2 (40 links)");
    free(p);
    p = hops_path(20, "chain1");
    check_eloop(stat(p, &s), "stat 20 x hop2/chain1 (41 links) is not ELOOP");
    check(lstat(p, &s) == 0 && S_ISLNK(s.st_mode), "lstat 20 x hop2/chain1 (40 links)");
    free(p);

    printf("FS LINKS PASS\n");
}

static void test_readonly(const char *file)
{
    struct timeval tv[2] = {{1, 0}, {2, 0}};
    struct timespec ts[2] = {{1, 0}, {2, 0}};
    struct stat before, after;

    check(stat(file, &before) == 0, "stat");
    check(open(file, O_WRONLY) == -1 && errno == EROFS, "open for writing is not EROFS");
    check(utimes(file, tv) == -1 && errno == EROFS, "utimes is not EROFS");
    check(utimensat(AT_FDCWD, file, ts, 0) == -1 && errno == EROFS, "utimensat is not EROFS");
    int fd = open(file, O_RDONLY);
    check(fd >= 0, "open for reading");
    check(futimens(fd, ts) == -1 && errno == EROFS, "futimens is not EROFS");
    check(setxattr(file, "user.test", "v", 1, 0) == -1 && errno == EROFS, "setxattr is not EROFS");
    check(lsetxattr(file, "user.test", "v", 1, 0) == -1 && errno == EROFS,
          "lsetxattr is not EROFS");
    check(fsetxattr(fd, "user.test", "v", 1, 0) == -1 && errno == EROFS, "fsetxattr is not EROFS");
    close(fd);
    check(stat(file, &after) == 0, "stat after");
    check(after.st_mtim.tv_sec == before.st_mtim.tv_sec &&
          after.st_mtim.tv_nsec == before.st_mtim.tv_nsec, "mtime changed");
    check(after.st_atim.tv_sec == before.st_atim.tv_sec &&
          after.st_atim.tv_nsec == before.st_atim.tv_nsec, "atime changed");
    printf("FS READONLY PASS\n");
}

int main(int argc, char **argv)
{
    setvbuf(stdout, NULL, _IONBF, 0);
    if (argc == 2 && strcmp(argv[1], "links") == 0)
        test_links();
    else if (argc == 2 && strcmp(argv[1], "readonly") == 0)
        test_readonly(argv[0]);
    else {
        fprintf(stderr, "usage: %s links|readonly\n", argv[0]);
        return 2;
    }
    return 0;
}
