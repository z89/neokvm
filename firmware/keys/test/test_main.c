/* Native tests for the keys board core. */
#include <stdio.h>
#include <string.h>

#include "fake_port.h"
#include "keys_core.h"
#include "keys_frame.h"

static int g_checks, g_fails;
static const char *g_test;

#define CHECK(cond)                                                            \
    do {                                                                       \
        g_checks++;                                                            \
        if (!(cond)) {                                                         \
            g_fails++;                                                         \
            printf("FAIL %s:%d [%s] %s\n", __FILE__, __LINE__, g_test, #cond); \
        }                                                                      \
    } while (0)

#define CHECK_EQ(a, b)                                                                  \
    do {                                                                                \
        long long _a = (long long)(a), _b = (long long)(b);                             \
        g_checks++;                                                                     \
        if (_a != _b) {                                                                 \
            g_fails++;                                                                  \
            printf("FAIL %s:%d [%s] %s == %lld, want %lld\n", __FILE__, __LINE__, g_test, \
                   #a, _a, _b);                                                         \
        }                                                                               \
    } while (0)

static fake_t F;
static keys_port_t P;
static keys_core_t C;
static keys_frame_t R;   /* last reply */
static uint8_t g_seq;

static void setup(void)
{
    fake_init(&F, &P);
    keys_core_init(&C, &P);
    g_seq = 0;
}

static void feed(const uint8_t *b, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        keys_core_rx_byte(&C, b[i]);
    }
}

/* Feeds raw wire bytes. Returns the reply status, or -1 when the board
 * stayed silent. */
static int feed_wire(const uint8_t *w, size_t n)
{
    size_t before = F.txn;
    feed(w, n);
    if (F.txn == before) {
        return -1;
    }
    uint8_t raw[64];
    size_t len = F.txn - before;
    if (F.tx[F.txn - 1] != 0) {
        return -2;
    }
    int d = keys_cobs_decode(F.tx + before, len - 1, raw, sizeof raw);
    if (d < 0 || !keys_frame_parse(raw, (size_t)d, &R) || R.type != KEYS_T_REPLY) {
        return -3;
    }
    return R.payload[0];
}

static int req_seq(uint8_t type, uint8_t seq, const uint8_t *pl, size_t n)
{
    uint8_t w[KEYS_WIRE_MAX];
    size_t wl = keys_frame_build(type, seq, pl, n, w);
    return feed_wire(w, wl);
}

static int req(uint8_t type, const uint8_t *pl, size_t n)
{
    return req_seq(type, g_seq++, pl, n);
}

static uint8_t flags(void) { return R.payload[1]; }

static int hello(void) { return req(KEYS_T_HELLO, NULL, 0); }
static int ping(void) { return req(KEYS_T_PING, NULL, 0); }

static int kbd(uint8_t mods, uint8_t k0, uint8_t k1)
{
    uint8_t p[7] = {mods, k0, k1, 0, 0, 0, 0};
    return req(KEYS_T_KEYBOARD, p, 7);
}

static int kbd6(uint8_t mods, const uint8_t k[6])
{
    uint8_t p[7] = {mods, k[0], k[1], k[2], k[3], k[4], k[5]};
    return req(KEYS_T_KEYBOARD, p, 7);
}

static int buttons(uint8_t b) { return req(KEYS_T_MOUSE_BUTTONS, &b, 1); }

static int mabs(uint16_t x, uint16_t y)
{
    uint8_t p[4] = {(uint8_t)x, (uint8_t)(x >> 8), (uint8_t)y, (uint8_t)(y >> 8)};
    return req(KEYS_T_MOUSE_ABS, p, 4);
}

static int mrel(int16_t dx, int16_t dy)
{
    uint8_t p[4] = {(uint8_t)dx, (uint8_t)((uint16_t)dx >> 8), (uint8_t)dy,
                    (uint8_t)((uint16_t)dy >> 8)};
    return req(KEYS_T_MOUSE_REL, p, 4);
}

static int wheel(int8_t v, int8_t h)
{
    uint8_t p[2] = {(uint8_t)v, (uint8_t)h};
    return req(KEYS_T_WHEEL, p, 2);
}

static int consumer(uint16_t u)
{
    uint8_t p[2] = {(uint8_t)u, (uint8_t)(u >> 8)};
    return req(KEYS_T_CONSUMER, p, 2);
}

static int mode(uint8_t m) { return req(KEYS_T_MOUSE_MODE, &m, 1); }
static int layout(uint8_t l) { return req(KEYS_T_USB_LAYOUT, &l, 1); }

static int guarded(uint8_t a, uint8_t arg)
{
    uint8_t p[3] = {a, arg, (uint8_t)(a ^ 0xFF)};
    return req(KEYS_T_GUARDED, p, 3);
}

/* advance time one millisecond at a time, polling each step */
static void tick(uint32_t ms)
{
    for (uint32_t i = 0; i < ms; i++) {
        F.now++;
        keys_core_poll(&C);
    }
}

static int count(int ep)
{
    int n = 0;
    for (int i = 0; i < F.nrep; i++) {
        n += F.reps[i].ep == ep;
    }
    return n;
}

static const fake_report_t *last(int ep)
{
    for (int i = F.nrep - 1; i >= 0; i--) {
        if (F.reps[i].ep == ep) {
            return &F.reps[i];
        }
    }
    static fake_report_t none = {.ep = -1};
    return &none;
}

static bool zero_report(const fake_report_t *r, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        if (r->b[i]) {
            return false;
        }
    }
    return true;
}

/* a ready session: configured, HELLO done, reports cleared */
static void session(void)
{
    setup();
    hello();
    keys_core_poll(&C);
    F.nrep = 0;
}

/* ------------------------------------------------------------------ */

static void hex(const char *s, uint8_t *out, size_t *n)
{
    *n = 0;
    unsigned v;
    int used;
    while (sscanf(s, "%2x%n", &v, &used) == 1) {
        out[(*n)++] = (uint8_t)v;
        s += used;
        while (*s == ' ') {
            s++;
        }
    }
}

struct row {
    const char *raw;
    const char *wire;
};

static const struct row ROWS[] = {
    {"02 00 6d 7b", "02 02 03 6d 7b 00"},
    {"01 01 1f 3e", "05 01 01 1f 3e 00"},
    {"10 02 02 04 00 00 00 00 00 68 a2", "05 10 02 02 04 01 01 01 01 03 68 a2 00"},
    {"10 03 05 4c 00 00 00 00 00 ad 9b", "05 10 03 05 4c 01 01 01 01 03 ad 9b 00"},
    {"12 04 00 40 00 20 1d 2f", "03 12 04 02 40 04 20 1d 2f 00"},
    {"13 05 d4 fe 05 00 77 9c", "06 13 05 d4 fe 05 03 77 9c 00"},
    {"20 06 01 00 fe c0 07", "04 20 06 01 04 fe c0 07 00"},
    {"80 02 00 01 02 00 01 82 d9", "03 80 02 03 01 02 04 01 82 d9 00"},
    {"80 03 01 01 00 00 00 32 48", "05 80 03 01 01 01 01 03 32 48 00"},
    {"80 00 00 01 00 00 00 02 00 02 4e f3", "02 80 01 02 01 01 01 02 02 04 02 4e f3 00"},
};

static void test_crc(void)
{
    g_test = "crc";
    CHECK_EQ(keys_crc16((const uint8_t *)"123456789", 9), 0x29B1);
}

static void test_rows_codec(void)
{
    g_test = "section 8 codec";
    for (size_t i = 0; i < sizeof ROWS / sizeof ROWS[0]; i++) {
        uint8_t raw[64], wire[64], out[64];
        size_t rn, wn;
        hex(ROWS[i].raw, raw, &rn);
        hex(ROWS[i].wire, wire, &wn);

        size_t bn = keys_frame_build(raw[0], raw[1], raw + 2, rn - 4, out);
        CHECK_EQ(bn, wn);
        CHECK(memcmp(out, wire, wn) == 0);

        uint8_t dec[64];
        int d = keys_cobs_decode(wire, wn - 1, dec, sizeof dec);
        CHECK_EQ(d, (int)rn);
        CHECK(d > 0 && memcmp(dec, raw, rn) == 0);

        keys_frame_t f;
        CHECK(keys_frame_parse(dec, (size_t)d, &f));
        CHECK_EQ(f.type, raw[0]);
        CHECK_EQ(f.seq, raw[1]);
        CHECK_EQ(f.len, rn - 4);

        keys_rx_t rx;
        keys_rx_init(&rx);
        bool got = false;
        for (size_t k = 0; k < wn; k++) {
            got = keys_rx_feed(&rx, wire[k], &f);
            if (k + 1 < wn) {
                CHECK(!got);
            }
        }
        CHECK(got);
    }
    /* a long run of non-zero bytes splits at 254 */
    uint8_t in[300], enc[310], dec[310];
    for (int i = 0; i < 300; i++) {
        in[i] = (uint8_t)(i % 255 + 1);
    }
    size_t en = keys_cobs_encode(in, 300, enc);
    CHECK_EQ(enc[0], 0xFF);
    CHECK_EQ(keys_cobs_decode(enc, en, dec, sizeof dec), 300);
    CHECK(memcmp(in, dec, 300) == 0);
}

static uint8_t wirebuf[64];
static size_t wire_of(int row)
{
    size_t n;
    hex(ROWS[row].wire, wirebuf, &n);
    return n;
}

static void test_rows_board(void)
{
    g_test = "section 8 board";
    uint8_t want[64];
    size_t wn;

    setup();
    /* HELLO seq 0 */
    size_t before = F.txn;
    CHECK_EQ(feed_wire(wirebuf, wire_of(0)), KEYS_OK);
    hex(ROWS[9].wire, want, &wn);
    CHECK_EQ(F.txn - before, wn);
    CHECK(memcmp(F.tx + before, want, wn) == 0);

    /* PING seq 1 */
    CHECK_EQ(feed_wire(wirebuf, wire_of(1)), KEYS_OK);
    CHECK_EQ(R.seq, 1);

    /* KEYBOARD seq 2 with Caps Lock lit */
    F.leds = 0x02;
    before = F.txn;
    CHECK_EQ(feed_wire(wirebuf, wire_of(2)), KEYS_OK);
    hex(ROWS[7].wire, want, &wn);
    CHECK_EQ(F.txn - before, wn);
    CHECK(memcmp(F.tx + before, want, wn) == 0);
    keys_core_poll(&C);
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[0], 0x02);
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[1], 0x04);

    /* KEYBOARD seq 3, Control Alt Delete, BLOCKED */
    F.leds = 0;
    before = F.txn;
    CHECK_EQ(feed_wire(wirebuf, wire_of(3)), KEYS_BLOCKED);
    hex(ROWS[8].wire, want, &wn);
    CHECK_EQ(F.txn - before, wn);
    CHECK(memcmp(F.tx + before, want, wn) == 0);

    /* MOUSE_ABS seq 4 needs absolute mode */
    CHECK_EQ(feed_wire(wirebuf, wire_of(4)), KEYS_BAD_ARG);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK); /* seq 0 from the helper */
    CHECK_EQ(R.seq, 0);
    CHECK_EQ(feed_wire(wirebuf, wire_of(4)), KEYS_OK);
    CHECK_EQ(R.seq, 4);
    keys_core_poll(&C);
    const fake_report_t *a = last(KEYS_EP_MOUSE_ABS);
    CHECK_EQ(a->b[1] | (a->b[2] << 8), 16384);
    CHECK_EQ(a->b[3] | (a->b[4] << 8), 8192);

    /* MOUSE_REL seq 5 in relative mode */
    g_seq = 100;
    CHECK_EQ(mode(KEYS_MODE_REL), KEYS_OK);
    int n0 = count(KEYS_EP_MOUSE_REL);
    CHECK_EQ(feed_wire(wirebuf, wire_of(5)), KEYS_OK);
    tick(5);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL) - n0, 3);

    /* GUARDED seq 6 */
    CHECK_EQ(feed_wire(wirebuf, wire_of(6)), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
}

static void test_silent_input(void)
{
    g_test = "silence on bad input";
    setup();
    uint8_t w[64];
    size_t n;

    /* bad crc */
    hex("05 01 01 1f 3f 00", w, &n);
    CHECK_EQ(feed_wire(w, n), -1);
    /* bad COBS code: points past the end */
    hex("09 01 01 1f 3e 00", w, &n);
    CHECK_EQ(feed_wire(w, n), -1);
    /* too short */
    hex("03 01 01 00", w, &n);
    CHECK_EQ(feed_wire(w, n), -1);
    /* empty frame */
    hex("00", w, &n);
    CHECK_EQ(feed_wire(w, n), -1);
    /* unknown type 0x7E and reply type 0x80 */
    n = keys_frame_build(0x7E, 1, NULL, 0, w);
    CHECK_EQ(feed_wire(w, n), -1);
    n = keys_frame_build(KEYS_T_REPLY, 1, NULL, 0, w);
    CHECK_EQ(feed_wire(w, n), -1);

    /* decoded frame of 33 bytes with a good crc */
    uint8_t raw[33];
    memset(raw, 0x11, sizeof raw);
    raw[0] = KEYS_T_PING;
    uint16_t crc = keys_crc16(raw, 31);
    raw[31] = (uint8_t)crc;
    raw[32] = (uint8_t)(crc >> 8);
    n = keys_cobs_encode(raw, 33, w);
    w[n++] = 0;
    CHECK(n <= 41);
    CHECK_EQ(feed_wire(w, n), -1);

    /* overlong: 41 non-zero bytes then a good frame glued on */
    uint8_t big[64];
    memset(big, 0x01, 41);
    big[41] = 0;
    CHECK_EQ(feed_wire(big, 42), -1);
    /* overlong without a delimiter, then the delimiter closes it */
    memset(big, 0x05, 50);
    CHECK_EQ(feed_wire(big, 50), -1);
    n = keys_frame_build(KEYS_T_PING, 9, NULL, 0, w);
    CHECK_EQ(feed_wire(w, n), -1); /* frame bytes are part of the dropped run */
    CHECK_EQ(feed_wire(w, n), KEYS_OK);
    CHECK_EQ(R.seq, 9);

    /* 40 collected bytes is still a frame */
    uint8_t full[32];
    full[0] = KEYS_T_KEYBOARD;
    full[1] = 3;
    memset(full + 2, 0x04, 28);
    crc = keys_crc16(full, 30);
    full[30] = (uint8_t)crc;
    full[31] = (uint8_t)(crc >> 8);
    n = keys_cobs_encode(full, 32, w);
    w[n++] = 0;
    CHECK_EQ(feed_wire(w, n), KEYS_BAD_ARG); /* wrong payload length */
}

static void test_duplicate(void)
{
    g_test = "duplicate rule";
    session();

    CHECK_EQ(req_seq(KEYS_T_MOUSE_REL, 7, (const uint8_t[]){10, 0, 0, 0}, 4), KEYS_OK);
    size_t mark = F.txn;
    CHECK_EQ(req_seq(KEYS_T_MOUSE_REL, 7, (const uint8_t[]){10, 0, 0, 0}, 4), KEYS_OK);
    CHECK(F.txn - mark > 0);
    tick(3);
    int sum = 0;
    for (int i = 0; i < F.nrep; i++) {
        if (F.reps[i].ep == KEYS_EP_MOUSE_REL) {
            sum += (int8_t)F.reps[i].b[1];
        }
    }
    CHECK_EQ(sum, 10);

    /* the stored reply is resent byte for byte, even when state moved on */
    size_t a0 = F.txn;
    CHECK_EQ(req_seq(KEYS_T_WHEEL, 8, (const uint8_t[]){1, 0}, 2), KEYS_OK);
    size_t a1 = F.txn;
    F.leds = 0x07;
    CHECK_EQ(req_seq(KEYS_T_WHEEL, 8, (const uint8_t[]){1, 0}, 2), KEYS_OK);
    size_t a2 = F.txn;
    CHECK_EQ(a1 - a0, a2 - a1);
    CHECK(memcmp(F.tx + a0, F.tx + a1, a1 - a0) == 0);
    CHECK_EQ(R.payload[2], 0); /* old leds */
    tick(3);
    sum = 0;
    for (int i = 0; i < F.nrep; i++) {
        if (F.reps[i].ep == KEYS_EP_MOUSE_REL) {
            sum += (int8_t)F.reps[i].b[3];
        }
    }
    CHECK_EQ(sum, 1);

    /* a different seq is applied */
    CHECK_EQ(req_seq(KEYS_T_WHEEL, 9, (const uint8_t[]){1, 0}, 2), KEYS_OK);
    CHECK_EQ(R.payload[2], 0x07);

    /* a rejected request is remembered too */
    CHECK_EQ(req_seq(KEYS_T_KEYBOARD, 10, (const uint8_t[]){0, 0x66, 0, 0, 0, 0, 0}, 7),
             KEYS_BLOCKED);
    CHECK_EQ(req_seq(KEYS_T_KEYBOARD, 10, (const uint8_t[]){0, 0x04, 0, 0, 0, 0, 0}, 7),
             KEYS_BLOCKED);

    /* HELLO is applied whatever its seq */
    CHECK_EQ(req_seq(KEYS_T_KEYBOARD, 11, (const uint8_t[]){0, 0x04, 0, 0, 0, 0, 0}, 7),
             KEYS_OK);
    tick(4); /* the events before it go out first, one report each */
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[1], 0x04);
    CHECK_EQ(req_seq(KEYS_T_HELLO, 11, NULL, 0), KEYS_OK);
    keys_core_poll(&C);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    /* and becomes the remembered request */
    size_t h0 = F.txn;
    CHECK_EQ(req_seq(KEYS_T_KEYBOARD, 11, (const uint8_t[]){0, 0x05, 0, 0, 0, 0, 0}, 7),
             KEYS_OK);
    CHECK_EQ(F.txn - h0, 14u); /* the 12-byte HELLO reply, encoded */
    CHECK_EQ(R.len, 8);
    keys_core_poll(&C);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));

    /* no remembered request at start: seq 0 is applied */
    setup();
    CHECK_EQ(req_seq(KEYS_T_PING, 0, NULL, 0), KEYS_OK);
}

static void test_hello(void)
{
    g_test = "hello";
    setup();
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(flags() & KEYS_F_FRESH);
    tick(600);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(flags() & KEYS_F_TIMED_OUT);

    CHECK_EQ(hello(), KEYS_OK);
    CHECK_EQ(R.len, 8);
    CHECK_EQ(R.payload[4], 0); /* queued */
    CHECK_EQ(R.payload[5], 2); /* protocol */
    CHECK_EQ(R.payload[6], 0);
    CHECK_EQ(R.payload[7], 2); /* firmware 0.2 */
    CHECK(!(flags() & KEYS_F_FRESH));
    CHECK(!(flags() & KEYS_F_TIMED_OUT));

    /* releases everything and resets the mouse mode */
    F.nrep = 0;
    kbd(0x02, 0x04, 0);
    buttons(0x01);
    consumer(0xE9);
    tick(1);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_BUSY); /* events still wait */
    tick(4);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    tick(1);
    mabs(100, 100);
    buttons(0x02);
    tick(1);
    CHECK_EQ(hello(), KEYS_OK);
    tick(1);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    CHECK_EQ(last(KEYS_EP_MOUSE_ABS)->b[0], 0);
    CHECK_EQ(last(KEYS_EP_CONSUMER)->b[0], 0);
    CHECK_EQ(mabs(5, 5), KEYS_BAD_ARG);
    CHECK_EQ(mrel(1, 1), KEYS_OK);

    /* layout is kept */
    CHECK_EQ(layout(KEYS_LAYOUT_SIMPLE), KEYS_OK);
    tick(1000);
    F.configured = true;
    CHECK_EQ(hello(), KEYS_OK);
    CHECK(flags() & KEYS_F_SIMPLE);
    CHECK_EQ(keys_core_layout(&C), KEYS_LAYOUT_SIMPLE);

    /* HELLO with a payload is malformed and not applied */
    kbd(0, 0x04, 0);
    tick(1);
    CHECK_EQ(req(KEYS_T_HELLO, (const uint8_t[]){1}, 1), KEYS_BAD_ARG);
    tick(1);
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[1], 0x04);
}

static void test_silence(void)
{
    g_test = "silence rule";
    session();
    kbd(0x01, 0x04, 0x05);
    buttons(0x03);
    consumer(0xCD);
    tick(1);
    int nk = count(KEYS_EP_KEYBOARD);
    tick(498); /* 499 ms since the request */
    CHECK_EQ(count(KEYS_EP_KEYBOARD), nk);
    tick(1); /* 500 ms */
    CHECK_EQ(count(KEYS_EP_KEYBOARD), nk + 1);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0);
    CHECK_EQ(last(KEYS_EP_CONSUMER)->b[0], 0);
    int total = F.nrep;
    tick(3000);
    CHECK_EQ(F.nrep, total); /* nothing further */
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(flags() & KEYS_F_TIMED_OUT);

    /* PING keeps the session alive */
    session();
    kbd(0, 0x04, 0);
    for (int i = 0; i < 20; i++) {
        tick(100);
        ping();
    }
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 1);
    CHECK(!(flags() & KEYS_F_TIMED_OUT));

    /* invalid frames do not keep it alive */
    session();
    kbd(0, 0x04, 0);
    tick(300);
    uint8_t w[8];
    size_t n = keys_frame_build(0x7E, 50, NULL, 0, w);
    feed(w, n);
    tick(200);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 2);

    /* nothing is sent after start without a request */
    setup();
    tick(10000);
    CHECK_EQ(F.nrep, 0);
}

static void test_blocked(void)
{
    g_test = "blocked tables";
    session();
    const uint8_t ctrl[] = {0x01, 0x10};
    const uint8_t alt[] = {0x04, 0x40};
    const uint8_t del[] = {0x4C, 0x63};

    for (int c = 0; c < 2; c++) {
        for (int a = 0; a < 2; a++) {
            for (int d = 0; d < 2; d++) {
                CHECK_EQ(kbd((uint8_t)(ctrl[c] | alt[a]), del[d], 0), KEYS_BLOCKED);
                CHECK_EQ(kbd((uint8_t)(ctrl[c] | alt[a] | 0x02), 0x04, del[d]), KEYS_BLOCKED);
            }
            CHECK(keys_kbd_blocked((uint8_t)(ctrl[c] | alt[a]),
                                   (const uint8_t[]){0, 0, 0, 0, 0, 0x63}));
        }
    }
    /* not the full combination */
    CHECK_EQ(kbd(0x01, 0x4C, 0), KEYS_OK);
    CHECK_EQ(kbd(0x04, 0x4C, 0), KEYS_OK);
    CHECK_EQ(kbd(0x11, 0x63, 0), KEYS_OK);
    CHECK_EQ(kbd(0x05, 0x04, 0), KEYS_OK);

    /* SysRq */
    CHECK_EQ(kbd(0x04, 0x46, 0), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x40, 0x46, 0), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x44, 0x04, 0x46), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x00, 0x46, 0), KEYS_OK);
    CHECK_EQ(kbd(0x01, 0x46, 0), KEYS_OK);

    /* Power key */
    CHECK_EQ(kbd(0x00, 0x66, 0), KEYS_BLOCKED);
    CHECK_EQ(kbd6(0x00, (const uint8_t[]){4, 5, 6, 7, 8, 0x66}), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x02, 0x66, 0), KEYS_BLOCKED);

    /* CONSUMER 0x30 to 0x34 */
    for (uint16_t u = 0x30; u <= 0x34; u++) {
        CHECK_EQ(consumer(u), KEYS_BLOCKED);
    }
    CHECK_EQ(consumer(0x2F), KEYS_OK);
    CHECK_EQ(consumer(0x35), KEYS_OK);
    CHECK_EQ(consumer(0xE9), KEYS_OK);
    CHECK_EQ(consumer(0x0130), KEYS_OK);

    /* a blocked request leaves the earlier state in place */
    session();
    CHECK_EQ(kbd(0x02, 0x04, 0), KEYS_OK);
    CHECK_EQ(consumer(0xE9), KEYS_OK);
    tick(3);
    int nk = count(KEYS_EP_KEYBOARD), nc = count(KEYS_EP_CONSUMER);
    CHECK_EQ(kbd(0x05, 0x4C, 0), KEYS_BLOCKED);
    CHECK_EQ(consumer(0x32), KEYS_BLOCKED);
    tick(5);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), nk);
    CHECK_EQ(count(KEYS_EP_CONSUMER), nc);
    CHECK_EQ(C.kbd.mods, 0x02);
    CHECK_EQ(C.kbd.keys[0], 0x04);
    CHECK_EQ(C.consumer, 0xE9);
}

static void check_action_timing(uint8_t action, uint8_t arg, int ep, const uint8_t *press,
                                size_t plen)
{
    session();
    uint32_t t0 = F.now;
    CHECK_EQ(guarded(action, arg), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    tick(1);
    CHECK_EQ(count(ep), 1);
    CHECK(memcmp(last(ep)->b, press, plen) == 0);
    uint32_t tp = last(ep)->t;
    CHECK_EQ(tp, t0 + 1);
    tick(99); /* 99 ms after the press */
    CHECK_EQ(count(ep), 1);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_BUSY);
    tick(1); /* 100 ms after the press */
    CHECK_EQ(count(ep), 2);
    CHECK(zero_report(last(ep), plen));
    CHECK_EQ(last(ep)->t - tp, 100u);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(!(flags() & KEYS_F_BUSY));
    tick(50);
    CHECK_EQ(count(ep), 2);
}

static void test_guarded(void)
{
    g_test = "guarded actions";

    check_action_timing(1, 0, KEYS_EP_KEYBOARD, (const uint8_t[]){0x05, 0x4C, 0, 0, 0, 0, 0}, 7);
    check_action_timing(6, 0x15, KEYS_EP_KEYBOARD,
                        (const uint8_t[]){0x04, 0x46, 0x15, 0, 0, 0, 0}, 7);
    check_action_timing(3, 0, KEYS_EP_SYSTEM, (const uint8_t[]){KEYS_SYS_POWER}, 1);
    check_action_timing(4, 0, KEYS_EP_SYSTEM, (const uint8_t[]){KEYS_SYS_SLEEP}, 1);
    check_action_timing(5, 0, KEYS_EP_SYSTEM, (const uint8_t[]){KEYS_SYS_WAKE}, 1);

    /* actions 1 and 6 release a held keyboard first */
    session();
    kbd(0x02, 0x04, 0);
    tick(1);
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    tick(1);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 2); /* the release */
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    tick(1);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 3); /* then the press */
    CHECK(zero_report(&F.reps[F.nrep - 2], 7));
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[0], 0x05);
    tick(100);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    CHECK_EQ(C.kbd.keys[0], 0); /* the held key does not come back */

    /* action 2: USB wake */
    session();
    CHECK_EQ(guarded(2, 0), KEYS_NOT_READY);
    F.suspended = true;
    CHECK_EQ(guarded(2, 0), KEYS_NOT_READY);
    CHECK_EQ(F.wakes, 0);
    F.wake_allowed = true;
    CHECK_EQ(guarded(2, 0), KEYS_OK);
    CHECK_EQ(F.wakes, 1);
    CHECK(flags() & KEYS_F_BUSY);
    CHECK(flags() & KEYS_F_WAKE_ALLOWED);
    tick(99);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    tick(1);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(!(flags() & KEYS_F_BUSY));
    CHECK_EQ(F.nrep, 0);
    F.wake_allowed = false;
    F.suspended = false;
    F.configured = false;
    F.suspended = true;
    F.wake_allowed = true;
    CHECK_EQ(guarded(2, 0), KEYS_NOT_READY);

    /* BAD_ARG */
    session();
    CHECK_EQ(req(KEYS_T_GUARDED, (const uint8_t[]){1, 0, 0xFF}, 3), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_GUARDED, (const uint8_t[]){1, 0, 0xFE, 0}, 4), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_GUARDED, (const uint8_t[]){1, 0}, 2), KEYS_BAD_ARG);
    CHECK_EQ(guarded(0, 0), KEYS_BAD_ARG);
    CHECK_EQ(guarded(7, 0), KEYS_BAD_ARG);
    CHECK_EQ(guarded(0xFF, 0), KEYS_BAD_ARG);
    for (uint8_t a = 1; a <= 5; a++) {
        CHECK_EQ(guarded(a, 1), KEYS_BAD_ARG);
    }
    CHECK_EQ(guarded(6, 0), KEYS_BAD_ARG);
    CHECK_EQ(guarded(6, 0x03), KEYS_BAD_ARG);
    CHECK_EQ(guarded(6, 0x28), KEYS_BAD_ARG);
    tick(5);
    CHECK_EQ(F.nrep, 0);
    CHECK_EQ(guarded(6, 0x04), KEYS_OK);
    tick(200);
    CHECK_EQ(guarded(6, 0x27), KEYS_OK);
    tick(200);

    /* NOT_READY for 1 and 3 to 6 */
    for (uint8_t a = 1; a <= 6; a++) {
        if (a == 2) {
            continue;
        }
        uint8_t arg = a == 6 ? 0x10 : 0;
        session();
        F.configured = false;
        CHECK_EQ(guarded(a, arg), KEYS_NOT_READY);
        F.configured = true;
        F.suspended = true;
        CHECK_EQ(guarded(a, arg), KEYS_NOT_READY);
        tick(10);
        CHECK_EQ(F.nrep, 0);
    }

    /* UNSUPPORTED in the simple layout for 3 to 5 */
    session();
    layout(KEYS_LAYOUT_SIMPLE);
    tick(1000);
    F.configured = true;
    for (uint8_t a = 3; a <= 5; a++) {
        CHECK_EQ(guarded(a, 0), KEYS_UNSUPPORTED);
    }
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    tick(200);

    /* BUSY: everything except PING and HELLO, nothing changes */
    session();
    CHECK_EQ(guarded(3, 0), KEYS_OK);
    tick(1);
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_BUSY);
    CHECK_EQ(buttons(1), KEYS_BUSY);
    CHECK_EQ(mrel(5, 5), KEYS_BUSY);
    CHECK_EQ(wheel(1, 0), KEYS_BUSY);
    CHECK_EQ(consumer(0xE9), KEYS_BUSY);
    CHECK_EQ(mode(1), KEYS_BUSY);
    CHECK_EQ(guarded(4, 0), KEYS_BUSY);
    CHECK_EQ(layout(1), KEYS_BUSY);
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, NULL, 0), KEYS_BUSY);
    CHECK_EQ(req(KEYS_T_UPDATE_MODE, NULL, 0), KEYS_BUSY);
    CHECK_EQ(req(KEYS_T_KEYBOARD, (const uint8_t[]){0, 0x04}, 2), KEYS_BAD_ARG);
    CHECK_EQ(F.leaves, 0);
    /* release-all is always accepted */
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    CHECK_EQ(buttons(0), KEYS_OK);
    CHECK_EQ(consumer(0), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    tick(5);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 0);
    CHECK_EQ(count(KEYS_EP_SYSTEM), 1);
    /* HELLO ends the action and releases everything */
    CHECK_EQ(hello(), KEYS_OK);
    CHECK(!(flags() & KEYS_F_BUSY));
    tick(1);
    CHECK_EQ(count(KEYS_EP_SYSTEM), 2);
    CHECK_EQ(last(KEYS_EP_SYSTEM)->b[0], 0);
    tick(200);
    CHECK_EQ(count(KEYS_EP_SYSTEM), 2);

    /* a press that cannot go out is dropped after 100 ms */
    session();
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    F.ready[KEYS_EP_KEYBOARD] = false;
    tick(100);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(!(flags() & KEYS_F_BUSY));
    F.ready[KEYS_EP_KEYBOARD] = true;
    tick(10);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);

    /* a bus reset during the hold releases at once */
    session();
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    tick(10);
    keys_core_bus_reset(&C);
    CHECK_EQ(ping(), KEYS_OK);
    CHECK(!(flags() & KEYS_F_BUSY));
    tick(200);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 1);
}

static void test_status_cases(void)
{
    g_test = "status cases";

    /* NOT_READY */
    session();
    F.configured = false;
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_NOT_READY);
    CHECK_EQ(buttons(1), KEYS_NOT_READY);
    CHECK_EQ(mrel(1, 1), KEYS_NOT_READY);
    CHECK_EQ(wheel(1, 1), KEYS_NOT_READY);
    CHECK_EQ(consumer(0xE9), KEYS_NOT_READY);
    CHECK_EQ(mode(1), KEYS_NOT_READY);
    CHECK(!(flags() & KEYS_F_CONFIGURED));
    F.configured = true;
    F.suspended = true;
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_NOT_READY);
    CHECK(flags() & KEYS_F_SUSPENDED);
    tick(10);
    CHECK_EQ(F.nrep, 0);
    CHECK_EQ(C.kbd.keys[0], 0);
    CHECK_EQ(C.mode, KEYS_MODE_REL);

    /* no report while suspended, the latest state goes out on resume */
    session();
    kbd(0, 0x04, 0);
    tick(1);
    F.suspended = true;
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    tick(10);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 1);
    F.suspended = false;
    tick(1);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 2);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));

    /* release-all always accepted: unconfigured, suspended, simple */
    session();
    F.configured = false;
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    CHECK_EQ(buttons(0), KEYS_OK);
    CHECK_EQ(consumer(0), KEYS_OK);
    F.configured = true;
    F.suspended = true;
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    CHECK_EQ(buttons(0), KEYS_OK);
    CHECK_EQ(consumer(0), KEYS_OK);
    F.suspended = false;
    layout(KEYS_LAYOUT_SIMPLE);
    tick(1000);
    F.configured = true;
    CHECK_EQ(consumer(0), KEYS_OK);
    CHECK_EQ(consumer(0xE9), KEYS_UNSUPPORTED);

    /* UNSUPPORTED */
    session();
    CHECK_EQ(req(KEYS_T_UPDATE_MODE, NULL, 0), KEYS_UNSUPPORTED);
    CHECK_EQ(req(KEYS_T_UPDATE_MODE, (const uint8_t[]){1, 2, 3}, 3), KEYS_UNSUPPORTED);
    layout(KEYS_LAYOUT_SIMPLE);
    tick(1000);
    F.configured = true;
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_UNSUPPORTED);
    CHECK_EQ(mabs(10, 10), KEYS_UNSUPPORTED);
    CHECK_EQ(consumer(0xE9), KEYS_UNSUPPORTED);
    CHECK_EQ(mode(KEYS_MODE_REL), KEYS_OK);
    CHECK_EQ(mrel(10, 10), KEYS_OK);

    /* BAD_ARG */
    session();
    CHECK_EQ(req(KEYS_T_PING, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_KEYBOARD, (const uint8_t[]){0, 4, 0, 0, 0, 0}, 6), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_KEYBOARD, (const uint8_t[]){0, 4, 0, 0, 0, 0, 0, 0}, 8), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_KEYBOARD, (const uint8_t[]){0, 0, 0, 0, 0, 0}, 6), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_MOUSE_BUTTONS, NULL, 0), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_MOUSE_BUTTONS, (const uint8_t[]){0, 0}, 2), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_MOUSE_REL, (const uint8_t[]){1, 0, 1}, 3), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_WHEEL, (const uint8_t[]){1}, 1), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_CONSUMER, (const uint8_t[]){0xE9}, 1), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_CONSUMER, (const uint8_t[]){0, 0, 0}, 3), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_MOUSE_MODE, NULL, 0), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_USB_LAYOUT, NULL, 0), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);
    for (uint8_t k = 0x01; k <= 0x03; k++) {
        CHECK_EQ(kbd(0, k, 0), KEYS_BAD_ARG);
        CHECK_EQ(kbd6(0, (const uint8_t[]){0, 0, 0, 0, 0, k}), KEYS_BAD_ARG);
    }
    CHECK_EQ(kbd(0, 0xE0, 0), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0, 0xE7, 0), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0, 0xFF, 0), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0, 0x04, 0xE0), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0xFF, 0x04, 0xDF), KEYS_OK);
    CHECK_EQ(buttons(0x20), KEYS_BAD_ARG);
    CHECK_EQ(buttons(0x40), KEYS_BAD_ARG);
    CHECK_EQ(buttons(0x80), KEYS_BAD_ARG);
    CHECK_EQ(buttons(0x1F), KEYS_OK);
    CHECK_EQ(mode(2), KEYS_BAD_ARG);
    CHECK_EQ(mode(0xFF), KEYS_BAD_ARG);
    CHECK_EQ(layout(2), KEYS_BAD_ARG);
    CHECK_EQ(mabs(10, 10), KEYS_BAD_ARG); /* relative mode */
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_BUSY); /* the events above still wait */
    tick(4);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    CHECK_EQ(mrel(1, 1), KEYS_BAD_ARG);    /* absolute mode */
    CHECK_EQ(mabs(32768, 0), KEYS_BAD_ARG);
    CHECK_EQ(mabs(0, 32768), KEYS_BAD_ARG);
    CHECK_EQ(mabs(0xFFFF, 0xFFFF), KEYS_BAD_ARG);
    CHECK_EQ(mabs(32767, 32767), KEYS_OK);
    CHECK_EQ(mabs(0, 0), KEYS_OK);
    /* a bad request changes nothing */
    tick(2);
    const fake_report_t *a = last(KEYS_EP_MOUSE_ABS);
    CHECK_EQ(a->b[1] | (a->b[2] << 8), 0);
    CHECK_EQ(a->b[3] | (a->b[4] << 8), 0);
}

static void test_rel_split(void)
{
    g_test = "relative split";
    session();
    CHECK_EQ(mrel(-300, 5), KEYS_OK);
    tick(10);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 3);
    CHECK_EQ((int8_t)F.reps[0].b[1], -127);
    CHECK_EQ((int8_t)F.reps[0].b[2], 5);
    CHECK_EQ((int8_t)F.reps[1].b[1], -127);
    CHECK_EQ((int8_t)F.reps[1].b[2], 0);
    CHECK_EQ((int8_t)F.reps[2].b[1], -46);
    CHECK_EQ((int8_t)F.reps[2].b[2], 0);

    session();
    CHECK_EQ(mrel(32767, -32768), KEYS_OK);
    tick(400);
    int sx = 0, sy = 0, n = 0;
    for (int i = 0; i < F.nrep; i++) {
        int8_t dx = (int8_t)F.reps[i].b[1], dy = (int8_t)F.reps[i].b[2];
        CHECK(dx != -128 && dy != -128);
        sx += dx;
        sy += dy;
        n++;
    }
    CHECK_EQ(sx, 32767);
    CHECK_EQ(sy, -32768);
    CHECK_EQ(n, 259);

    /* the wheel splits too. The button event goes out first as its own
     * report, and the wheel reports keep the button */
    session();
    buttons(0x01);
    wheel(-128, 127);
    tick(5);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 3);
    CHECK_EQ(F.reps[0].b[0], 0x01);
    CHECK_EQ((int8_t)F.reps[0].b[3], 0);
    CHECK_EQ((int8_t)F.reps[1].b[3], -127);
    CHECK_EQ((int8_t)F.reps[1].b[4], 127);
    CHECK_EQ(F.reps[1].b[0], 0x01);
    CHECK_EQ((int8_t)F.reps[2].b[3], -1);
    CHECK_EQ(F.reps[2].b[0], 0x01);

    /* movement that waits adds up with the newest waiting movement */
    session();
    F.ready[KEYS_EP_MOUSE_REL] = false;
    mrel(10, 0); /* waits: an earlier report is still in the endpoint */
    tick(1);
    mrel(20, -3); /* added to the one that waits */
    mrel(5, 5);
    CHECK_EQ(R.payload[4], 2); /* one waiting, one on the way */
    tick(1);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 0);
    F.ready[KEYS_EP_MOUSE_REL] = true;
    tick(2);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 1);
    CHECK_EQ((int8_t)F.reps[0].b[1], 35);
    CHECK_EQ((int8_t)F.reps[0].b[2], 2);
    /* movement never merges across another kind of event */
    session();
    F.ready[KEYS_EP_MOUSE_REL] = false;
    mrel(10, 0);
    buttons(0x01);
    mrel(7, 0);
    mrel(1, 1);
    F.ready[KEYS_EP_MOUSE_REL] = true;
    tick(4);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 3);
    CHECK_EQ((int8_t)F.reps[0].b[1], 10);
    CHECK_EQ(F.reps[0].b[0], 0x00);
    CHECK_EQ((int8_t)F.reps[1].b[1], 0);
    CHECK_EQ(F.reps[1].b[0], 0x01);
    CHECK_EQ((int8_t)F.reps[2].b[1], 8);
    CHECK_EQ((int8_t)F.reps[2].b[2], 1);
    CHECK_EQ(F.reps[2].b[0], 0x01);

    /* a refused report is retried */
    session();
    F.refuse = true;
    mrel(5, 0);
    tick(3);
    F.refuse = false;
    tick(1);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 1);
    CHECK_EQ((int8_t)F.reps[0].b[1], 5);

    /* every keyboard state goes out, in order, however late the endpoint
     * becomes ready (version 1 sent only the latest) */
    session();
    F.ready[KEYS_EP_KEYBOARD] = false;
    kbd(0, 0x04, 0);
    kbd(0, 0x05, 0);
    kbd(0x02, 0x06, 0);
    tick(3);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);
    F.ready[KEYS_EP_KEYBOARD] = true;
    tick(3);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 3);
    CHECK_EQ(F.reps[0].b[1], 0x04);
    CHECK_EQ(F.reps[1].b[1], 0x05);
    CHECK_EQ(F.reps[2].b[0], 0x02);
    CHECK_EQ(F.reps[2].b[1], 0x06);
    /* a press and release before the endpoint is ready both arrive */
    F.ready[KEYS_EP_KEYBOARD] = false;
    kbd(0x02, 0x06, 0x07);
    kbd(0x02, 0x06, 0);
    F.ready[KEYS_EP_KEYBOARD] = true;
    tick(3);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 5);
    CHECK_EQ(F.reps[3].b[2], 0x07);
    CHECK_EQ(F.reps[4].b[2], 0x00);
}

static void test_mode_layout(void)
{
    g_test = "mode and layout";

    /* buttons and wheel go to the mouse of the active mode */
    session();
    buttons(0x01);
    tick(1);
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0x01);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    tick(1);
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0x00); /* released first */
    CHECK_EQ(count(KEYS_EP_MOUSE_ABS), 0);          /* no position yet */
    buttons(0x02);
    wheel(3, 0);
    tick(5);
    CHECK_EQ(count(KEYS_EP_MOUSE_ABS), 0);
    CHECK_EQ(mabs(1000, 2000), KEYS_OK);
    tick(1);
    const fake_report_t *a = last(KEYS_EP_MOUSE_ABS);
    CHECK_EQ(a->b[0], 0x02);
    CHECK_EQ(a->b[1] | (a->b[2] << 8), 1000);
    CHECK_EQ(a->b[3] | (a->b[4] << 8), 2000);
    CHECK_EQ((int8_t)a->b[5], 3);
    int nrel = count(KEYS_EP_MOUSE_REL);
    wheel(-2, 1);
    tick(1);
    CHECK_EQ((int8_t)last(KEYS_EP_MOUSE_ABS)->b[5], -2);
    CHECK_EQ((int8_t)last(KEYS_EP_MOUSE_ABS)->b[6], 1);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), nrel);
    CHECK_EQ(mode(KEYS_MODE_REL), KEYS_OK);
    tick(1);
    CHECK_EQ(last(KEYS_EP_MOUSE_ABS)->b[0], 0x00);
    buttons(0x04);
    tick(1);
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0x04);
    /* a mode change waits until the target has collected what went before */
    F.ready[KEYS_EP_MOUSE_REL] = false;
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_BUSY);
    CHECK_EQ(C.mode, KEYS_MODE_REL);
    F.ready[KEYS_EP_MOUSE_REL] = true;
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    tick(1);
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0x00);
    CHECK_EQ(mode(KEYS_MODE_REL), KEYS_OK);

    /* layout change */
    session();
    kbd(0, 0x04, 0);
    tick(1);
    CHECK_EQ(layout(KEYS_LAYOUT_FULL), KEYS_OK); /* no change */
    CHECK_EQ(F.leaves, 0);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    CHECK_EQ(layout(KEYS_LAYOUT_SIMPLE), KEYS_OK);
    CHECK(flags() & KEYS_F_SIMPLE);
    CHECK(!(flags() & KEYS_F_CONFIGURED));
    CHECK_EQ(F.leaves, 1);
    CHECK_EQ(F.layout, KEYS_LAYOUT_SIMPLE);
    CHECK_EQ(C.kbd.keys[0], 0);
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_NOT_READY);
    tick(999);
    CHECK_EQ(F.joins, 0);
    tick(1);
    CHECK_EQ(F.joins, 1);
    F.configured = true;
    keys_core_configured(&C);
    CHECK_EQ(mrel(1, 0), KEYS_OK); /* mode went back to relative */
    CHECK_EQ(layout(KEYS_LAYOUT_FULL), KEYS_OK);
    CHECK(!(flags() & KEYS_F_SIMPLE));
    CHECK_EQ(F.layout, KEYS_LAYOUT_FULL);
    CHECK_EQ(F.leaves, 2);
    tick(1000);
    CHECK_EQ(F.joins, 2);

    /* USB_RECONNECT */
    session();
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, NULL, 0), KEYS_OK);
    CHECK_EQ(F.leaves, 1);
    CHECK_EQ(F.layout_calls, 1); /* only the one from init */
    tick(999);
    CHECK_EQ(F.joins, 0);
    tick(1);
    CHECK_EQ(F.joins, 1);

    /* rule K-4 */
    setup();
    F.configured = false;
    tick(4999);
    CHECK_EQ(F.leaves, 0);
    tick(1);
    CHECK_EQ(F.leaves, 1);
    tick(1000);
    CHECK_EQ(F.joins, 1);
    tick(4999);
    CHECK_EQ(F.leaves, 1);
    tick(1);
    CHECK_EQ(F.leaves, 2);
    tick(1000);
    tick(3000);
    keys_core_bus_reset(&C);
    tick(4999);
    CHECK_EQ(F.leaves, 2);
    tick(1);
    CHECK_EQ(F.leaves, 3);
    /* configured: never */
    setup();
    tick(20000);
    CHECK_EQ(F.leaves, 0);
    F.suspended = true;
    tick(20000);
    CHECK_EQ(F.leaves, 0);

    /* bus reset and new configuration release everything */
    session();
    kbd(0x02, 0x04, 0);
    buttons(0x01);
    consumer(0xE9);
    tick(1);
    int n = F.nrep;
    keys_core_bus_reset(&C);
    tick(5);
    CHECK_EQ(F.nrep, n); /* the target already forgot them */
    CHECK_EQ(C.kbd.keys[0], 0);
    CHECK_EQ(C.rel_buttons, 0);
    CHECK_EQ(C.consumer, 0);
    kbd(0, 0x05, 0);
    tick(1);
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[1], 0x05);
    keys_core_configured(&C);
    tick(5);
    CHECK_EQ(C.kbd.keys[0], 0);
    kbd(0, 0x05, 0);
    tick(1);
    CHECK_EQ(last(KEYS_EP_KEYBOARD)->b[1], 0x05);
    keys_core_unconfigured(&C);
    CHECK_EQ(C.kbd.keys[0], 0);

    /* abs position kept across a reset is not sent again by itself */
    session();
    mode(KEYS_MODE_ABS);
    mabs(500, 600);
    tick(1);
    n = count(KEYS_EP_MOUSE_ABS);
    keys_core_bus_reset(&C);
    tick(10);
    CHECK_EQ(count(KEYS_EP_MOUSE_ABS), n);
}

/* section 3, order of checks: each adjacent pair of steps, plus GUARDED */
static void enter_simple(void)
{
    layout(KEYS_LAYOUT_SIMPLE);
    tick(1000);
    F.configured = true;
    keys_core_configured(&C);
}

static void test_order(void)
{
    g_test = "order of checks";

    /* 1 before 2: a release request with a wrong length is BAD_ARG */
    session();
    CHECK_EQ(req(KEYS_T_KEYBOARD, (const uint8_t[]){0, 0, 0, 0, 0, 0}, 6), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_MOUSE_BUTTONS, (const uint8_t[]){0, 0}, 2), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_CONSUMER, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);

    /* 1 before 3: a blocked request with a bad value is BAD_ARG */
    CHECK_EQ(kbd(0x05, 0x4C, 0x01), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0x00, 0x66, 0xE0), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_CONSUMER, (const uint8_t[]){0x30, 0, 0}, 3), KEYS_BAD_ARG);

    /* 2 before 4, and 3 before 4: while busy a release is OK, a blocked
     * request is BLOCKED, a bad one is BAD_ARG (1 before 4) */
    session();
    CHECK_EQ(guarded(3, 0), KEYS_OK);
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    CHECK_EQ(buttons(0), KEYS_OK);
    CHECK_EQ(consumer(0), KEYS_OK);
    CHECK_EQ(kbd(0x05, 0x4C, 0), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x40, 0x46, 0), KEYS_BLOCKED);
    CHECK_EQ(kbd(0x00, 0x66, 0), KEYS_BLOCKED);
    CHECK_EQ(consumer(0x30), KEYS_BLOCKED);
    CHECK_EQ(kbd(0, 0x02, 0), KEYS_BAD_ARG);
    CHECK_EQ(buttons(0x80), KEYS_BAD_ARG);
    CHECK_EQ(mode(2), KEYS_BAD_ARG);
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_BUSY);
    tick(200);

    /* 3 before 5: a blocked CONSUMER usage in the simple layout */
    session();
    enter_simple();
    for (uint16_t u = 0x30; u <= 0x34; u++) {
        CHECK_EQ(consumer(u), KEYS_BLOCKED);
    }
    CHECK_EQ(consumer(0xE9), KEYS_UNSUPPORTED);

    /* 4 before 5: busy in the simple layout */
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    CHECK_EQ(consumer(0xE9), KEYS_BUSY);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_BUSY);
    CHECK_EQ(mabs(10, 10), KEYS_BUSY);
    tick(200);

    /* 5 before 6: MOUSE_ABS in relative mode in the simple layout */
    CHECK_EQ(mabs(10, 10), KEYS_UNSUPPORTED);

    /* 5 before 7: simple and not configured */
    F.configured = false;
    CHECK_EQ(mabs(10, 10), KEYS_UNSUPPORTED);
    CHECK_EQ(consumer(0xE9), KEYS_UNSUPPORTED);
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_UNSUPPORTED);

    /* 3 before 7: blocked while not configured or suspended */
    session();
    F.configured = false;
    CHECK_EQ(kbd(0x05, 0x4C, 0), KEYS_BLOCKED);
    CHECK_EQ(consumer(0x32), KEYS_BLOCKED);
    F.configured = true;
    F.suspended = true;
    CHECK_EQ(kbd(0x05, 0x63, 0), KEYS_BLOCKED);
    F.suspended = false;

    /* 6 before 7: mode mismatch while not configured or suspended */
    F.configured = false;
    CHECK_EQ(mabs(10, 10), KEYS_BAD_ARG);
    F.configured = true;
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    F.suspended = true;
    CHECK_EQ(mrel(1, 1), KEYS_BAD_ARG);
    CHECK_EQ(mabs(10, 10), KEYS_NOT_READY);
    F.suspended = false;

    /* GUARDED: BAD_ARG before BUSY */
    session();
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    CHECK_EQ(req(KEYS_T_GUARDED, (const uint8_t[]){1, 0, 0xFF}, 3), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_GUARDED, (const uint8_t[]){1, 0}, 2), KEYS_BAD_ARG);
    CHECK_EQ(guarded(7, 0), KEYS_BAD_ARG);
    CHECK_EQ(guarded(6, 0x28), KEYS_BAD_ARG);
    CHECK_EQ(guarded(4, 1), KEYS_BAD_ARG);
    CHECK_EQ(guarded(4, 0), KEYS_BUSY);
    CHECK_EQ(guarded(2, 0), KEYS_BUSY);
    /* USB_LAYOUT and USB_RECONNECT: BAD_ARG before BUSY */
    CHECK_EQ(layout(2), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_USB_LAYOUT, NULL, 0), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);
    CHECK_EQ(layout(1), KEYS_BUSY);
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, NULL, 0), KEYS_BUSY);
    /* PING and HELLO with a payload while busy */
    CHECK_EQ(req(KEYS_T_PING, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);
    CHECK_EQ(req(KEYS_T_HELLO, (const uint8_t[]){0}, 1), KEYS_BAD_ARG);
    CHECK(flags() & KEYS_F_BUSY); /* that HELLO was not applied */
    tick(200);

    /* GUARDED: BUSY before UNSUPPORTED */
    session();
    enter_simple();
    CHECK_EQ(guarded(1, 0), KEYS_OK);
    for (uint8_t a = 3; a <= 5; a++) {
        CHECK_EQ(guarded(a, 0), KEYS_BUSY);
    }
    tick(200);

    /* GUARDED: UNSUPPORTED before NOT_READY */
    F.configured = false;
    for (uint8_t a = 3; a <= 5; a++) {
        CHECK_EQ(guarded(a, 0), KEYS_UNSUPPORTED);
    }
    F.configured = true;
    F.suspended = true;
    for (uint8_t a = 3; a <= 5; a++) {
        CHECK_EQ(guarded(a, 0), KEYS_UNSUPPORTED);
    }
    CHECK_EQ(guarded(1, 0), KEYS_NOT_READY);
    CHECK_EQ(guarded(6, 0x10), KEYS_NOT_READY);
    tick(10);
    CHECK_EQ(F.leaves, 1); /* only the layout change */
}

/* advance time with the heartbeat running, as a sender does while it
 * waits for `queued` to reach 0 */
static void run(uint32_t ms)
{
    for (uint32_t i = 0; i < ms; i++) {
        tick(1);
        if (i % 100 == 99) {
            F.txn = 0;
            ping();
        }
    }
}

/* key i of a test burst: usages 0x04 to 0x1D in turn, pressed on even
 * steps and released on odd steps */
static int burst_step(int i)
{
    return (i & 1) ? kbd(0, 0, 0) : kbd(0, (uint8_t)(0x04 + (i / 2) % 26), 0);
}

static void check_burst(int n)
{
    CHECK_EQ(count(KEYS_EP_KEYBOARD), n);
    int k = 0;
    for (int i = 0; i < F.nrep && k < n; i++) {
        if (F.reps[i].ep != KEYS_EP_KEYBOARD) {
            continue;
        }
        uint8_t want = (k & 1) ? 0 : (uint8_t)(0x04 + (k / 2) % 26);
        if (F.reps[i].b[1] != want) {
            CHECK_EQ(F.reps[i].b[1], want);
            break;
        }
        k++;
    }
    CHECK_EQ(k, n);
}

static void test_queue(void)
{
    g_test = "event queue";

    /* a burst with no pause against a target that collects every 8 ms:
     * every state arrives, in order */
    session();
    F.poll_ms = 8;
    for (int i = 0; i < 60; i++) {
        CHECK_EQ(burst_step(i), KEYS_OK);
    }
    CHECK_EQ(R.payload[4], 60); /* 59 waiting, 1 on the way */
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);
    run(60 * 8 + 16);
    check_burst(60);
    ping();
    CHECK_EQ(R.payload[4], 0);

    /* reports leave no faster than the target collects them */
    for (int i = 1; i < F.nrep; i++) {
        CHECK(F.reps[i].t - F.reps[i - 1].t >= 7);
    }

    /* flow control: a full queue answers BUSY, changes nothing, and the
     * same request goes through later. 300 states, none lost */
    session();
    F.poll_ms = 8;
    int busy_seen = 0;
    for (int i = 0; i < 300; i++) {
        F.txn = 0; /* the fake's reply buffer is small */
        int st = burst_step(i);
        int guard = 0;
        while (st == KEYS_BUSY && guard++ < 1000) {
            busy_seen++;
            tick(1);
            F.txn = 0;
            st = burst_step(i);
        }
        CHECK_EQ(st, KEYS_OK);
    }
    CHECK(busy_seen > 0);
    run(70 * 8);
    check_burst(300);

    /* the queue holds 64 waiting events and one on the way */
    session();
    F.ready[KEYS_EP_KEYBOARD] = false;
    for (int i = 0; i < (int)KEYS_QUEUE_LEN; i++) {
        CHECK_EQ(burst_step(i), KEYS_OK);
    }
    CHECK_EQ(R.payload[4], KEYS_QUEUE_LEN + 1);
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_BUSY);
    CHECK_EQ(kbd(0, 0, 0), KEYS_BUSY);  /* a release needs room too */
    CHECK_EQ(buttons(0x01), KEYS_BUSY);
    CHECK_EQ(mrel(1, 1), KEYS_BUSY);    /* the newest waiting event is no movement */
    CHECK_EQ(ping(), KEYS_OK);
    CHECK_EQ(R.payload[4], KEYS_QUEUE_LEN + 1);
    F.ready[KEYS_EP_KEYBOARD] = true;
    tick(KEYS_QUEUE_LEN + 2);
    check_burst((int)KEYS_QUEUE_LEN);

    /* order is kept across interfaces */
    session();
    F.poll_ms = 8;
    kbd(0x02, 0, 0);  /* Shift down */
    buttons(0x01);    /* click with Shift held */
    buttons(0x00);
    kbd(0, 0, 0);     /* Shift up */
    consumer(0xE9);
    consumer(0);
    tick(100);
    CHECK_EQ(F.nrep, 6);
    CHECK_EQ(F.reps[0].ep, KEYS_EP_KEYBOARD);
    CHECK_EQ(F.reps[0].b[0], 0x02);
    CHECK_EQ(F.reps[1].ep, KEYS_EP_MOUSE_REL);
    CHECK_EQ(F.reps[1].b[0], 0x01);
    CHECK_EQ(F.reps[2].ep, KEYS_EP_MOUSE_REL);
    CHECK_EQ(F.reps[2].b[0], 0x00);
    CHECK_EQ(F.reps[3].ep, KEYS_EP_KEYBOARD);
    CHECK_EQ(F.reps[3].b[0], 0x00);
    CHECK_EQ(F.reps[4].ep, KEYS_EP_CONSUMER);
    CHECK_EQ(F.reps[4].b[0], 0xE9);
    CHECK_EQ(F.reps[5].ep, KEYS_EP_CONSUMER);
    CHECK_EQ(F.reps[5].b[0], 0x00);
    for (int i = 1; i < F.nrep; i++) {
        CHECK(F.reps[i].t > F.reps[i - 1].t); /* each waits for the one before */
    }

    /* absolute: a click lands where the pointer was when it was sent */
    session();
    CHECK_EQ(mode(KEYS_MODE_ABS), KEYS_OK);
    F.poll_ms = 8;
    mabs(100, 100);
    buttons(0x01);
    buttons(0x00);
    mabs(500, 500); /* waits behind the release */
    mabs(900, 900); /* replaces the waiting position */
    tick(100);
    CHECK_EQ(count(KEYS_EP_MOUSE_ABS), 4);
    CHECK_EQ(F.reps[0].b[0], 0x00);
    CHECK_EQ(F.reps[0].b[1] | (F.reps[0].b[2] << 8), 100);
    CHECK_EQ(F.reps[1].b[0], 0x01);
    CHECK_EQ(F.reps[1].b[1] | (F.reps[1].b[2] << 8), 100);
    CHECK_EQ(F.reps[2].b[0], 0x00);
    CHECK_EQ(F.reps[2].b[1] | (F.reps[2].b[2] << 8), 100);
    CHECK_EQ(F.reps[3].b[1] | (F.reps[3].b[2] << 8), 900);

    /* `queued` stays at 1 until the target has collected the last report */
    session();
    F.poll_ms = 8;
    F.now = 8000;
    kbd(0, 0x04, 0);
    CHECK_EQ(R.payload[4], 1);
    tick(1);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 1); /* handed over */
    ping();
    CHECK_EQ(R.payload[4], 1); /* not collected yet */
    tick(8);
    ping();
    CHECK_EQ(R.payload[4], 0);

    /* GUARDED keeps its place: BUSY while events wait, then it runs */
    session();
    F.poll_ms = 8;
    kbd(0, 0x04, 0);
    kbd(0, 0, 0);
    CHECK_EQ(guarded(KEYS_ACT_CAD, 0), KEYS_BUSY);
    CHECK(!(flags() & KEYS_F_BUSY)); /* no action runs */
    tick(40);
    CHECK_EQ(guarded(KEYS_ACT_CAD, 0), KEYS_OK);
    CHECK(flags() & KEYS_F_BUSY);
    /* during the action a release is applied at once, other input is BUSY */
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK);
    CHECK_EQ(kbd(0, 0x05, 0), KEYS_BUSY);
    tick(300);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 4); /* a, up, Control Alt Delete, up */
    CHECK_EQ(F.reps[2].b[0], 0x05);
    CHECK_EQ(F.reps[2].b[1], 0x4C);
    CHECK(zero_report(&F.reps[3], 7));

    /* HELLO empties the queue */
    session();
    F.poll_ms = 100;
    for (int i = 0; i < 10; i++) {
        burst_step(i);
    }
    tick(1); /* the first state goes out */
    CHECK_EQ(hello(), KEYS_OK);
    tick(1000);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 2); /* the first press and its release */
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    ping();
    CHECK_EQ(R.payload[4], 0);

    /* the silence rule empties the queue and releases */
    session();
    F.poll_ms = 100;
    for (int i = 0; i < 20; i++) {
        burst_step(i);
    }
    tick(2000);
    CHECK(count(KEYS_EP_KEYBOARD) <= 7);
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));
    ping();
    CHECK(flags() & KEYS_F_TIMED_OUT);
    CHECK_EQ(R.payload[4], 0);

    /* a target that stops being ready gets nothing more */
    session();
    F.poll_ms = 100;
    for (int i = 0; i < 10; i++) {
        burst_step(i);
    }
    tick(1);
    F.suspended = true;
    tick(1);
    ping();
    CHECK_EQ(R.payload[4], 0);
    CHECK_EQ(kbd(0, 0, 0), KEYS_OK); /* a release is still accepted */
    CHECK_EQ(kbd(0, 0x04, 0), KEYS_NOT_READY);
    F.suspended = false;
    int n0 = count(KEYS_EP_KEYBOARD);
    tick(1000);
    CHECK(count(KEYS_EP_KEYBOARD) - n0 <= 1); /* at most the release */
    CHECK(zero_report(last(KEYS_EP_KEYBOARD), 7));

    /* USB_RECONNECT empties the queue */
    session();
    F.poll_ms = 100;
    for (int i = 0; i < 10; i++) {
        burst_step(i);
    }
    CHECK_EQ(req(KEYS_T_USB_RECONNECT, NULL, 0), KEYS_OK);
    CHECK_EQ(C.q_len, 0);

    /* stall rule: an interface the target does not collect holds the
     * queue for 250 ms, then lets the others through */
    session();
    mrel(5, 0);
    tick(1);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 1);
    F.ready[KEYS_EP_MOUSE_REL] = false; /* the target never collects it */
    kbd(0, 0x04, 0);
    kbd(0, 0, 0);
    tick(KEYS_STALL_MS - 2);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);
    ping();
    CHECK_EQ(R.payload[4], 3);
    tick(4);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 2);
    ping();
    CHECK_EQ(R.payload[4], 0); /* the stalled interface does not count */
    /* later events are not held at all */
    kbd(0, 0x05, 0);
    kbd(0, 0, 0);
    tick(3);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 4);
    /* movement for the stalled interface is kept, latest state only */
    mrel(3, 0);
    buttons(0x01);
    buttons(0x00);
    tick(3);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 1);
    /* the target collects again: the interface holds the queue again */
    F.ready[KEYS_EP_MOUSE_REL] = true;
    tick(2);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 2);
    CHECK_EQ((int8_t)last(KEYS_EP_MOUSE_REL)->b[1], 3);
    F.ready[KEYS_EP_MOUSE_REL] = false;
    buttons(0x01);
    kbd(0, 0x06, 0);
    tick(10);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 4); /* held behind the button */
    F.ready[KEYS_EP_MOUSE_REL] = true;
    tick(3);
    CHECK_EQ(last(KEYS_EP_MOUSE_REL)->b[0], 0x01);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 5);

    /* a long movement that keeps going out is not a stall */
    session();
    F.poll_ms = 8;
    mrel(32767, 0); /* 259 reports, more than 2 s at 8 ms */
    kbd(0, 0x04, 0);
    run(259 * 8 - 16);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 0);
    run(40);
    CHECK_EQ(count(KEYS_EP_MOUSE_REL), 259);
    CHECK_EQ(count(KEYS_EP_KEYBOARD), 1);
}

static void test_flags(void)
{
    g_test = "flags and fields";
    setup();
    F.kbd_boot = true;
    F.wake_allowed = true;
    F.leds = 0x1F;
    F.frame_age = 19;
    CHECK_EQ(ping(), KEYS_OK);
    CHECK_EQ(flags(), KEYS_F_CONFIGURED | KEYS_F_WAKE_ALLOWED | KEYS_F_KBD_BOOT | KEYS_F_FRESH);
    CHECK_EQ(R.payload[2], 0x1F);
    CHECK_EQ(R.payload[3], 1);
    CHECK_EQ(R.payload[4], 0);
    CHECK_EQ(R.len, 5);
    F.frame_age = 2549;
    ping();
    CHECK_EQ(R.payload[3], 254);
    F.frame_age = 2550;
    ping();
    CHECK_EQ(R.payload[3], 255);
    F.frame_age = 4000000000u;
    ping();
    CHECK_EQ(R.payload[3], 255);
    F.suspended = true;
    ping();
    CHECK(flags() & KEYS_F_SUSPENDED);
}

int main(void)
{
    test_crc();
    test_rows_codec();
    test_rows_board();
    test_silent_input();
    test_duplicate();
    test_hello();
    test_silence();
    test_blocked();
    test_guarded();
    test_status_cases();
    test_rel_split();
    test_mode_layout();
    test_order();
    test_queue();
    test_flags();

    printf("%d checks, %d failed\n", g_checks, g_fails);
    if (g_fails == 0) {
        printf("PASS\n");
    }
    return g_fails ? 1 : 0;
}
