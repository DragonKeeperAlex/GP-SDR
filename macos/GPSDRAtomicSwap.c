// A narrow native primitive: both application directory names remain present
// across an abrupt process death. No rename-away interval or shell is used.
#include <stdio.h>
#include <sys/stdio.h>
#include <sys/stat.h>
int main(int argc, char **argv) {
    struct stat left, right;
    if (argc != 3 || lstat(argv[1], &left) || lstat(argv[2], &right) ||
        !S_ISDIR(left.st_mode) || !S_ISDIR(right.st_mode)) return 2;
    if (renamex_np(argv[1], argv[2], RENAME_SWAP)) { perror("atomic application exchange"); return 1; }
    return 0;
}
