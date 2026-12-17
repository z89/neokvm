#ifndef USB_DESCRIPTORS_H
#define USB_DESCRIPTORS_H

#include <stdint.h>

/* HID instance numbers follow the interface numbers */
enum {
    ITF_KEYBOARD = 0,
    ITF_MOUSE_REL = 1,
    ITF_MOUSE_ABS = 2,
    ITF_EXTRAS = 3,
};

enum {
    REPORT_ID_CONSUMER = 1,
    REPORT_ID_SYSTEM = 2,
};

#define USB_VID 0x1209
#define USB_PID_FULL 0x0001
#define USB_PID_SIMPLE 0x0002

/* 0 full, 1 simple. Read by the descriptor callbacks; change it only while
 * the board is off the bus. */
void usb_set_layout(uint8_t layout);

#endif
