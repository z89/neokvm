#include "fake_port.h"

#include <string.h>

static fake_t *F(void *ctx) { return (fake_t *)ctx; }

static uint32_t f_now(void *ctx) { return F(ctx)->now; }

static void f_send(void *ctx, const uint8_t *buf, size_t len)
{
    fake_t *f = F(ctx);
    if (f->txn + len <= sizeof f->tx) {
        memcpy(f->tx + f->txn, buf, len);
        f->txn += len;
    }
}

static int ep_index(int ep) { return ep == KEYS_EP_SYSTEM ? KEYS_EP_CONSUMER : ep; }

static bool f_ready(void *ctx, keys_ep_t ep)
{
    fake_t *f = F(ctx);
    return f->ready[ep] && f->now >= f->busy_until[ep_index(ep)];
}

static bool add(fake_t *f, int ep, const uint8_t *b, size_t n)
{
    if (f->refuse || f->nrep >= FAKE_MAX_REPORTS) {
        return false;
    }
    fake_report_t *r = &f->reps[f->nrep++];
    memset(r, 0, sizeof *r);
    r->ep = ep;
    r->t = f->now;
    memcpy(r->b, b, n);
    if (f->poll_ms) {
        f->busy_until[ep_index(ep)] = (f->now / f->poll_ms + 1u) * f->poll_ms;
    }
    return true;
}

static bool f_kbd(void *ctx, uint8_t mods, const uint8_t keys[6])
{
    uint8_t b[7] = {mods, keys[0], keys[1], keys[2], keys[3], keys[4], keys[5]};
    return add(F(ctx), KEYS_EP_KEYBOARD, b, 7);
}

static bool f_rel(void *ctx, uint8_t btn, int8_t dx, int8_t dy, int8_t w, int8_t h)
{
    uint8_t b[5] = {btn, (uint8_t)dx, (uint8_t)dy, (uint8_t)w, (uint8_t)h};
    return add(F(ctx), KEYS_EP_MOUSE_REL, b, 5);
}

static bool f_abs(void *ctx, uint8_t btn, uint16_t x, uint16_t y, int8_t w, int8_t h)
{
    uint8_t b[7] = {btn, (uint8_t)x, (uint8_t)(x >> 8), (uint8_t)y, (uint8_t)(y >> 8),
                    (uint8_t)w, (uint8_t)h};
    return add(F(ctx), KEYS_EP_MOUSE_ABS, b, 7);
}

static bool f_cons(void *ctx, uint16_t u)
{
    uint8_t b[2] = {(uint8_t)u, (uint8_t)(u >> 8)};
    return add(F(ctx), KEYS_EP_CONSUMER, b, 2);
}

static bool f_sys(void *ctx, uint8_t bits) { return add(F(ctx), KEYS_EP_SYSTEM, &bits, 1); }

static bool f_conf(void *ctx) { return F(ctx)->configured; }
static bool f_susp(void *ctx) { return F(ctx)->suspended; }
static bool f_wake_allowed(void *ctx) { return F(ctx)->wake_allowed; }
static bool f_boot(void *ctx) { return F(ctx)->kbd_boot; }
static uint8_t f_leds(void *ctx) { return F(ctx)->leds; }
static uint32_t f_age(void *ctx) { return F(ctx)->frame_age; }

static void f_leave(void *ctx)
{
    fake_t *f = F(ctx);
    f->leaves++;
    f->configured = false;
}

static void f_join(void *ctx) { F(ctx)->joins++; }

static bool f_wake(void *ctx)
{
    F(ctx)->wakes++;
    return F(ctx)->wake_ok;
}

static void f_layout(void *ctx, uint8_t l)
{
    F(ctx)->layout = l;
    F(ctx)->layout_calls++;
}

void fake_init(fake_t *f, keys_port_t *p)
{
    memset(f, 0, sizeof *f);
    memset(p, 0, sizeof *p);
    for (int i = 0; i < 5; i++) {
        f->ready[i] = true;
    }
    f->configured = true;
    f->wake_ok = true;
    f->now = 1000;

    p->ctx = f;
    p->now_ms = f_now;
    p->serial_send = f_send;
    p->ready = f_ready;
    p->keyboard = f_kbd;
    p->mouse_rel = f_rel;
    p->mouse_abs = f_abs;
    p->consumer = f_cons;
    p->system = f_sys;
    p->configured = f_conf;
    p->suspended = f_susp;
    p->wake_allowed = f_wake_allowed;
    p->kbd_boot = f_boot;
    p->leds = f_leds;
    p->frame_age_ms = f_age;
    p->leave_bus = f_leave;
    p->join_bus = f_join;
    p->remote_wake = f_wake;
    p->set_layout = f_layout;
}
