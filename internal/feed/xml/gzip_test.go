package xml

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func gz(t testing.TB, payload []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// rawMember builds one gzip member by hand so that header fields and flag
// bits can be chosen freely.
func rawMember(t testing.TB, flg byte, extra []byte, name, comment string, hcrc bool, payload []byte) []byte {
	t.Helper()
	h := []byte{0x1f, 0x8b, 8, flg, 0, 0, 0, 0, 0, 255}
	if flg&4 != 0 {
		h = binary.LittleEndian.AppendUint16(h, uint16(len(extra)))
		h = append(h, extra...)
	}
	if flg&8 != 0 {
		h = append(append(h, name...), 0)
	}
	if flg&16 != 0 {
		h = append(append(h, comment...), 0)
	}
	if hcrc {
		h = binary.LittleEndian.AppendUint16(h, uint16(crc32.ChecksumIEEE(h)))
	}
	var b bytes.Buffer
	b.Write(h)
	fw, err := flate.NewWriter(&b, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(payload)
	_ = fw.Close()
	b.Write(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(payload)))
	b.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(payload))))
	return b.Bytes()
}

func mustBad(t *testing.T, name string, body []byte) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := GunzipBody(body); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrBadGzip) {
			t.Errorf("%s: err = %v, want ErrBadGzip", name, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: GunzipBody did not return within 5s", name)
	}
}

func TestIsGzipEncoding(t *testing.T) {
	for _, s := range []string{"gzip", "GZIP", "Gzip", " gzip ", "\tgzip\r\n"} {
		if !IsGzipEncoding(s) {
			t.Errorf("IsGzipEncoding(%q) = false", s)
		}
	}
	for _, s := range []string{"", "deflate", "br", "identity", "gzip, br", "x-gzip", "gzip2", "g zip"} {
		if IsGzipEncoding(s) {
			t.Errorf("IsGzipEncoding(%q) = true", s)
		}
	}
}

func TestGunzipBody_Valid(t *testing.T) {
	want := []byte(`<alive timestamp="1" product="1" subscribed="1"/>`)
	got, err := GunzipBody(gz(t, want))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// Every proper prefix of a member is refused, the empty body and cuts
// inside the 8-byte trailer included: compress/gzip reports them itself.
func TestGunzipBody_EveryCutIsRefused(t *testing.T) {
	body := gz(t, bytes.Repeat([]byte("<odds_change a=\"1\"/>"), 20))
	for n := range len(body) {
		mustBad(t, "cut", body[:n])
	}
	if _, err := GunzipBody(body); err != nil {
		t.Fatalf("whole body: %v", err)
	}
}

func TestGunzipBody_EveryCutIsRefused_RawHeaderFields(t *testing.T) {
	body := rawMember(t, 4|8|16|2, []byte("xx"), "n", "c", true, []byte("<a/>"))
	for n := range len(body) {
		mustBad(t, "cut", body[:n])
	}
	if got, err := GunzipBody(body); err != nil || string(got) != "<a/>" {
		t.Fatalf("whole body: %q %v", got, err)
	}
}

func TestGunzipBody_WrongCRCAndLength(t *testing.T) {
	body := gz(t, []byte("<alive/>"))
	for i := len(body) - 8; i < len(body); i++ {
		bad := bytes.Clone(body)
		bad[i] ^= 0x01
		mustBad(t, "trailer byte", bad)
	}
}

func TestGunzipBody_SecondMemberAndTrailingBytes(t *testing.T) {
	one := gz(t, []byte("<alive/>"))
	empty := gz(t, nil)
	cases := map[string][]byte{
		"second member":            append(bytes.Clone(one), gz(t, []byte("<alive/>"))...),
		"empty second member":      append(bytes.Clone(one), empty...),
		"empty first, data second": append(bytes.Clone(empty), one...),
	}
	for _, n := range []int{1, 2, 3, 9, 10, 18, 19, 20, 100} {
		cases["trailing "+string(rune('a'+n%26))+"-"+itoa(n)] = append(bytes.Clone(one), bytes.Repeat([]byte{0}, n)...)
	}
	cases["trailing header start"] = append(bytes.Clone(one), 0x1f, 0x8b)
	cases["trailing text"] = append(bytes.Clone(one), "\n"...)
	for name, b := range cases {
		mustBad(t, name, b)
	}
}

func itoa(n int) string {
	b := []byte{}
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// Many thousands of empty members: refused at once, without a hang or a
// deep recursion (the reason the rule exists).
func TestGunzipBody_ManyEmptyMembers(t *testing.T) {
	empty := gz(t, nil)
	body := bytes.Repeat(empty, 100_000)
	mustBad(t, "100000 empty members", body)
}

func TestGunzipBody_HeaderFields(t *testing.T) {
	payload := []byte("<alive/>")
	for _, c := range []struct {
		name string
		flg  byte
		hcrc bool
	}{
		{"extra", 4, false}, {"name", 8, false}, {"comment", 16, false},
		{"header crc", 2, true}, {"all", 4 | 8 | 16 | 2, true}, {"text flag", 1, false},
	} {
		body := rawMember(t, c.flg, []byte("extra"), "file.xml", "a comment", c.hcrc, payload)
		got, err := GunzipBody(body)
		if err != nil || !bytes.Equal(got, payload) {
			t.Errorf("%s: %q %v", c.name, got, err)
		}
	}
	// A wrong header CRC is refused by compress/gzip itself.
	bad := rawMember(t, 2, nil, "", "", true, payload)
	bad[10] ^= 0xff
	mustBad(t, "wrong header crc", bad)
}

// compress/gzip ignores the reserved FLG bits; GunzipBody refuses them, as
// the Java and .NET decoders do.
func TestGunzipBody_ReservedFlagBits(t *testing.T) {
	for _, bit := range []byte{0x20, 0x40, 0x80, 0xE0} {
		body := rawMember(t, bit, nil, "", "", false, []byte("<alive/>"))
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("premise: compress/gzip refuses bit %#x: %v", bit, err)
		}
		if _, err := io.ReadAll(zr); err != nil {
			t.Fatalf("premise: compress/gzip refuses bit %#x on read: %v", bit, err)
		}
		mustBad(t, "reserved bit", body)
	}
}

func TestGunzipBody_NotGzipAtAll(t *testing.T) {
	for _, b := range [][]byte{nil, {}, []byte("<alive/>"), {0x1f}, {0x1f, 0x8b}, {0x1f, 0x8b, 9, 0, 0, 0, 0, 0, 0, 0}} {
		mustBad(t, "not gzip", b)
	}
}

func TestGunzipBody_Cap(t *testing.T) {
	if MaxFeedMessageBytes != 8<<20 {
		t.Fatalf("MaxFeedMessageBytes = %d, want 8 MiB", MaxFeedMessageBytes)
	}
	at := bytes.Repeat([]byte{'a'}, 8<<20)
	got, err := GunzipBody(gz(t, at))
	if err != nil || len(got) != 8<<20 {
		t.Fatalf("exactly at the cap: len %d, %v", len(got), err)
	}
	over := bytes.Repeat([]byte{'a'}, 8<<20+1)
	got, err = GunzipBody(gz(t, over))
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("one over the cap: %v", err)
	}
	if len(got) != 8<<20+1 {
		t.Fatalf("one over the cap: prefix len %d, want %d", len(got), 8<<20+1)
	}
}

// storedMemberOfSize builds one gzip member of exactly size bytes as
// received, from stored (uncompressed) blocks, and returns it with the
// payload it holds.
func storedMemberOfSize(t *testing.T, size int) ([]byte, []byte) {
	t.Helper()
	// Header and trailer take 18 bytes and each stored block of up to
	// 65535 bytes takes 5 more, so the payload is a little shorter than the
	// member; try the few lengths around that estimate.
	est := size - 18 - 5*(size/65535+1)
	for n := est - 8; n <= est+8; n++ {
		payload := bytes.Repeat([]byte{'a'}, n)
		var b bytes.Buffer
		w, err := gzip.NewWriterLevel(&b, gzip.NoCompression)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(payload)
		_ = w.Close()
		if b.Len() == size {
			return b.Bytes(), payload
		}
	}
	t.Fatalf("no stored member of %d bytes found", size)
	return nil, nil
}

// A body of exactly the limit as received is decoded; one byte more is
// refused without decoding. Pins the received-size check at "over", not
// "at or over".
func TestGunzipBody_ReceivedExactlyAtLimitDecodes(t *testing.T) {
	member, payload := storedMemberOfSize(t, MaxFeedMessageBytes)
	if len(member) != MaxFeedMessageBytes {
		t.Fatalf("premise: member is %d bytes", len(member))
	}
	got, err := GunzipBody(member)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("received exactly at the limit: len %d, %v", len(got), err)
	}
	got, err = GunzipBody(append(bytes.Clone(member), 0))
	if !errors.Is(err, ErrPayloadTooLarge) || got != nil {
		t.Fatalf("received one byte over the limit: len %d, %v", len(got), err)
	}
}

// Inflation STOPS at the limit: a body of zeros many times the limit whose
// trailer is corrupt is refused for its size, with the bounded prefix. A
// decoder that read on to the trailer would report the damaged stream.
func TestGunzipBody_InflationStopsAtCap(t *testing.T) {
	huge := gz(t, make([]byte, 64<<20))
	if len(huge) > 8<<20 {
		t.Fatalf("premise: compressed body is %d bytes", len(huge))
	}
	if _, err := GunzipBody(bytes.Clone(huge)); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("premise: intact body: %v", err)
	}
	for _, i := range []int{len(huge) - 8, len(huge) - 4} { // CRC, length
		bad := bytes.Clone(huge)
		bad[i] ^= 0xff
		got, err := GunzipBody(bad)
		if !errors.Is(err, ErrPayloadTooLarge) || errors.Is(err, ErrBadGzip) {
			t.Fatalf("corrupt trailer byte %d: err = %v, want ErrPayloadTooLarge", i, err)
		}
		if len(got) != 8<<20+1 {
			t.Fatalf("decoded %d bytes, want exactly cap+1 = %d", len(got), 8<<20+1)
		}
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// Exactly MaxFeedMessageBytes+1 bytes are inflated, not one more, however
// large the body decodes to (counted between the gzip reader and the bound).
func TestGunzipBody_InflatesNoMoreThanLimitPlusOne(t *testing.T) {
	for name, body := range map[string][]byte{
		"zeros 64 MiB":    gz(t, make([]byte, 64<<20)),
		"over by one":     gz(t, make([]byte, 8<<20+1)),
		"corrupt trailer": func() []byte { b := gz(t, make([]byte, 64<<20)); b[len(b)-8] ^= 1; return b }(),
	} {
		var cr *countingReader
		_, err := gunzipBody(body, func(r io.Reader) io.Reader { cr = &countingReader{r: r}; return cr })
		if !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("%s: %v", name, err)
		}
		if cr.n != 8<<20+1 {
			t.Errorf("%s: %d bytes inflated, want exactly %d", name, cr.n, 8<<20+1)
		}
	}
	// At the limit the whole body is inflated and no more.
	var cr *countingReader
	if _, err := gunzipBody(gz(t, make([]byte, 8<<20)), func(r io.Reader) io.Reader { cr = &countingReader{r: r}; return cr }); err != nil || cr.n != 8<<20 {
		t.Errorf("at the limit: %d bytes, %v", cr.n, err)
	}
}

// The standard library's gzip reader reads a header name or comment into a
// 512-byte buffer, so one that does not end within it is refused; the feed's
// writer sets neither. Pinned so that a change of the library shows up.
func TestGunzipBody_LongHeaderNameOrCommentIsRefused(t *testing.T) {
	payload := []byte("<alive/>")
	for _, c := range []struct {
		name string
		flg  byte
	}{{"comment", 16}, {"name", 8}} {
		short := rawMember(t, c.flg, nil, "n", "c", false, payload)
		if got, err := GunzipBody(short); err != nil || !bytes.Equal(got, payload) {
			t.Errorf("short %s: %q %v", c.name, got, err)
		}
		long := strings.Repeat("x", 600)
		body := rawMember(t, c.flg, nil, long, long, false, payload)
		mustBad(t, "600-byte "+c.name, body)
	}
}

func TestGunzipBody_ReceivedBodyOverCapNotDecoded(t *testing.T) {
	// 8 MiB + 1 bytes that start like a gzip member (a valid header): refused
	// on size, and not one byte of it is inflated.
	body := make([]byte, 8<<20+1)
	copy(body, gz(t, []byte("<alive/>")))
	var cr *countingReader
	got, err := gunzipBody(body, func(r io.Reader) io.Reader { cr = &countingReader{r: r}; return cr })
	if !errors.Is(err, ErrPayloadTooLarge) || got != nil {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
	if cr != nil && cr.n != 0 {
		t.Fatalf("%d bytes inflated of a body over the limit as received", cr.n)
	}
}

// Something that is not a gzip member at all is a header failure, not a
// reserved-flag one, even when byte 3 happens to have the reserved bits set.
func TestGunzipBody_ReservedFlagsOnlyInAGzipMember(t *testing.T) {
	reason := func(body []byte) string {
		_, err := GunzipBody(body)
		if !errors.Is(err, ErrBadGzip) {
			t.Fatalf("err = %v", err)
		}
		return err.Error()
	}
	for name, body := range map[string][]byte{
		"plain XML":        []byte("<alive timestamp=\"1\"/>"), // byte 3 is 'i' (0x69)
		"wrong magic":      {0x1f, 0x8c, 8, 0xE0, 0, 0, 0, 0, 0, 0},
		"wrong method":     {0x1f, 0x8b, 9, 0xE0, 0, 0, 0, 0, 0, 0},
		"first byte wrong": {0x1e, 0x8b, 8, 0xE0, 0, 0, 0, 0, 0, 0},
	} {
		if got := reason(body); !strings.HasSuffix(got, ": header") {
			t.Errorf("%s: reason %q, want the header failure", name, got)
		}
	}
	member := rawMember(t, 0x20, nil, "", "", false, []byte("<alive/>"))
	if got := reason(member); !strings.HasSuffix(got, "reserved header flags") {
		t.Errorf("a member with a reserved bit: reason %q", got)
	}
}

func TestGunzipBody_ErrorsHoldNoBodyBytes(t *testing.T) {
	secret := "SECRETSECRETSECRET"
	body := gz(t, []byte(secret))
	body[len(body)-6] ^= 1
	_, err := GunzipBody(body)
	if err == nil || bytes.Contains([]byte(err.Error()), []byte(secret)) {
		t.Fatalf("err = %v", err)
	}
}

// Seeded: single-member bodies decode like gzip.NewReader + io.ReadAll.
func TestGunzipBody_MatchesStdlib(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 11))
	for i := range 400 {
		payload := make([]byte, rnd.IntN(40_000))
		switch rnd.IntN(3) {
		case 0:
			for j := range payload {
				payload[j] = byte(rnd.IntN(256))
			}
		case 1:
			for j := range payload {
				payload[j] = "<>/ =\"abc123"[rnd.IntN(12)]
			}
		}
		var body []byte
		if rnd.IntN(2) == 0 {
			body = gz(t, payload)
		} else {
			flg := byte(rnd.IntN(32)) & 0x1f
			body = rawMember(t, flg, []byte("ex"), "nm", "cm", flg&2 != 0, payload)
		}
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		want, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		got, err := GunzipBody(body)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("case %d: err %v, equal %v", i, err, bytes.Equal(got, want))
		}
	}
}
