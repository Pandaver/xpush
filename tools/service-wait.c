#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/eventfd.h>
#include <sys/inotify.h>
#include <sys/system_properties.h>
#include <time.h>
#include <unistd.h>

static const char *ce = "sys.user.0.ce_available";

static void wait_property(const char *name, const char *value) {
    char current[PROP_VALUE_MAX];
    for (;;) {
        uint32_t serial = __system_property_area_serial();
        const prop_info *prop = __system_property_find(name);
        if (prop) serial = __system_property_serial(prop);
        if (__system_property_get(name, current) && !strcmp(current, value)) return;
        uint32_t next;
        __system_property_wait(prop, serial, &next, NULL);
    }
}

static int writable_ce(void) {
    // Root may pass access(W_OK) before the credential encryption key is available.
    char probe[] = "/data/user/0/.xpush-unlock-XXXXXX";
    int fd = mkstemp(probe);
    if (fd < 0) return 0;
    unlink(probe);
    close(fd);
    return 1;
}

static void *signal_ce(void *arg) {
    wait_property(ce, "true");
    uint64_t one = 1;
    int fd = (int)(intptr_t)arg;
    while (write(fd, &one, sizeof(one)) < 0 && errno == EINTR) {}
    return NULL;
}

static int wait_ready(void) {
    wait_property("sys.boot_completed", "1");
    char value[PROP_VALUE_MAX];
    if (__system_property_get(ce, value)) {
        wait_property(ce, "true");
        return 0;
    }
    if (writable_ce()) return 0;
    int changes = inotify_init1(IN_CLOEXEC);
    int property = eventfd(0, EFD_CLOEXEC);
    if (changes < 0 || property < 0) return 1;
    pthread_t thread;
    if (pthread_create(&thread, NULL, signal_ce, (void *)(intptr_t)property)) return 1;
    struct pollfd events[] = {{changes, POLLIN, 0}, {property, POLLIN, 0}};
    char buffer[4096];
    for (;;) {
        uint32_t mask = IN_CREATE | IN_MOVED_TO | IN_ATTRIB | IN_DELETE_SELF | IN_MOVE_SELF;
        if (inotify_add_watch(changes, "/data/user", mask) < 0) return 1;
        if (inotify_add_watch(changes, "/data/user/0", mask) < 0 && errno != ENOENT) return 1;
        if (__system_property_get(ce, value)) {
            wait_property(ce, "true");
            return 0;
        }
        if (writable_ce()) return 0;
        if (poll(events, 2, -1) < 0) {
            if (errno == EINTR) continue;
            return 1;
        }
        if (events[1].revents & POLLIN) return 0;
        if (read(changes, buffer, sizeof(buffer)) < 0 && errno != EINTR) return 1;
    }
}

int main(int argc, char **argv) {
    if (argc == 2 && !strcmp(argv[1], "ready")) return wait_ready();
    if (argc != 3 || strcmp(argv[1], "delay")) return 2;
    char *end;
    long seconds = strtol(argv[2], &end, 10);
    if (!*argv[2] || *end || seconds <= 0 || seconds > 300) return 2;
    struct timespec deadline;
    if (clock_gettime(CLOCK_BOOTTIME, &deadline)) return 1;
    deadline.tv_sec += seconds;
    int err;
    do { err = clock_nanosleep(CLOCK_BOOTTIME, TIMER_ABSTIME, &deadline, NULL); } while (err == EINTR);
    return err ? 1 : 0;
}
