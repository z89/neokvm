/* Desktop model of the board: the real core with a port that reads the
 * serial carrier on stdin, writes replies on stdout and logs every USB
 * report to stderr. Used to run the Go client against the C core. */
#define _POSIX_C_SOURCE 200809L
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>

#include "keys_core.h"

static uint32_t now_ms(void *ctx)
{
    (void)ctx;
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint32_t)(ts.tv_sec * 1000u + ts.tv_nsec / 1000000u);
}

static void serial_send(void *ctx, const uint8_t *buf, size_t len)
{
    (void)ctx;
    size_t off = 0;
    while (off < len) {
        ssize_t n = write(STDOUT_FILENO, buf + off, len - off);
        if (n <= 0) {
            return;
        }
        off += (size_t)n;
    }
}

/* KEYS_SIM_POLL_MS=N models a target that collects one report per
 * interface on each multiple of N ms. 0 or unset: collected at once. */
static uint32_t g_poll_ms;
static uint32_t g_busy_until[5];

static int ep_index(keys_ep_t ep) { return ep == KEYS_EP_SYSTEM ? KEYS_EP_CONSUMER : (int)ep; }

static bool ready(void *ctx, keys_ep_t ep)
{
    return now_ms(ctx) >= g_busy_until[ep_index(ep)];
}

static void handed(keys_ep_t ep)
{
    if (g_poll_ms) {
        g_busy_until[ep_index(ep)] = (now_ms(NULL) / g_poll_ms + 1u) * g_poll_ms;
    }
}

static bool keyboard(void *ctx, uint8_t mods, const uint8_t keys[6])
{
    (void)ctx;
    fprintf(stderr, "%u KBD mods=%02x keys=%02x %02x %02x %02x %02x %02x\n",
            now_ms(NULL), mods, keys[0], keys[1], keys[2], keys[3], keys[4], keys[5]);
    handed(KEYS_EP_KEYBOARD);
    return true;
}

static bool mouse_rel(void *ctx, uint8_t b, int8_t dx, int8_t dy, int8_t w, int8_t p)
{
    (void)ctx;
    fprintf(stderr, "%u REL buttons=%02x dx=%d dy=%d wheel=%d pan=%d\n", now_ms(NULL), b, dx, dy, w, p);
    handed(KEYS_EP_MOUSE_REL);
    return true;
}

static bool mouse_abs(void *ctx, uint8_t b, uint16_t x, uint16_t y, int8_t w, int8_t p)
{
    (void)ctx;
    fprintf(stderr, "%u ABS buttons=%02x x=%u y=%u wheel=%d pan=%d\n", now_ms(NULL), b, x, y, w, p);
    handed(KEYS_EP_MOUSE_ABS);
    return true;
}

static bool consumer(void *ctx, uint16_t usage)
{
    (void)ctx;
    fprintf(stderr, "%u CONSUMER usage=%04x\n", now_ms(NULL), usage);
    handed(KEYS_EP_CONSUMER);
    return true;
}

static bool sys_report(void *ctx, uint8_t bits)
{
    (void)ctx;
    fprintf(stderr, "%u SYSTEM bits=%02x\n", now_ms(NULL), bits);
    handed(KEYS_EP_SYSTEM);
    return true;
}

static bool yes(void *ctx) { (void)ctx; return true; }
static bool no(void *ctx) { (void)ctx; return false; }
static uint8_t leds(void *ctx) { (void)ctx; return 0; }
static uint32_t frame_age(void *ctx) { (void)ctx; return 0; }
static void leave_bus(void *ctx) { (void)ctx; fprintf(stderr, "%u LEAVE_BUS\n", now_ms(NULL)); }
static void join_bus(void *ctx) { (void)ctx; fprintf(stderr, "%u JOIN_BUS\n", now_ms(NULL)); }
static bool remote_wake(void *ctx) { (void)ctx; fprintf(stderr, "%u REMOTE_WAKE\n", now_ms(NULL)); return true; }
static void set_layout(void *ctx, uint8_t l) { (void)ctx; fprintf(stderr, "%u SET_LAYOUT %u\n", now_ms(NULL), l); }

int main(void)
{
    static keys_core_t core;
    keys_port_t port = {
        .ctx = NULL, .now_ms = now_ms, .serial_send = serial_send, .ready = ready,
        .keyboard = keyboard, .mouse_rel = mouse_rel, .mouse_abs = mouse_abs,
        .consumer = consumer, .system = sys_report,
        .configured = yes, .suspended = no, .wake_allowed = no, .kbd_boot = no,
        .leds = leds, .frame_age_ms = frame_age,
        .leave_bus = leave_bus, .join_bus = join_bus, .remote_wake = remote_wake,
        .set_layout = set_layout,
    };
    const char *pm = getenv("KEYS_SIM_POLL_MS");
    g_poll_ms = pm ? (uint32_t)strtoul(pm, NULL, 10) : 0;
    setvbuf(stderr, NULL, _IOLBF, 0);
    keys_core_init(&core, &port);
    keys_core_configured(&core);
    for (;;) {
        struct pollfd pfd = { .fd = STDIN_FILENO, .events = POLLIN };
        int r = poll(&pfd, 1, 1);
        if (r > 0 && (pfd.revents & POLLIN)) {
            uint8_t buf[64];
            ssize_t n = read(STDIN_FILENO, buf, sizeof buf);
            if (n <= 0) {
                return 0;
            }
            for (ssize_t i = 0; i < n; i++) {
                keys_core_rx_byte(&core, buf[i]);
            }
        } else if (r > 0) {
            return 0;
        }
        keys_core_poll(&core);
    }
}
