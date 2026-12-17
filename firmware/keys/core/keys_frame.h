/* Frame layer of the keys board serial protocol, version 1.
 * Portable C11. No SDK or TinyUSB includes.
 * CRC-16/CCITT-FALSE, COBS with a 0x00 delimiter, frame parse and build.
 */
#ifndef KEYS_FRAME_H
#define KEYS_FRAME_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define KEYS_PAYLOAD_MAX 28u
#define KEYS_FRAME_MIN 4u                     /* type, seq, crc */
#define KEYS_FRAME_MAX 32u                    /* before encoding */
#define KEYS_RX_LIMIT 40u                     /* collected bytes without a 0x00 */
#define KEYS_WIRE_MAX (KEYS_FRAME_MAX + 2u)   /* code overhead plus delimiter */

typedef struct {
    uint8_t type;
    uint8_t seq;
    uint8_t len;                       /* payload length */
    uint8_t payload[KEYS_PAYLOAD_MAX];
} keys_frame_t;

typedef struct {
    uint8_t buf[KEYS_RX_LIMIT];
    size_t n;
    bool discarding;                   /* overlong input, wait for 0x00 */
} keys_rx_t;

uint16_t keys_crc16(const uint8_t *data, size_t len);

/* Encodes len bytes. Writes no delimiter. Returns the encoded length. */
size_t keys_cobs_encode(const uint8_t *in, size_t len, uint8_t *out);

/* Decodes one encoded frame (without its delimiter).
 * Returns the decoded length, or -1 for a bad code or output overflow. */
int keys_cobs_decode(const uint8_t *in, size_t len, uint8_t *out, size_t cap);

/* Checks length and crc of a decoded frame and splits it. */
bool keys_frame_parse(const uint8_t *raw, size_t len, keys_frame_t *out);

/* Builds type, seq, payload, crc, encodes it and appends 0x00.
 * out must hold KEYS_WIRE_MAX bytes. Returns the wire length, 0 if the
 * payload is too long. */
size_t keys_frame_build(uint8_t type, uint8_t seq, const uint8_t *payload,
                        size_t len, uint8_t *out);

void keys_rx_init(keys_rx_t *rx);

/* Feeds one received byte. Returns true when the byte completed a frame that
 * passed COBS, length and crc checks; the frame is then in *out. */
bool keys_rx_feed(keys_rx_t *rx, uint8_t byte, keys_frame_t *out);

#endif
