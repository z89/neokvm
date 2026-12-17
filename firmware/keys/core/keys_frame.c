#include "keys_frame.h"

#include <string.h>

uint16_t keys_crc16(const uint8_t *data, size_t len)
{
    uint16_t crc = 0xFFFFu;
    for (size_t i = 0; i < len; i++) {
        crc ^= (uint16_t)((uint16_t)data[i] << 8);
        for (int b = 0; b < 8; b++) {
            if (crc & 0x8000u) {
                crc = (uint16_t)((crc << 1) ^ 0x1021u);
            } else {
                crc = (uint16_t)(crc << 1);
            }
        }
    }
    return crc;
}

size_t keys_cobs_encode(const uint8_t *in, size_t len, uint8_t *out)
{
    size_t code_at = 0;
    size_t o = 1;
    uint8_t code = 1;

    for (size_t i = 0; i < len; i++) {
        if (in[i] == 0) {
            out[code_at] = code;
            code_at = o++;
            code = 1;
        } else {
            out[o++] = in[i];
            code++;
            if (code == 0xFF) {
                out[code_at] = code;
                code_at = o++;
                code = 1;
            }
        }
    }
    out[code_at] = code;
    return o;
}

int keys_cobs_decode(const uint8_t *in, size_t len, uint8_t *out, size_t cap)
{
    size_t i = 0;
    size_t o = 0;

    while (i < len) {
        uint8_t code = in[i++];
        if (code == 0) {
            return -1;
        }
        for (uint8_t k = 1; k < code; k++) {
            if (i >= len || in[i] == 0 || o >= cap) {
                return -1;
            }
            out[o++] = in[i++];
        }
        if (code != 0xFF && i < len) {
            if (o >= cap) {
                return -1;
            }
            out[o++] = 0;
        }
    }
    return (int)o;
}

bool keys_frame_parse(const uint8_t *raw, size_t len, keys_frame_t *out)
{
    if (len < KEYS_FRAME_MIN || len > KEYS_FRAME_MAX) {
        return false;
    }
    uint16_t want = (uint16_t)(raw[len - 2] | (raw[len - 1] << 8));
    if (keys_crc16(raw, len - 2) != want) {
        return false;
    }
    out->type = raw[0];
    out->seq = raw[1];
    out->len = (uint8_t)(len - KEYS_FRAME_MIN);
    memset(out->payload, 0, sizeof out->payload);
    memcpy(out->payload, raw + 2, out->len);
    return true;
}

size_t keys_frame_build(uint8_t type, uint8_t seq, const uint8_t *payload,
                        size_t len, uint8_t *out)
{
    uint8_t raw[KEYS_FRAME_MAX];

    if (len > KEYS_PAYLOAD_MAX) {
        return 0;
    }
    raw[0] = type;
    raw[1] = seq;
    if (len) {
        memcpy(raw + 2, payload, len);
    }
    uint16_t crc = keys_crc16(raw, len + 2);
    raw[len + 2] = (uint8_t)(crc & 0xFFu);
    raw[len + 3] = (uint8_t)(crc >> 8);

    size_t n = keys_cobs_encode(raw, len + 4, out);
    out[n++] = 0x00;
    return n;
}

void keys_rx_init(keys_rx_t *rx)
{
    rx->n = 0;
    rx->discarding = false;
}

bool keys_rx_feed(keys_rx_t *rx, uint8_t byte, keys_frame_t *out)
{
    if (byte != 0x00) {
        if (rx->discarding) {
            return false;
        }
        if (rx->n >= KEYS_RX_LIMIT) {
            /* more than 40 bytes without a 0x00: drop them */
            rx->n = 0;
            rx->discarding = true;
            return false;
        }
        rx->buf[rx->n++] = byte;
        return false;
    }

    /* delimiter */
    size_t n = rx->n;
    bool was_discarding = rx->discarding;
    rx->n = 0;
    rx->discarding = false;
    if (was_discarding || n == 0) {
        return false;
    }

    uint8_t raw[KEYS_RX_LIMIT];
    int len = keys_cobs_decode(rx->buf, n, raw, sizeof raw);
    if (len < 0) {
        return false;
    }
    return keys_frame_parse(raw, (size_t)len, out);
}
