/* USB descriptors for both layouts of section 6. */
#include "usb_descriptors.h"

#include <string.h>

#include "keys_core.h"
#include "tusb.h"

static volatile uint8_t g_layout = KEYS_LAYOUT_FULL;

void usb_set_layout(uint8_t layout)
{
    g_layout = layout;
}

/* ------------------------------------------------------------------ */
/* device                                                              */

static tusb_desc_device_t g_device = {
    .bLength = sizeof(tusb_desc_device_t),
    .bDescriptorType = TUSB_DESC_DEVICE,
    .bcdUSB = 0x0200,
    .bDeviceClass = 0x00,
    .bDeviceSubClass = 0x00,
    .bDeviceProtocol = 0x00,
    .bMaxPacketSize0 = CFG_TUD_ENDPOINT0_SIZE,
    .idVendor = USB_VID,
    .idProduct = USB_PID_FULL,
    .bcdDevice = (KEYS_FW_MAJOR << 8) | KEYS_FW_MINOR,
    .iManufacturer = 0x01,
    .iProduct = 0x02,
    .iSerialNumber = 0x00,
    .bNumConfigurations = 0x01,
};

uint8_t const *tud_descriptor_device_cb(void)
{
    g_device.idProduct = g_layout == KEYS_LAYOUT_SIMPLE ? USB_PID_SIMPLE : USB_PID_FULL;
    return (uint8_t const *)&g_device;
}

/* ------------------------------------------------------------------ */
/* report descriptors                                                  */

/* 8 byte boot keyboard input report, 1 byte lock light output report */
static uint8_t const desc_keyboard[] = {
    TUD_HID_REPORT_DESC_KEYBOARD(),
};

/* buttons (5 bits), x, y, wheel, pan; the first three bytes are the boot
 * mouse format */
static uint8_t const desc_mouse_rel[] = {
    TUD_HID_REPORT_DESC_MOUSE(),
};

/* buttons (5 bits), x u16 0 to 32767, y u16 0 to 32767, wheel, pan */
static uint8_t const desc_mouse_abs[] = {
    TUD_HID_REPORT_DESC_ABSMOUSE(),
};

/* report ID 1: one Consumer usage (u16)
 * report ID 2: System Control power down, sleep, wake up as 3 bits */
static uint8_t const desc_extras[] = {
    TUD_HID_REPORT_DESC_CONSUMER(HID_REPORT_ID(REPORT_ID_CONSUMER)),
    HID_USAGE_PAGE(HID_USAGE_PAGE_DESKTOP),
    HID_USAGE(HID_USAGE_DESKTOP_SYSTEM_CONTROL),
    HID_COLLECTION(HID_COLLECTION_APPLICATION),
        HID_REPORT_ID(REPORT_ID_SYSTEM)
        HID_USAGE(HID_USAGE_DESKTOP_SYSTEM_POWER_DOWN),
        HID_USAGE(HID_USAGE_DESKTOP_SYSTEM_SLEEP),
        HID_USAGE(HID_USAGE_DESKTOP_SYSTEM_WAKE_UP),
        HID_LOGICAL_MIN(0),
        HID_LOGICAL_MAX(1),
        HID_REPORT_SIZE(1),
        HID_REPORT_COUNT(3),
        HID_INPUT(HID_DATA | HID_VARIABLE | HID_ABSOLUTE),
        HID_REPORT_SIZE(5),
        HID_REPORT_COUNT(1),
        HID_INPUT(HID_CONSTANT),
    HID_COLLECTION_END,
};

uint8_t const *tud_hid_descriptor_report_cb(uint8_t instance)
{
    switch (instance) {
    case ITF_KEYBOARD: return desc_keyboard;
    case ITF_MOUSE_REL: return desc_mouse_rel;
    case ITF_MOUSE_ABS: return desc_mouse_abs;
    default: return desc_extras;
    }
}

/* ------------------------------------------------------------------ */
/* configuration                                                       */

#define EP_KEYBOARD 0x81
#define EP_MOUSE_REL 0x82
#define EP_MOUSE_ABS 0x83
#define EP_EXTRAS 0x84
#define EP_SIZE 8

#define CONFIG_ATTR (TUSB_DESC_CONFIG_ATT_SELF_POWERED | TUSB_DESC_CONFIG_ATT_REMOTE_WAKEUP)
#define CONFIG_FULL_LEN (TUD_CONFIG_DESC_LEN + 4 * TUD_HID_DESC_LEN)
#define CONFIG_SIMPLE_LEN (TUD_CONFIG_DESC_LEN + 2 * TUD_HID_DESC_LEN)

/* self powered, draws no power from the target: bMaxPower 0 */
static uint8_t const desc_config_full[] = {
    TUD_CONFIG_DESCRIPTOR(1, 4, 0, CONFIG_FULL_LEN, CONFIG_ATTR, 0),
    TUD_HID_DESCRIPTOR(ITF_KEYBOARD, 0, HID_ITF_PROTOCOL_KEYBOARD, sizeof(desc_keyboard),
                       EP_KEYBOARD, EP_SIZE, 1),
    TUD_HID_DESCRIPTOR(ITF_MOUSE_REL, 0, HID_ITF_PROTOCOL_MOUSE, sizeof(desc_mouse_rel),
                       EP_MOUSE_REL, EP_SIZE, 1),
    TUD_HID_DESCRIPTOR(ITF_MOUSE_ABS, 0, HID_ITF_PROTOCOL_NONE, sizeof(desc_mouse_abs),
                       EP_MOUSE_ABS, EP_SIZE, 1),
    TUD_HID_DESCRIPTOR(ITF_EXTRAS, 0, HID_ITF_PROTOCOL_NONE, sizeof(desc_extras),
                       EP_EXTRAS, EP_SIZE, 10),
};

static uint8_t const desc_config_simple[] = {
    TUD_CONFIG_DESCRIPTOR(1, 2, 0, CONFIG_SIMPLE_LEN, CONFIG_ATTR, 0),
    TUD_HID_DESCRIPTOR(ITF_KEYBOARD, 0, HID_ITF_PROTOCOL_KEYBOARD, sizeof(desc_keyboard),
                       EP_KEYBOARD, EP_SIZE, 1),
    TUD_HID_DESCRIPTOR(ITF_MOUSE_REL, 0, HID_ITF_PROTOCOL_MOUSE, sizeof(desc_mouse_rel),
                       EP_MOUSE_REL, EP_SIZE, 1),
};

_Static_assert(sizeof(desc_config_full) == CONFIG_FULL_LEN, "full config length");
_Static_assert(sizeof(desc_config_simple) == CONFIG_SIMPLE_LEN, "simple config length");

uint8_t const *tud_descriptor_configuration_cb(uint8_t index)
{
    (void)index;
    return g_layout == KEYS_LAYOUT_SIMPLE ? desc_config_simple : desc_config_full;
}

/* ------------------------------------------------------------------ */
/* strings                                                             */

static char const *const g_strings[] = {
    NULL, /* 0: language, handled below */
    "Generic",
    "KVM keyboard and mouse",
};

static uint16_t g_str[32 + 1];

uint16_t const *tud_descriptor_string_cb(uint8_t index, uint16_t langid)
{
    (void)langid;
    size_t n;

    if (index == 0) {
        g_str[1] = 0x0409;
        n = 1;
    } else {
        if (index >= sizeof g_strings / sizeof g_strings[0]) {
            return NULL;
        }
        char const *s = g_strings[index];
        n = strlen(s);
        if (n > 31) {
            n = 31;
        }
        for (size_t i = 0; i < n; i++) {
            g_str[1 + i] = (uint16_t)s[i];
        }
    }
    g_str[0] = (uint16_t)((TUSB_DESC_STRING << 8) | (2 * n + 2));
    return g_str;
}
