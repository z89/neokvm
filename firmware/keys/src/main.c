/* Keys board firmware: the Pico port of keys_core.
 * UART0 on GP0 (transmit) and GP1 (receive), 115200 8N1, to the KVM side.
 * TinyUSB HID device to the target. No stdio on USB or UART.
 */
#include <string.h>

#include "hardware/gpio.h"
#include "hardware/irq.h"
#include "hardware/structs/usb.h"
#include "hardware/uart.h"
#include "hardware/watchdog.h"
#include "pico/stdlib.h"
#include "tusb.h"
#include "device/dcd.h" /* DCD_EVENT_BUS_RESET for the event hook */

#include "keys_core.h"
#include "usb_descriptors.h"

#define LINK_UART uart0
#define LINK_UART_IRQ UART0_IRQ
#define LINK_TX_PIN 0
#define LINK_RX_PIN 1
#define LINK_BAUD 115200

#define WATCHDOG_MS 1000

/* ------------------------------------------------------------------ */
/* serial carrier                                                      */

#define RX_RING 1024u /* about 89 ms of input at 115200 baud */
#define TX_RING 512u

static volatile uint8_t rx_buf[RX_RING];
static volatile uint32_t rx_head; /* written by the interrupt */
static volatile uint32_t rx_tail; /* written by the main loop */

static uint8_t tx_buf[TX_RING];
static uint32_t tx_head, tx_tail;

static void link_rx_irq(void)
{
    while (uart_is_readable(LINK_UART)) {
        uint8_t b = (uint8_t)(uart_get_hw(LINK_UART)->dr & 0xFFu);
        uint32_t h = rx_head;
        if (h - rx_tail < RX_RING) {
            rx_buf[h % RX_RING] = b;
            rx_head = h + 1;
        }
        /* a full ring drops the byte; the frame then fails its crc */
    }
}

static void link_init(void)
{
    uart_init(LINK_UART, LINK_BAUD);
    uart_set_format(LINK_UART, 8, 1, UART_PARITY_NONE);
    uart_set_hw_flow(LINK_UART, false, false);
    uart_set_fifo_enabled(LINK_UART, true);
    gpio_set_function(LINK_TX_PIN, GPIO_FUNC_UART);
    gpio_set_function(LINK_RX_PIN, GPIO_FUNC_UART);
    gpio_pull_up(LINK_RX_PIN); /* idle high while the KVM side is off */

    irq_set_exclusive_handler(LINK_UART_IRQ, link_rx_irq);
    irq_set_enabled(LINK_UART_IRQ, true);
    uart_set_irqs_enabled(LINK_UART, true, false);
}

static void link_tx_pump(void)
{
    while (tx_tail != tx_head && uart_is_writable(LINK_UART)) {
        uart_get_hw(LINK_UART)->dr = tx_buf[tx_tail % TX_RING];
        tx_tail++;
    }
}

/* ------------------------------------------------------------------ */
/* USB state seen by the port                                          */

static keys_core_t g_core;

static bool g_on_bus = true;
static bool g_mounted;
static bool g_wake_allowed;
static uint8_t g_leds;
static volatile uint32_t g_bus_resets;
static uint32_t g_bus_resets_seen;

static uint16_t g_sof_last;
static uint32_t g_sof_change_ms;

/* last report per interface, for GET_REPORT and the keyboard idle rate */
static uint8_t g_rep_kbd[8];
static uint8_t g_rep_rel[5];
static uint8_t g_rep_abs[7];
static uint8_t g_rep_consumer[2];
static uint8_t g_rep_system[1];
static uint8_t g_kbd_idle;      /* SET_IDLE rate in 4 ms units, 0 = only on change */
static bool g_kbd_sent;         /* a keyboard report went out since configuration */
static uint32_t g_kbd_sent_ms;

static uint32_t now_ms(void)
{
    return to_ms_since_boot(get_absolute_time());
}

static void forget_reports(void)
{
    memset(g_rep_kbd, 0, sizeof g_rep_kbd);
    memset(g_rep_rel, 0, sizeof g_rep_rel);
    memset(g_rep_abs, 0, sizeof g_rep_abs);
    memset(g_rep_consumer, 0, sizeof g_rep_consumer);
    memset(g_rep_system, 0, sizeof g_rep_system);
    g_kbd_idle = 0;
    g_kbd_sent = false;
}

/* Handles a bus reset seen by the interrupt. Runs at the top of every loop
 * and before a mount, so a reset is never handled after the configuration
 * that followed it. */
static void sync_bus_reset(void)
{
    uint32_t n = g_bus_resets;
    if (n != g_bus_resets_seen) {
        g_bus_resets_seen = n;
        g_mounted = false;
        g_wake_allowed = false;
        forget_reports();
        keys_core_bus_reset(&g_core);
    }
}

/* ------------------------------------------------------------------ */
/* port interface                                                      */

static uint32_t p_now(void *ctx)
{
    (void)ctx;
    return now_ms();
}

static void p_serial_send(void *ctx, const uint8_t *buf, size_t len)
{
    (void)ctx;
    for (size_t i = 0; i < len; i++) {
        if (tx_head - tx_tail >= TX_RING) {
            break; /* cannot happen with one reply per request */
        }
        tx_buf[tx_head % TX_RING] = buf[i];
        tx_head++;
    }
    link_tx_pump();
}

static uint8_t ep_instance(keys_ep_t ep)
{
    switch (ep) {
    case KEYS_EP_KEYBOARD: return ITF_KEYBOARD;
    case KEYS_EP_MOUSE_REL: return ITF_MOUSE_REL;
    case KEYS_EP_MOUSE_ABS: return ITF_MOUSE_ABS;
    default: return ITF_EXTRAS;
    }
}

static bool p_ready(void *ctx, keys_ep_t ep)
{
    (void)ctx;
    if (!g_on_bus || !g_mounted) {
        return false;
    }
    uint8_t inst = ep_instance(ep);
    if (keys_core_layout(&g_core) == KEYS_LAYOUT_SIMPLE && inst > ITF_MOUSE_REL) {
        return false;
    }
    return tud_hid_n_ready(inst);
}

static bool p_keyboard(void *ctx, uint8_t mods, const uint8_t keys[6])
{
    (void)ctx;
    uint8_t r[8] = {mods, 0, keys[0], keys[1], keys[2], keys[3], keys[4], keys[5]};
    if (!tud_hid_n_report(ITF_KEYBOARD, 0, r, sizeof r)) {
        return false;
    }
    memcpy(g_rep_kbd, r, sizeof r);
    g_kbd_sent = true;
    g_kbd_sent_ms = now_ms();
    return true;
}

static bool p_mouse_rel(void *ctx, uint8_t buttons, int8_t dx, int8_t dy, int8_t wheel,
                        int8_t pan)
{
    (void)ctx;
    uint8_t r[5] = {buttons, (uint8_t)dx, (uint8_t)dy, (uint8_t)wheel, (uint8_t)pan};
    /* in boot protocol the target expects the 3 byte boot mouse report */
    uint16_t len = tud_hid_n_get_protocol(ITF_MOUSE_REL) == HID_PROTOCOL_BOOT ? 3 : 5;
    if (!tud_hid_n_report(ITF_MOUSE_REL, 0, r, len)) {
        return false;
    }
    memcpy(g_rep_rel, r, sizeof r);
    return true;
}

static bool p_mouse_abs(void *ctx, uint8_t buttons, uint16_t x, uint16_t y, int8_t wheel,
                        int8_t pan)
{
    (void)ctx;
    uint8_t r[7] = {buttons, (uint8_t)x, (uint8_t)(x >> 8), (uint8_t)y, (uint8_t)(y >> 8),
                    (uint8_t)wheel, (uint8_t)pan};
    if (!tud_hid_n_report(ITF_MOUSE_ABS, 0, r, sizeof r)) {
        return false;
    }
    memcpy(g_rep_abs, r, sizeof r);
    return true;
}

static bool p_consumer(void *ctx, uint16_t usage)
{
    (void)ctx;
    uint8_t r[2] = {(uint8_t)usage, (uint8_t)(usage >> 8)};
    if (!tud_hid_n_report(ITF_EXTRAS, REPORT_ID_CONSUMER, r, sizeof r)) {
        return false;
    }
    memcpy(g_rep_consumer, r, sizeof r);
    return true;
}

static bool p_system(void *ctx, uint8_t bits)
{
    (void)ctx;
    uint8_t r[1] = {(uint8_t)(bits & 0x07u)};
    if (!tud_hid_n_report(ITF_EXTRAS, REPORT_ID_SYSTEM, r, sizeof r)) {
        return false;
    }
    g_rep_system[0] = r[0];
    return true;
}

static bool p_configured(void *ctx)
{
    (void)ctx;
    return g_on_bus && g_mounted && tud_mounted();
}

static bool p_suspended(void *ctx)
{
    (void)ctx;
    return tud_suspended();
}

static bool p_wake_allowed(void *ctx)
{
    (void)ctx;
    return g_wake_allowed;
}

static bool p_kbd_boot(void *ctx)
{
    (void)ctx;
    return g_mounted && tud_hid_n_get_protocol(ITF_KEYBOARD) == HID_PROTOCOL_BOOT;
}

static uint8_t p_leds(void *ctx)
{
    (void)ctx;
    return g_leds;
}

static uint32_t p_frame_age(void *ctx)
{
    (void)ctx;
    return now_ms() - g_sof_change_ms;
}

static void p_leave_bus(void *ctx)
{
    (void)ctx;
    tud_disconnect();
    g_on_bus = false;
    g_mounted = false;
    g_wake_allowed = false;
    forget_reports();
}

static void p_join_bus(void *ctx)
{
    (void)ctx;
    g_on_bus = true;
    tud_connect();
}

static bool p_remote_wake(void *ctx)
{
    (void)ctx;
    return tud_remote_wakeup();
}

static void p_set_layout(void *ctx, uint8_t layout)
{
    (void)ctx;
    usb_set_layout(layout);
}

static const keys_port_t g_port = {
    .ctx = NULL,
    .now_ms = p_now,
    .serial_send = p_serial_send,
    .ready = p_ready,
    .keyboard = p_keyboard,
    .mouse_rel = p_mouse_rel,
    .mouse_abs = p_mouse_abs,
    .consumer = p_consumer,
    .system = p_system,
    .configured = p_configured,
    .suspended = p_suspended,
    .wake_allowed = p_wake_allowed,
    .kbd_boot = p_kbd_boot,
    .leds = p_leds,
    .frame_age_ms = p_frame_age,
    .leave_bus = p_leave_bus,
    .join_bus = p_join_bus,
    .remote_wake = p_remote_wake,
    .set_layout = p_set_layout,
};

/* ------------------------------------------------------------------ */
/* TinyUSB callbacks                                                   */

void tud_event_hook_cb(uint8_t rhport, uint32_t eventid, bool in_isr)
{
    (void)rhport;
    (void)in_isr;
    if (eventid == DCD_EVENT_BUS_RESET) {
        g_bus_resets++;
    }
}

void tud_mount_cb(void)
{
    sync_bus_reset();
    g_mounted = true;
    forget_reports();
    keys_core_configured(&g_core);
}

void tud_umount_cb(void)
{
    g_mounted = false;
    g_wake_allowed = false;
    forget_reports();
    keys_core_unconfigured(&g_core);
}

void tud_suspend_cb(bool remote_wakeup_en)
{
    g_wake_allowed = remote_wakeup_en;
}

void tud_resume_cb(void)
{
    g_wake_allowed = false;
}

void tud_hid_set_protocol_cb(uint8_t instance, uint8_t protocol)
{
    /* TinyUSB keeps the protocol per instance; KBD_BOOT reads it back */
    (void)instance;
    (void)protocol;
}

bool tud_hid_set_idle_cb(uint8_t instance, uint8_t idle_rate)
{
    if (instance == ITF_KEYBOARD) {
        g_kbd_idle = idle_rate;
    }
    return true;
}

static uint16_t copy_report(uint8_t *buf, uint16_t reqlen, const uint8_t *src, uint16_t len)
{
    if (len > reqlen) {
        len = reqlen;
    }
    memcpy(buf, src, len);
    return len;
}

uint16_t tud_hid_get_report_cb(uint8_t instance, uint8_t report_id,
                               hid_report_type_t report_type, uint8_t *buffer, uint16_t reqlen)
{
    if (report_type == HID_REPORT_TYPE_OUTPUT && instance == ITF_KEYBOARD) {
        return copy_report(buffer, reqlen, &g_leds, 1);
    }
    if (report_type != HID_REPORT_TYPE_INPUT) {
        return 0;
    }
    switch (instance) {
    case ITF_KEYBOARD:
        return copy_report(buffer, reqlen, g_rep_kbd, sizeof g_rep_kbd);
    case ITF_MOUSE_REL: {
        uint16_t len = tud_hid_n_get_protocol(ITF_MOUSE_REL) == HID_PROTOCOL_BOOT ? 3 : 5;
        return copy_report(buffer, reqlen, g_rep_rel, len);
    }
    case ITF_MOUSE_ABS:
        return copy_report(buffer, reqlen, g_rep_abs, sizeof g_rep_abs);
    case ITF_EXTRAS:
        if (report_id == REPORT_ID_CONSUMER) {
            return copy_report(buffer, reqlen, g_rep_consumer, sizeof g_rep_consumer);
        }
        if (report_id == REPORT_ID_SYSTEM) {
            return copy_report(buffer, reqlen, g_rep_system, sizeof g_rep_system);
        }
        return 0;
    default:
        return 0;
    }
}

void tud_hid_set_report_cb(uint8_t instance, uint8_t report_id, hid_report_type_t report_type,
                           uint8_t const *buffer, uint16_t bufsize)
{
    (void)report_id;
    if (instance != ITF_KEYBOARD || bufsize < 1) {
        return;
    }
    /* SET_REPORT on the control pipe; there is no OUT endpoint */
    if (report_type == HID_REPORT_TYPE_OUTPUT || report_type == HID_REPORT_TYPE_INVALID) {
        g_leds = (uint8_t)(buffer[0] & 0x1Fu);
    }
}

/* ------------------------------------------------------------------ */
/* main loop                                                           */

static void track_sof(void)
{
    uint16_t f = (uint16_t)(usb_hw->sof_rd & USB_SOF_RD_BITS);
    if (f != g_sof_last) {
        g_sof_last = f;
        g_sof_change_ms = now_ms();
    }
}

/* SET_IDLE: repeat the unchanged keyboard report at the idle rate */
static void keyboard_idle(void)
{
    if (!g_kbd_idle || !g_kbd_sent || !p_configured(NULL) || tud_suspended()) {
        return;
    }
    if (now_ms() - g_kbd_sent_ms < (uint32_t)g_kbd_idle * 4u) {
        return;
    }
    if (tud_hid_n_ready(ITF_KEYBOARD) &&
        tud_hid_n_report(ITF_KEYBOARD, 0, g_rep_kbd, sizeof g_rep_kbd)) {
        g_kbd_sent_ms = now_ms();
    }
}

int main(void)
{
    link_init();

    g_sof_last = (uint16_t)(usb_hw->sof_rd & USB_SOF_RD_BITS);
    g_sof_change_ms = now_ms();

    keys_core_init(&g_core, &g_port); /* sets the full layout */

    tusb_rhport_init_t dev_init = {
        .role = TUSB_ROLE_DEVICE,
        .speed = TUSB_SPEED_AUTO,
    };
    tusb_init(0, &dev_init);

    watchdog_enable(WATCHDOG_MS, true);

    for (;;) {
        watchdog_update();
        sync_bus_reset();
        tud_task();
        track_sof();

        while (rx_tail != rx_head) {
            uint8_t b = rx_buf[rx_tail % RX_RING];
            rx_tail++;
            keys_core_rx_byte(&g_core, b);
        }

        keys_core_poll(&g_core);
        keyboard_idle();
        link_tx_pump();
    }
}
