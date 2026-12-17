#include "keys_core.h"

#include <string.h>

#define REL_ACC_LIMIT 262143 /* bound on pending relative movement */

/* ------------------------------------------------------------------ */
/* section 4, blocked input                                            */

static bool has_key(const uint8_t keys[6], uint8_t usage)
{
    for (int i = 0; i < 6; i++) {
        if (keys[i] == usage) {
            return true;
        }
    }
    return false;
}

bool keys_kbd_blocked(uint8_t mods, const uint8_t keys[6])
{
    bool ctrl = (mods & 0x11u) != 0; /* bit 0 or 4 */
    bool alt = (mods & 0x44u) != 0;  /* bit 2 or 6 */

    if (ctrl && alt && (has_key(keys, 0x4C) || has_key(keys, 0x63))) {
        return true;
    }
    if (alt && has_key(keys, 0x46)) {
        return true;
    }
    if (has_key(keys, 0x66)) {
        return true;
    }
    return false;
}

bool keys_consumer_blocked(uint16_t usage)
{
    return usage >= 0x30u && usage <= 0x34u;
}

/* ------------------------------------------------------------------ */
/* helpers                                                             */

static uint32_t now_ms(const keys_core_t *c)
{
    return c->port->now_ms(c->port->ctx);
}

static bool kbd_eq(const keys_kbd_t *a, const keys_kbd_t *b)
{
    return a->mods == b->mods && memcmp(a->keys, b->keys, 6) == 0;
}

static bool kbd_zero(const keys_kbd_t *a)
{
    static const keys_kbd_t z;
    return kbd_eq(a, &z);
}

static int32_t clamp32(int32_t v, int32_t lo, int32_t hi)
{
    return v < lo ? lo : (v > hi ? hi : v);
}

static int8_t step127(int32_t v)
{
    return (int8_t)clamp32(v, -127, 127);
}

static uint16_t rd16(const uint8_t *p)
{
    return (uint16_t)(p[0] | (p[1] << 8));
}

static bool target_configured(const keys_core_t *c)
{
    return !c->bus_off && c->port->configured(c->port->ctx);
}

static bool target_ready(const keys_core_t *c)
{
    return target_configured(c) && !c->port->suspended(c->port->ctx);
}

static bool busy(const keys_core_t *c)
{
    return c->act != 0;
}

static bool act_is_kbd(uint8_t act)
{
    return act == KEYS_ACT_CAD || act == KEYS_ACT_SYSRQ;
}

static bool act_is_sys(uint8_t act)
{
    return act >= KEYS_ACT_SYS_POWER && act <= KEYS_ACT_SYS_WAKE;
}

static void act_end(keys_core_t *c)
{
    c->act = 0;
    c->phase = KEYS_PHASE_IDLE;
    memset(&c->act_kbd, 0, sizeof c->act_kbd);
    c->act_sys = 0;
}

static void q_clear(keys_core_t *c)
{
    c->q_head = 0;
    c->q_len = 0;
}

static void drop_motion(keys_core_t *c)
{
    c->rel_dx = c->rel_dy = c->rel_wheel = c->rel_pan = 0;
    c->abs_wheel = c->abs_pan = 0;
}

/* Releases every key, mouse button, media key and system key, and ends a
 * running guarded action. Release reports go out when the endpoints are
 * ready; nothing else is sent. */
static void release_all(keys_core_t *c)
{
    q_clear(c);
    memset(&c->kbd, 0, sizeof c->kbd);
    c->rel_buttons = 0;
    c->abs_buttons = 0;
    c->consumer = 0;
    drop_motion(c);
    act_end(c);
}

/* The target forgot everything (bus reset, new configuration, bus left). */
static void forget_sent(keys_core_t *c)
{
    memset(&c->kbd_sent, 0, sizeof c->kbd_sent);
    c->rel_buttons_sent = 0;
    c->abs_buttons_sent = 0;
    c->abs_x_sent = c->abs_x;
    c->abs_y_sent = c->abs_y;
    c->consumer_sent = 0;
    c->sys_sent = 0;
}

static void bus_leave(keys_core_t *c, uint32_t now)
{
    release_all(c);
    if (!c->bus_off) {
        c->port->leave_bus(c->port->ctx);
    }
    c->bus_off = true;
    c->bus_off_ms = now;
    forget_sent(c);
}

static keys_kbd_t kbd_effective(const keys_core_t *c)
{
    if (act_is_kbd(c->act)) {
        if (c->phase == KEYS_PHASE_PRESS || c->phase == KEYS_PHASE_HOLD) {
            return c->act_kbd;
        }
        keys_kbd_t z;
        memset(&z, 0, sizeof z);
        return z;
    }
    return c->kbd;
}

static uint8_t sys_effective(const keys_core_t *c)
{
    if (act_is_sys(c->act) &&
        (c->phase == KEYS_PHASE_PRESS || c->phase == KEYS_PHASE_HOLD)) {
        return c->act_sys;
    }
    return 0;
}

uint8_t keys_core_flags(const keys_core_t *c)
{
    const keys_port_t *p = c->port;
    uint8_t f = 0;
    bool conf = target_configured(c);

    if (conf) {
        f |= KEYS_F_CONFIGURED;
        if (p->suspended(p->ctx)) {
            f |= KEYS_F_SUSPENDED;
        }
        if (p->wake_allowed(p->ctx)) {
            f |= KEYS_F_WAKE_ALLOWED;
        }
        if (p->kbd_boot(p->ctx)) {
            f |= KEYS_F_KBD_BOOT;
        }
    }
    if (c->fresh) {
        f |= KEYS_F_FRESH;
    }
    if (c->layout == KEYS_LAYOUT_SIMPLE) {
        f |= KEYS_F_SIMPLE;
    }
    if (c->timed_out) {
        f |= KEYS_F_TIMED_OUT;
    }
    if (busy(c)) {
        f |= KEYS_F_BUSY;
    }
    return f;
}

uint8_t keys_core_layout(const keys_core_t *c)
{
    return c->layout;
}

uint8_t keys_core_queued(const keys_core_t *c)
{
    uint32_t n = (uint32_t)c->q_len + (c->in_flight ? 1u : 0u);
    return (uint8_t)(n > 255u ? 255u : n);
}

/* ------------------------------------------------------------------ */
/* event queue                                                         */

/* What emit() would send. The same tests decide whether an interface
 * holds the queue back. */
static bool want_kbd(const keys_core_t *c)
{
    keys_kbd_t k = kbd_effective(c);
    return !kbd_eq(&k, &c->kbd_sent);
}

static bool want_rel(const keys_core_t *c)
{
    return c->rel_buttons != c->rel_buttons_sent || c->rel_dx || c->rel_dy ||
           c->rel_wheel || c->rel_pan;
}

/* No absolute report goes out before a position is known in this mode,
 * so a button or wheel never lands at 0,0. A release always goes out. */
static bool want_abs(const keys_core_t *c)
{
    return (c->abs_known || c->abs_buttons_sent != 0) &&
           (c->abs_buttons != c->abs_buttons_sent || c->abs_x != c->abs_x_sent ||
            c->abs_y != c->abs_y_sent || c->abs_wheel || c->abs_pan);
}

static bool want_consumer(const keys_core_t *c)
{
    return c->consumer != c->consumer_sent;
}

static bool want_sys(const keys_core_t *c)
{
    return sys_effective(c) != c->sys_sent;
}

/* Stall rule. raw says the interface has a report the target has not
 * collected (one waiting to be handed over, or one handed over and still
 * in the endpoint). It holds the queue back until nothing was handed over
 * for KEYS_STALL_MS. */
static bool slot_blocks(keys_core_t *c, int slot, bool raw, uint32_t now)
{
    if (!raw) {
        c->wait[slot] = false;
        return false;
    }
    if (!c->wait[slot]) {
        c->wait[slot] = true;
        c->wait_ms[slot] = now;
    }
    return now - c->wait_ms[slot] < KEYS_STALL_MS;
}

/* True while any interface holds the queue back. Call only when the
 * target is ready. Every slot is visited so the stall timers stay right. */
static bool blocking(keys_core_t *c, uint32_t now)
{
    const keys_port_t *p = c->port;
    void *x = p->ctx;
    bool full = c->layout == KEYS_LAYOUT_FULL;
    bool b = false;

    b |= slot_blocks(c, KEYS_SLOT_KBD,
                     want_kbd(c) || !p->ready(x, KEYS_EP_KEYBOARD), now);
    b |= slot_blocks(c, KEYS_SLOT_REL,
                     want_rel(c) || !p->ready(x, KEYS_EP_MOUSE_REL), now);
    b |= slot_blocks(c, KEYS_SLOT_ABS,
                     full && (want_abs(c) || !p->ready(x, KEYS_EP_MOUSE_ABS)), now);
    b |= slot_blocks(c, KEYS_SLOT_EXTRAS,
                     full && (want_consumer(c) || want_sys(c) ||
                              !p->ready(x, KEYS_EP_CONSUMER)),
                     now);
    return b;
}

static keys_ev_t *q_tail(keys_core_t *c)
{
    if (c->q_len == 0) {
        return NULL;
    }
    return &c->q[(c->q_head + c->q_len - 1u) % KEYS_QUEUE_LEN];
}

/* Puts a checked input request in the queue. Movement merges with the
 * newest waiting event of its own kind. False when there is no room. */
static bool q_push(keys_core_t *c, const keys_frame_t *f)
{
    const uint8_t *p = f->payload;
    keys_ev_t *t = q_tail(c);

    if (t != NULL && t->type == f->type) {
        switch (f->type) {
        case KEYS_T_MOUSE_ABS:
            t->u.abs.x = rd16(p);
            t->u.abs.y = rd16(p + 2);
            return true;
        case KEYS_T_MOUSE_REL:
            t->u.mv.a = clamp32(t->u.mv.a + (int16_t)rd16(p), -REL_ACC_LIMIT, REL_ACC_LIMIT);
            t->u.mv.b = clamp32(t->u.mv.b + (int16_t)rd16(p + 2), -REL_ACC_LIMIT, REL_ACC_LIMIT);
            return true;
        case KEYS_T_WHEEL:
            t->u.mv.a = clamp32(t->u.mv.a + (int8_t)p[0], -REL_ACC_LIMIT, REL_ACC_LIMIT);
            t->u.mv.b = clamp32(t->u.mv.b + (int8_t)p[1], -REL_ACC_LIMIT, REL_ACC_LIMIT);
            return true;
        default:
            break;
        }
    }
    if (c->q_len >= KEYS_QUEUE_LEN) {
        return false;
    }
    keys_ev_t *e = &c->q[(c->q_head + c->q_len) % KEYS_QUEUE_LEN];
    memset(e, 0, sizeof *e);
    e->type = f->type;
    switch (f->type) {
    case KEYS_T_KEYBOARD:
        e->u.kbd.mods = p[0];
        memcpy(e->u.kbd.keys, p + 1, 6);
        break;
    case KEYS_T_MOUSE_BUTTONS:
        e->u.buttons = p[0];
        break;
    case KEYS_T_MOUSE_ABS:
        e->u.abs.x = rd16(p);
        e->u.abs.y = rd16(p + 2);
        break;
    case KEYS_T_MOUSE_REL:
        e->u.mv.a = (int16_t)rd16(p);
        e->u.mv.b = (int16_t)rd16(p + 2);
        break;
    case KEYS_T_WHEEL:
        e->u.mv.a = (int8_t)p[0];
        e->u.mv.b = (int8_t)p[1];
        break;
    default: /* KEYS_T_CONSUMER */
        e->u.consumer = rd16(p);
        break;
    }
    c->q_len++;
    return true;
}

/* Moves one event into the requested state. The mouse mode cannot change
 * while events wait, so the mode here is the mode the event was checked
 * against. */
static void ev_apply(keys_core_t *c, const keys_ev_t *e)
{
    bool abs = c->mode == KEYS_MODE_ABS;

    switch (e->type) {
    case KEYS_T_KEYBOARD:
        c->kbd = e->u.kbd;
        break;
    case KEYS_T_MOUSE_BUTTONS:
        if (e->u.buttons == 0) {
            c->rel_buttons = 0;
            c->abs_buttons = 0;
        } else if (abs) {
            c->abs_buttons = e->u.buttons;
        } else {
            c->rel_buttons = e->u.buttons;
        }
        break;
    case KEYS_T_MOUSE_ABS:
        c->abs_x = e->u.abs.x;
        c->abs_y = e->u.abs.y;
        c->abs_known = true;
        break;
    case KEYS_T_MOUSE_REL:
        c->rel_dx = clamp32(c->rel_dx + e->u.mv.a, -REL_ACC_LIMIT, REL_ACC_LIMIT);
        c->rel_dy = clamp32(c->rel_dy + e->u.mv.b, -REL_ACC_LIMIT, REL_ACC_LIMIT);
        break;
    case KEYS_T_WHEEL:
        if (abs) {
            c->abs_wheel = clamp32(c->abs_wheel + e->u.mv.a, -REL_ACC_LIMIT, REL_ACC_LIMIT);
            c->abs_pan = clamp32(c->abs_pan + e->u.mv.b, -REL_ACC_LIMIT, REL_ACC_LIMIT);
        } else {
            c->rel_wheel = clamp32(c->rel_wheel + e->u.mv.a, -REL_ACC_LIMIT, REL_ACC_LIMIT);
            c->rel_pan = clamp32(c->rel_pan + e->u.mv.b, -REL_ACC_LIMIT, REL_ACC_LIMIT);
        }
        break;
    default: /* KEYS_T_CONSUMER */
        c->consumer = e->u.consumer;
        break;
    }
}

/* Applies waiting events, oldest first, while nothing holds the queue
 * back. An event that changes nothing lets the next one follow at once.
 * A target that is not ready gets nothing: the queue is emptied. */
static void queue_step(keys_core_t *c, uint32_t now)
{
    if (!target_ready(c)) {
        q_clear(c);
        memset(c->wait, 0, sizeof c->wait);
        c->in_flight = false;
        return;
    }
    bool blk = blocking(c, now);
    while (!blk && !busy(c) && c->q_len > 0) {
        keys_ev_t e = c->q[c->q_head];
        c->q_head = (uint16_t)((c->q_head + 1u) % KEYS_QUEUE_LEN);
        c->q_len--;
        ev_apply(c, &e);
        blk = blocking(c, now);
    }
    c->in_flight = blk;
}

/* ------------------------------------------------------------------ */
/* init and USB events                                                 */

void keys_core_init(keys_core_t *c, const keys_port_t *port)
{
    memset(c, 0, sizeof *c);
    c->port = port;
    keys_rx_init(&c->rx);
    c->fresh = true;
    c->layout = KEYS_LAYOUT_FULL;
    c->mode = KEYS_MODE_REL;
    uint32_t now = now_ms(c);
    c->last_valid_ms = now;
    c->silence_armed = true;
    c->k4_ref_ms = now;
    port->set_layout(port->ctx, c->layout);
}

void keys_core_bus_reset(keys_core_t *c)
{
    release_all(c);
    forget_sent(c);
    c->k4_ref_ms = now_ms(c);
}

void keys_core_configured(keys_core_t *c)
{
    release_all(c);
    forget_sent(c);
    c->k4_ref_ms = now_ms(c);
}

void keys_core_unconfigured(keys_core_t *c)
{
    release_all(c);
    forget_sent(c);
}

/* ------------------------------------------------------------------ */
/* requests                                                            */

static size_t input_len(uint8_t type)
{
    switch (type) {
    case KEYS_T_KEYBOARD: return 7;
    case KEYS_T_MOUSE_BUTTONS: return 1;
    case KEYS_T_MOUSE_ABS: return 4;
    case KEYS_T_MOUSE_REL: return 4;
    case KEYS_T_WHEEL: return 2;
    case KEYS_T_CONSUMER: return 2;
    case KEYS_T_MOUSE_MODE: return 1;
    default: return 0;
    }
}

static bool is_release_request(const keys_frame_t *f)
{
    if (f->len != input_len(f->type)) {
        return false;
    }
    switch (f->type) {
    case KEYS_T_KEYBOARD:
    case KEYS_T_MOUSE_BUTTONS:
    case KEYS_T_CONSUMER:
        for (uint8_t i = 0; i < f->len; i++) {
            if (f->payload[i] != 0) {
                return false;
            }
        }
        return true;
    default:
        return false;
    }
}

static bool input_values_ok(const keys_frame_t *f)
{
    const uint8_t *p = f->payload;

    switch (f->type) {
    case KEYS_T_KEYBOARD:
        for (int i = 1; i < 7; i++) {
            if ((p[i] >= 0x01 && p[i] <= 0x03) || p[i] >= 0xE0) {
                return false;
            }
        }
        return true;
    case KEYS_T_MOUSE_BUTTONS:
        return (p[0] & 0xE0u) == 0;
    case KEYS_T_MOUSE_ABS:
        return rd16(p) <= 32767u && rd16(p + 2) <= 32767u;
    case KEYS_T_MOUSE_MODE:
        return p[0] == KEYS_MODE_REL || p[0] == KEYS_MODE_ABS;
    default:
        return true;
    }
}

static uint8_t do_input(keys_core_t *c, const keys_frame_t *f)
{
    const uint8_t *p = f->payload;
    bool simple = c->layout == KEYS_LAYOUT_SIMPLE;

    /* section 3, order of checks */

    /* 1: wrong payload length or a value outside its range */
    if (f->len != input_len(f->type) || !input_values_ok(f)) {
        return KEYS_BAD_ARG;
    }
    /* 2: a release request skips checks 3 to 7 */
    if (is_release_request(f)) {
        if (!busy(c) && target_ready(c)) {
            /* it takes its place behind the events before it */
            return q_push(c, f) ? KEYS_OK : KEYS_BUSY;
        }
        /* The queue is empty here. Applied at once. A running guarded
         * action keeps its own keys and releases them itself at the end
         * of its hold. */
        switch (f->type) {
        case KEYS_T_KEYBOARD:
            memset(&c->kbd, 0, sizeof c->kbd);
            break;
        case KEYS_T_MOUSE_BUTTONS:
            c->rel_buttons = 0;
            c->abs_buttons = 0;
            break;
        default:
            c->consumer = 0;
            break;
        }
        return KEYS_OK;
    }
    /* 3: blocked by section 4 */
    if (f->type == KEYS_T_KEYBOARD && keys_kbd_blocked(p[0], p + 1)) {
        return KEYS_BLOCKED;
    }
    if (f->type == KEYS_T_CONSUMER && keys_consumer_blocked(rd16(p))) {
        return KEYS_BLOCKED;
    }
    /* 4: a guarded action is running */
    if (busy(c)) {
        return KEYS_BUSY;
    }
    /* 5: not available in the simple layout */
    if (simple && (f->type == KEYS_T_MOUSE_ABS || f->type == KEYS_T_CONSUMER ||
                   (f->type == KEYS_T_MOUSE_MODE && p[0] == KEYS_MODE_ABS))) {
        return KEYS_UNSUPPORTED;
    }
    /* 6: mode mismatch. MOUSE_MODE never waits in the queue, so the mode
     * now is the mode this event will be applied in. */
    if ((f->type == KEYS_T_MOUSE_ABS && c->mode != KEYS_MODE_ABS) ||
        (f->type == KEYS_T_MOUSE_REL && c->mode != KEYS_MODE_REL)) {
        return KEYS_BAD_ARG;
    }
    /* 7: target not configured or bus suspended */
    if (!target_ready(c)) {
        return KEYS_NOT_READY;
    }
    /* 8: MOUSE_MODE waits for the events before it, the rest need room */
    if (f->type == KEYS_T_MOUSE_MODE) {
        if (keys_core_queued(c) != 0) {
            return KEYS_BUSY;
        }
        c->rel_buttons = 0;
        c->abs_buttons = 0;
        if (p[0] == KEYS_MODE_ABS && c->mode != KEYS_MODE_ABS) {
            c->abs_known = false;
        }
        c->mode = p[0];
        return KEYS_OK;
    }
    return q_push(c, f) ? KEYS_OK : KEYS_BUSY;
}

static uint8_t do_guarded(keys_core_t *c, const keys_frame_t *f, uint32_t now)
{
    /* order: BAD_ARG, BUSY, UNSUPPORTED, NOT_READY */
    if (f->len != 3) {
        return KEYS_BAD_ARG;
    }
    uint8_t action = f->payload[0];
    uint8_t arg = f->payload[1];
    uint8_t inv = f->payload[2];

    if (inv != (uint8_t)(action ^ 0xFFu)) {
        return KEYS_BAD_ARG;
    }
    if (action < KEYS_ACT_CAD || action > KEYS_ACT_SYSRQ) {
        return KEYS_BAD_ARG;
    }
    if (action == KEYS_ACT_SYSRQ ? (arg < 0x04 || arg > 0x27) : (arg != 0)) {
        return KEYS_BAD_ARG;
    }
    /* a guarded action keeps its place behind the events before it */
    if (busy(c) || keys_core_queued(c) != 0) {
        return KEYS_BUSY;
    }
    if (act_is_sys(action) && c->layout == KEYS_LAYOUT_SIMPLE) {
        return KEYS_UNSUPPORTED;
    }

    if (action == KEYS_ACT_WAKE) {
        const keys_port_t *p = c->port;
        if (!target_configured(c) || !p->suspended(p->ctx) ||
            !p->wake_allowed(p->ctx)) {
            return KEYS_NOT_READY;
        }
        if (!p->remote_wake(p->ctx)) {
            return KEYS_NOT_READY;
        }
        c->act = action;
        c->act_start_ms = now;
        c->act_press_ms = now;
        c->phase = KEYS_PHASE_HOLD;
        return KEYS_OK;
    }

    if (!target_ready(c)) {
        return KEYS_NOT_READY;
    }

    c->act = action;
    c->act_start_ms = now;
    memset(&c->act_kbd, 0, sizeof c->act_kbd);
    c->act_sys = 0;
    switch (action) {
    case KEYS_ACT_CAD:
        memset(&c->kbd, 0, sizeof c->kbd);
        c->act_kbd.mods = 0x05; /* left Control, left Alt */
        c->act_kbd.keys[0] = 0x4C;
        c->phase = KEYS_PHASE_RELEASE;
        break;
    case KEYS_ACT_SYSRQ:
        memset(&c->kbd, 0, sizeof c->kbd);
        c->act_kbd.mods = 0x04; /* left Alt */
        c->act_kbd.keys[0] = 0x46;
        c->act_kbd.keys[1] = arg;
        c->phase = KEYS_PHASE_RELEASE;
        break;
    case KEYS_ACT_SYS_POWER:
        c->act_sys = KEYS_SYS_POWER;
        c->phase = KEYS_PHASE_PRESS;
        break;
    case KEYS_ACT_SYS_SLEEP:
        c->act_sys = KEYS_SYS_SLEEP;
        c->phase = KEYS_PHASE_PRESS;
        break;
    default:
        c->act_sys = KEYS_SYS_WAKE;
        c->phase = KEYS_PHASE_PRESS;
        break;
    }
    return KEYS_OK;
}

static uint8_t do_request(keys_core_t *c, const keys_frame_t *f, uint32_t now)
{
    switch (f->type) {
    case KEYS_T_PING:
        return f->len == 0 ? KEYS_OK : KEYS_BAD_ARG;

    case KEYS_T_KEYBOARD:
    case KEYS_T_MOUSE_BUTTONS:
    case KEYS_T_MOUSE_ABS:
    case KEYS_T_MOUSE_REL:
    case KEYS_T_WHEEL:
    case KEYS_T_CONSUMER:
    case KEYS_T_MOUSE_MODE:
        return do_input(c, f);

    case KEYS_T_GUARDED:
        return do_guarded(c, f, now);

    case KEYS_T_USB_LAYOUT:
        if (f->len != 1 || f->payload[0] > KEYS_LAYOUT_SIMPLE) {
            return KEYS_BAD_ARG;
        }
        if (busy(c)) {
            return KEYS_BUSY;
        }
        if (f->payload[0] != c->layout) {
            c->layout = f->payload[0];
            c->mode = KEYS_MODE_REL;
            c->abs_known = false;
            bus_leave(c, now);
            c->port->set_layout(c->port->ctx, c->layout);
        }
        return KEYS_OK;

    case KEYS_T_USB_RECONNECT:
        if (f->len != 0) {
            return KEYS_BAD_ARG;
        }
        if (busy(c)) {
            return KEYS_BUSY;
        }
        bus_leave(c, now);
        return KEYS_OK;

    case KEYS_T_UPDATE_MODE:
    default:
        if (busy(c)) {
            return KEYS_BUSY;
        }
        return KEYS_UNSUPPORTED;
    }
}

static uint8_t do_hello(keys_core_t *c, const keys_frame_t *f)
{
    if (f->len != 0) {
        return KEYS_BAD_ARG;
    }
    release_all(c);
    c->rel_buttons = 0;
    c->abs_buttons = 0;
    c->mode = KEYS_MODE_REL;
    c->abs_known = false;
    c->fresh = false;
    c->timed_out = false;
    return KEYS_OK;
}

static bool known_type(uint8_t t)
{
    switch (t) {
    case KEYS_T_PING:
    case KEYS_T_HELLO:
    case KEYS_T_KEYBOARD:
    case KEYS_T_MOUSE_BUTTONS:
    case KEYS_T_MOUSE_ABS:
    case KEYS_T_MOUSE_REL:
    case KEYS_T_WHEEL:
    case KEYS_T_CONSUMER:
    case KEYS_T_MOUSE_MODE:
    case KEYS_T_GUARDED:
    case KEYS_T_USB_LAYOUT:
    case KEYS_T_USB_RECONNECT:
    case KEYS_T_UPDATE_MODE:
        return true;
    default:
        return false;
    }
}

static void reply(keys_core_t *c, uint8_t seq, uint8_t status, bool hello)
{
    const keys_port_t *p = c->port;
    uint8_t pl[8];
    size_t n = 5;
    uint32_t age = p->frame_age_ms(p->ctx) / 10u;

    pl[0] = status;
    pl[1] = keys_core_flags(c);
    pl[2] = p->leds(p->ctx);
    pl[3] = (uint8_t)(age > 255u ? 255u : age);
    pl[4] = keys_core_queued(c);
    if (hello) {
        pl[5] = KEYS_PROTOCOL_VERSION;
        pl[6] = KEYS_FW_MAJOR;
        pl[7] = KEYS_FW_MINOR;
        n = 8;
    }
    c->last_reply_len = keys_frame_build(KEYS_T_REPLY, seq, pl, n, c->last_reply);
    c->last_seq = seq;
    c->have_last = true;
    p->serial_send(p->ctx, c->last_reply, c->last_reply_len);
}

static void on_frame(keys_core_t *c, const keys_frame_t *f)
{
    if (!known_type(f->type)) {
        return;
    }
    uint32_t now = now_ms(c);
    c->last_valid_ms = now;
    c->silence_armed = true;

    /* The queue is brought up to date before the request is judged and
     * again before the reply is built, so `queued` and the checks that
     * depend on it describe this moment. */
    queue_step(c, now);
    if (f->type == KEYS_T_HELLO) {
        uint8_t st = do_hello(c, f);
        queue_step(c, now);
        reply(c, f->seq, st, true);
        return;
    }
    if (c->have_last && f->seq == c->last_seq) {
        c->port->serial_send(c->port->ctx, c->last_reply, c->last_reply_len);
        return;
    }
    uint8_t st = do_request(c, f, now);
    queue_step(c, now);
    reply(c, f->seq, st, false);
}

void keys_core_rx_byte(keys_core_t *c, uint8_t byte)
{
    keys_frame_t f;
    if (keys_rx_feed(&c->rx, byte, &f)) {
        on_frame(c, &f);
    }
}

/* ------------------------------------------------------------------ */
/* poll                                                                */

static void action_step(keys_core_t *c, uint32_t now)
{
    switch (c->phase) {
    case KEYS_PHASE_RELEASE:
        if (kbd_zero(&c->kbd_sent)) {
            c->phase = KEYS_PHASE_PRESS;
        } else if (now - c->act_start_ms >= KEYS_HOLD_MS) {
            act_end(c); /* the release could not go out: give up */
        }
        break;
    case KEYS_PHASE_PRESS:
        if (now - c->act_start_ms >= KEYS_HOLD_MS) {
            act_end(c); /* the press could not go out: give up */
        }
        break;
    case KEYS_PHASE_HOLD:
        if (now - c->act_press_ms >= KEYS_HOLD_MS) {
            act_end(c);
        }
        break;
    default:
        break;
    }
}

static void emit(keys_core_t *c, uint32_t now)
{
    const keys_port_t *p = c->port;
    void *x = p->ctx;
    bool full = c->layout == KEYS_LAYOUT_FULL;

    if (!target_ready(c)) {
        return;
    }

    /* A hand-over restarts the stall timer of its interface. */

    if (want_kbd(c) && p->ready(x, KEYS_EP_KEYBOARD)) {
        keys_kbd_t k = kbd_effective(c);
        if (p->keyboard(x, k.mods, k.keys)) {
            c->kbd_sent = k;
            c->wait_ms[KEYS_SLOT_KBD] = now;
            if (c->phase == KEYS_PHASE_PRESS && act_is_kbd(c->act) &&
                kbd_eq(&k, &c->act_kbd)) {
                c->phase = KEYS_PHASE_HOLD;
                c->act_press_ms = now;
            }
        }
    }

    if (want_rel(c) && p->ready(x, KEYS_EP_MOUSE_REL)) {
        int8_t dx = step127(c->rel_dx), dy = step127(c->rel_dy);
        int8_t w = step127(c->rel_wheel), h = step127(c->rel_pan);
        if (p->mouse_rel(x, c->rel_buttons, dx, dy, w, h)) {
            c->rel_buttons_sent = c->rel_buttons;
            c->rel_dx -= dx;
            c->rel_dy -= dy;
            c->rel_wheel -= w;
            c->rel_pan -= h;
            c->wait_ms[KEYS_SLOT_REL] = now;
        }
    }

    if (!full) {
        return;
    }

    if (want_abs(c) && p->ready(x, KEYS_EP_MOUSE_ABS)) {
        int8_t w = step127(c->abs_wheel), h = step127(c->abs_pan);
        if (p->mouse_abs(x, c->abs_buttons, c->abs_x, c->abs_y, w, h)) {
            c->abs_buttons_sent = c->abs_buttons;
            c->abs_x_sent = c->abs_x;
            c->abs_y_sent = c->abs_y;
            c->abs_wheel -= w;
            c->abs_pan -= h;
            c->wait_ms[KEYS_SLOT_ABS] = now;
        }
    }

    /* consumer and system share the extras endpoint; ready() is asked again
     * before each one */
    if (want_consumer(c) && p->ready(x, KEYS_EP_CONSUMER) &&
        p->consumer(x, c->consumer)) {
        c->consumer_sent = c->consumer;
        c->wait_ms[KEYS_SLOT_EXTRAS] = now;
    }

    uint8_t s = sys_effective(c);
    if (s != c->sys_sent && p->ready(x, KEYS_EP_SYSTEM) && p->system(x, s)) {
        c->sys_sent = s;
        c->wait_ms[KEYS_SLOT_EXTRAS] = now;
        if (c->phase == KEYS_PHASE_PRESS && act_is_sys(c->act) && s == c->act_sys) {
            c->phase = KEYS_PHASE_HOLD;
            c->act_press_ms = now;
        }
    }
}

void keys_core_poll(keys_core_t *c)
{
    uint32_t now = now_ms(c);

    /* silence rule G-2 */
    if (c->silence_armed && now - c->last_valid_ms >= KEYS_SILENCE_MS) {
        c->silence_armed = false;
        c->timed_out = true;
        release_all(c);
    }

    /* end of a bus leave */
    if (c->bus_off && now - c->bus_off_ms >= KEYS_BUS_OFF_MS) {
        c->bus_off = false;
        c->port->join_bus(c->port->ctx);
        c->k4_ref_ms = now;
    }

    /* rule K-4 */
    if (!c->bus_off) {
        if (c->port->configured(c->port->ctx)) {
            c->k4_ref_ms = now;
        } else if (now - c->k4_ref_ms >= KEYS_K4_MS) {
            bus_leave(c, now);
        }
    }

    action_step(c, now);
    queue_step(c, now);
    emit(c, now);
    /* what was just handed over is in flight until the target collects it */
    if (target_ready(c)) {
        c->in_flight = blocking(c, now);
    }
}
