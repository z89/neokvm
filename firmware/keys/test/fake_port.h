/* Fake port for the native tests. */
#ifndef FAKE_PORT_H
#define FAKE_PORT_H

#include "keys_core.h"

#define FAKE_MAX_REPORTS 512

typedef struct {
    int ep;           /* keys_ep_t */
    uint8_t b[8];     /* kbd: mods, keys[6]; rel: btn, dx, dy, w, h; abs: btn, xl, xh, yl, yh, w, h */
    uint32_t t;
} fake_report_t;

typedef struct {
    uint32_t now;

    uint8_t tx[8192];
    size_t txn;

    bool ready[5];
    uint32_t poll_ms;       /* 0: a report is collected at once. Else the target
                             * collects on each multiple of poll_ms, and the
                             * endpoint is not ready until then */
    uint32_t busy_until[5]; /* per endpoint; consumer and system share one */
    bool refuse;      /* sinks return false */
    bool configured, suspended, wake_allowed, kbd_boot;
    uint8_t leds;
    uint32_t frame_age;

    int leaves, joins, wakes;
    bool wake_ok;
    uint8_t layout;
    int layout_calls;

    fake_report_t reps[FAKE_MAX_REPORTS];
    int nrep;
} fake_t;

void fake_init(fake_t *f, keys_port_t *port);

#endif
