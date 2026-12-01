package xml

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrBadGzip is returned by GunzipBody when a body marked as gzip is not
// exactly one intact gzip member. The error text never contains body bytes.
var ErrBadGzip = errors.New("feed payload is not a single valid gzip member")

// gzipReservedFlags are the FLG bits of the gzip header (RFC 1952) that
// are reserved; a member that sets one is refused.
const gzipReservedFlags = 0xE0

// IsGzipEncoding reports whether an AMQP ContentEncoding value marks a
// gzip body: the value "gzip", compared case-insensitively with the
// surrounding white space ignored. Every other value, including the empty
// one and lists such as "gzip, br", means the body is used as it is.
func IsGzipEncoding(contentEncoding string) bool {
	return strings.EqualFold(strings.TrimSpace(contentEncoding), "gzip")
}

// GunzipBody decodes a body that is exactly one gzip member with nothing
// after it. The decoded size is bounded by MaxFeedMessageBytes: at most
// MaxFeedMessageBytes+1 bytes are ever produced, so a highly compressible
// body cannot inflate without a bound.
//
// Returns:
//   - (decoded, nil) on success.
//   - (nil, wrapped ErrPayloadTooLarge) when the body as received is over
//     the cap (it is not decoded at all).
//   - (prefix, wrapped ErrPayloadTooLarge) when the decoded size is over
//     the cap; prefix holds the first MaxFeedMessageBytes+1 decoded bytes.
//   - (nil, wrapped ErrBadGzip) for a damaged, cut short or reserved-flag
//     header, a CRC or length mismatch, a second member or trailing bytes.
func GunzipBody(body []byte) ([]byte, error) { return gunzipBody(body, nil) }

// gunzipBody is GunzipBody; observe, when not nil, wraps the reader of the
// inflated bytes right at the gzip reader, so that a test can count how much
// was inflated (it must never exceed MaxFeedMessageBytes+1).
func gunzipBody(body []byte, observe func(io.Reader) io.Reader) ([]byte, error) {
	limit := MaxFeedMessageBytes
	if len(body) > limit {
		return nil, fmt.Errorf("xml: %w (%d bytes received)", ErrPayloadTooLarge, len(body))
	}
	// The reserved flag bits are looked at only in something that starts like
	// a gzip member (magic and method); anything else, a body that is not
	// gzip at all included, is a header failure, reported by gzip.NewReader.
	if len(body) > 3 && body[0] == 0x1f && body[1] == 0x8b && body[2] == 8 && body[3]&gzipReservedFlags != 0 {
		return nil, fmt.Errorf("xml: %w: reserved header flags", ErrBadGzip)
	}

	src := bytes.NewReader(body)
	zr, err := gzip.NewReader(src)
	if err != nil {
		return nil, fmt.Errorf("xml: %w: header", ErrBadGzip)
	}
	// One member only: with multistream off the reader stops after the
	// first trailer, so what is left in src is checked below instead of
	// being decoded as further members.
	zr.Multistream(false)
	var inflated io.Reader = zr
	if observe != nil {
		inflated = observe(zr)
	}
	decoded, err := io.ReadAll(io.LimitReader(inflated, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("xml: %w: stream", ErrBadGzip)
	}
	if len(decoded) > limit {
		return decoded, fmt.Errorf("xml: %w (decoded size over %d bytes)", ErrPayloadTooLarge, limit)
	}
	if src.Len() != 0 {
		return nil, fmt.Errorf("xml: %w: bytes after the member", ErrBadGzip)
	}
	return decoded, nil
}
