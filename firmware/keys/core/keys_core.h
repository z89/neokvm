/* Board state machine of the keys board serial protocol, version 2.
 * Portable C11. No SDK or TinyUSB includes. All hardware goes through
 * keys_port_t, so the native tests can drive it with a fake port.
 */
#ifndef KEYS_CORE_H
#define KEYS_CORE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "keys_frame.h"

#define KEYS_PROTOCOL_VERSION 2u
#define KEYS_FW_MAJOR 0u
#define KEYS_FW_MINOR 2u

/* request types */
enum {
    KEYS_T_PING = 0x01,
    KEYS_T_HELLO = 0x02,
    KEYS_T_KEYBOARD = 0x10,
    KEYS_T_MOUSE_BUTTONS = 0x11,
    KEYS_T_MOUSE_ABS = 0x12,
    KEYS_T_MOUSE_REL = 0x13,
    KEYS_T_WHEEL = 0x14,
    KEYS_T_CONSUMER = 0x15,
    KEYS_T_MOUSE_MODE = 0x16,
    KEYS_T_GUARDED = 0x20,
    KEYS_T_USB_LAYOUT = 0x30,
    KEYS_T_USB_RECONNECT = 0x31,
    KEYS_T_UPDATE_MODE = 0x3F,
    KEYS_T_REPLY = 0x80,
};

/* reply status */
enum {
    KEYS_OK = 0,
    KEYS_BLOCKED = 1,
    KEYS_BAD_ARG = 2,
    KEYS_UNSUPPORTED = 3,
    KEYS_NOT_READY = 4,
    KEYS_BUSY = 5,
};

/* reply flags */
enum {
    KEYS_F_CONFIGURED = 1u << 0,
    KEYS_F_SUSPENDED = 1u << 1,
    KEYS_F_WAKE_ALLOWED = 1u << 2,
    KEYS_F_KBD_BOOT = 1u << 3,
    KEYS_F_FRESH = 1u << 4,
    KEYS_F_SIMPLE = 1u << 5,
    KEYS_F_TIMED_OUT = 1u << 6,
    KEYS_F_BUSY = 1u << 7,
};

enum { KEYS_LAYOUT_FULL = 0, KEYS_LAYOUT_SIMPLE = 1 };
enum { KEYS_MODE_REL = 0, KEYS_MODE_ABS = 1 };

/* guarded actions */
enum {
    KEYS_ACT_CAD = 1,
    KEYS_ACT_WAKE = 2,
    KEYS_ACT_SYS_POWER = 3,
    KEYS_ACT_SYS_SLEEP = 4,
    KEYS_ACT_SYS_WAKE = 5,
    KEYS_ACT_SYSRQ = 6,
};

/* system control report bits (report ID 2) */
enum {
    KEYS_SYS_POWER = 1u << 0, /* usage 0x81 */
    KEYS_SYS_SLEEP = 1u << 1, /* usage 0x82 */
    KEYS_SYS_WAKE = 1u << 2,  /* usage 0x83 */
};

/* target endpoints */
typedef enum {
    KEYS_EP_KEYBOARD = 0,
    KEYS_EP_MOUSE_REL = 1,
    KEYS_EP_MOUSE_ABS = 2,
    KEYS_EP_CONSUMER = 3, /* extras interface, report ID 1 */
    KEYS_EP_SYSTEM = 4,   /* extras interface, report ID 2 */
} keys_ep_t;

#define KEYS_SILENCE_MS 500u
#define KEYS_HOLD_MS 100u
#define KEYS_BUS_OFF_MS 1000u
#define KEYS_K4_MS 5000u
#define KEYS_QUEUE_LEN 64u /* places in the event queue */
#define KEYS_STALL_MS 250u /* an interface not collected for this long stops holding the queue */

/* Port interface. Every member must be set.
 * The report sinks return true when the report was handed to the endpoint.
 * The core calls a sink only when ready() said true for that endpoint and
 * the target is configured and not suspended. */
typedef struct {
    void *ctx;
    uint32_t (*now_ms)(void *ctx);
    void (*serial_send)(void *ctx, const uint8_t *buf, size_t len);

    bool (*ready)(void *ctx, keys_ep_t ep);
    bool (*keyboard)(void *ctx, uint8_t mods, const uint8_t keys[6]);
    bool (*mouse_rel)(void *ctx, uint8_t buttons, int8_t dx, int8_t dy,
                      int8_t wheel, int8_t pan);
    bool (*mouse_abs)(void *ctx, uint8_t buttons, uint16_t x, uint16_t y,
                      int8_t wheel, int8_t pan);
    bool (*consumer)(void *ctx, uint16_t usage);
    bool (*system)(void *ctx, uint8_t bits);

    bool (*configured)(void *ctx);
    bool (*suspended)(void *ctx);
    bool (*wake_allowed)(void *ctx);
    bool (*kbd_boot)(void *ctx);
    uint8_t (*leds)(void *ctx);
    uint32_t (*frame_age_ms)(void *ctx); /* since the USB frame counter changed */

    void (*leave_bus)(void *ctx);
    void (*join_bus)(void *ctx);
    bool (*remote_wake)(void *ctx);
    void (*set_layout)(void *ctx, uint8_t layout);
} keys_port_t;

typedef struct {
    uint8_t mods;
    uint8_t keys[6];
} keys_kbd_t;

/* One accepted input event waiting in the queue. */
typedef struct {
    uint8_t type; /* KEYS_T_KEYBOARD, _MOUSE_BUTTONS, _MOUSE_ABS, _MOUSE_REL, _WHEEL, _CONSUMER */
    union {
        keys_kbd_t kbd;
        uint8_t buttons;
        struct {
            uint16_t x, y;
        } abs;
        struct {
            int32_t a, b; /* MOUSE_REL: dx, dy. WHEEL: vertical, horizontal */
        } mv;
        uint16_t consumer;
    } u;
} keys_ev_t;

/* interface slots for the stall rule */
enum { KEYS_SLOT_KBD = 0, KEYS_SLOT_REL, KEYS_SLOT_ABS, KEYS_SLOT_EXTRAS, KEYS_SLOT_COUNT };

typedef enum {
    KEYS_PHASE_IDLE = 0,
    KEYS_PHASE_RELEASE, /* waiting for the all-released keyboard to go out */
    KEYS_PHASE_PRESS,   /* waiting for the press report to go out */
    KEYS_PHASE_HOLD,    /* pressed, release at t_press + 100 ms */
} keys_phase_t;

typedef struct {
    const keys_port_t *port;
    keys_rx_t rx;

    /* session */
    bool fresh;
    bool timed_out;
    bool silence_armed;
    uint32_t last_valid_ms;
    bool have_last;
    uint8_t last_seq;
    uint8_t last_reply[KEYS_WIRE_MAX];
    size_t last_reply_len;

    /* layout and bus */
    uint8_t layout;
    uint8_t mode;
    bool bus_off;
    uint32_t bus_off_ms;
    uint32_t k4_ref_ms;

    /* event queue, section 3. Events wait here in arrival order. The
     * oldest is applied to the requested state below only when the target
     * has collected every report of the events before it. */
    keys_ev_t q[KEYS_QUEUE_LEN];
    uint16_t q_head, q_len;
    bool in_flight;                    /* a report of an applied event is not collected yet */
    bool wait[KEYS_SLOT_COUNT];        /* the interface has an uncollected report */
    uint32_t wait_ms[KEYS_SLOT_COUNT]; /* since when, or the last hand-over */

    /* requested state: what the applied events ask for */
    keys_kbd_t kbd;
    uint8_t rel_buttons;
    int32_t rel_dx, rel_dy, rel_wheel, rel_pan;
    uint8_t abs_buttons;
    uint16_t abs_x, abs_y;
    bool abs_known;      /* a position was set since abs mode began */
    int32_t abs_wheel, abs_pan;
    uint16_t consumer;

    /* last state handed to each endpoint */
    keys_kbd_t kbd_sent;
    uint8_t rel_buttons_sent;
    uint8_t abs_buttons_sent;
    uint16_t abs_x_sent, abs_y_sent;
    uint16_t consumer_sent;
    uint8_t sys_sent;

    /* guarded action */
    uint8_t act;
    keys_phase_t phase;
    uint32_t act_start_ms;
    uint32_t act_press_ms;
    keys_kbd_t act_kbd;
    uint8_t act_sys;
} keys_core_t;

void keys_core_init(keys_core_t *c, const keys_port_t *port);

/* One byte from the serial carrier. A finished request is handled and
 * answered before this returns. */
void keys_core_rx_byte(keys_core_t *c, uint8_t byte);

/* Timers and report output. Call at least once per millisecond. */
void keys_core_poll(keys_core_t *c);

/* USB events from the port. */
void keys_core_bus_reset(keys_core_t *c);
void keys_core_configured(keys_core_t *c);
void keys_core_unconfigured(keys_core_t *c);

uint8_t keys_core_layout(const keys_core_t *c);
uint8_t keys_core_flags(const keys_core_t *c);

/* The `queued` field of the reply: waiting events, plus 1 while a report of
 * an applied event is not collected, held at 255. */
uint8_t keys_core_queued(const keys_core_t *c);

/* Blocked input checks, section 4. */
bool keys_kbd_blocked(uint8_t mods, const uint8_t keys[6]);
bool keys_consumer_blocked(uint16_t usage);

#endif
