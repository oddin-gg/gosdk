package feed

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	amqp "github.com/rabbitmq/amqp091-go"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/utils"
	"github.com/oddin-gg/gosdk/types"
)

const (
	gzipTestRoute = "hi.pre.-.odds_change.1.od:match.198314.1"
	// A system route: unparsable envelopes on it need no entity lookup, so
	// the zero-value factory of these tests can build them.
	gzipBadRoute = "-.-.-.alive.-.-.-.-"
)

func gzipBytes(t testing.TB, payload []byte) []byte {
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

func gzipDelivery(route, encoding string, body []byte) amqp.Delivery {
	return amqp.Delivery{
		RoutingKey:      route,
		ContentEncoding: encoding,
		Body:            body,
		Timestamp:       time.Unix(1_700_000_000, 0).UTC(),
	}
}

func process(t *testing.T, c *ChannelConsumer, d amqp.Delivery) *types.QueueMessage {
	t.Helper()
	qm := c.processDelivery(t.Context(), d)
	if qm == nil {
		t.Fatal("processDelivery returned nil")
	}
	return qm
}

func wantParsed(t *testing.T, qm *types.QueueMessage, raw []byte) {
	t.Helper()
	if qm.UnparsableMessage != nil || qm.FeedMessage == nil || qm.RawFeedMessage == nil {
		t.Fatalf("want a parsed message, got %+v", qm)
	}
	if got := qm.FeedMessage.RawMessage; !bytes.Equal(got, raw) {
		t.Fatalf("FeedMessage raw = %.60q, want the decoded body", got)
	}
	if got := qm.RawFeedMessage.RawMessage; !bytes.Equal(got, raw) {
		t.Fatalf("RawFeedMessage raw = %.60q, want the decoded body", got)
	}
}

func wantUnparsable(t *testing.T, qm *types.QueueMessage, raw []byte) {
	t.Helper()
	if qm.UnparsableMessage == nil || qm.FeedMessage != nil || qm.RawFeedMessage != nil {
		t.Fatalf("want an unparsable message, got %+v", qm)
	}
	if got := qm.UnparsableMessage.RawMessage(); !bytes.Equal(got, raw) {
		t.Fatalf("unparsable raw: %d bytes %.40q, want %d bytes %.40q", len(got), got, len(raw), raw)
	}
}

func TestProcessDelivery_Gzip_SameAsPlainTwin(t *testing.T) {
	c := newConsumerForProcessDelivery()
	plain := process(t, c, gzipDelivery(gzipTestRoute, "", []byte(oddsChangeXML)))
	wantParsed(t, plain, []byte(oddsChangeXML))

	for _, enc := range []string{"gzip", "GZIP", "Gzip", " gzip ", "\tgzip\t"} {
		qm := process(t, c, gzipDelivery(gzipTestRoute, enc, gzipBytes(t, []byte(oddsChangeXML))))
		wantParsed(t, qm, []byte(oddsChangeXML))
		if qm.FeedMessage.Message.Timestamp() != plain.FeedMessage.Message.Timestamp() ||
			qm.FeedMessage.RoutingKey.FullRoutingKey != plain.FeedMessage.RoutingKey.FullRoutingKey {
			t.Errorf("%q: message differs from its plain twin", enc)
		}
	}
}

func TestProcessDelivery_OtherEncodingsTakeThePlainPath(t *testing.T) {
	c := newConsumerForProcessDelivery()
	for _, enc := range []string{"", "deflate", "br", "identity", "gzip, br", "x-gzip"} {
		// A plain body under another encoding is used as it is ...
		wantParsed(t, process(t, c, gzipDelivery(gzipTestRoute, enc, []byte(oddsChangeXML))), []byte(oddsChangeXML))
		// ... and a gzip body under it is NOT decoded: unparsable, bytes as received.
		g := gzipBytes(t, []byte(oddsChangeXML))
		wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, enc, g)), g)
	}
}

// The envelope of a gzip delivery carries the ack, and the consumer fires
// nothing on admission: the delivery's Ack fires once, when the envelope's Ack
// is called, for a message that parses and for one that is unparsable. (The
// late ack after a channel reset is pinned in channel_reset_test.go.)
func TestConsume_Gzip_AckLikePlainTwin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		route    string
		body     []byte
		wantGood bool
	}{
		{"valid", gzipTestRoute, gzipBytes(t, []byte(oddsChangeXML)), true},
		{"corrupt", gzipBadRoute, gzipBytes(t, []byte(oddsChangeXML))[:30], false},
	} {
		c := newDrainTestConsumer()
		c.sportIDPrefix = "od:sport:" // without it the sport id of the event route is rejected
		ack := &countingAcknowledger{}
		deliveries := make(chan amqp.Delivery, 1)
		d := gzipDelivery(tc.route, "gzip", tc.body)
		d.Acknowledger = ack
		deliveries <- d

		done := make(chan struct{})
		go func() { defer close(done); c.consume(context.Background(), deliveries, nil) }()
		var env QueueEnvelope
		select {
		case env = <-c.outgoing:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: not admitted", tc.name)
		}
		close(c.drainCh)
		<-done
		if env.Msg == nil || env.Ack == nil {
			t.Fatalf("%s: envelope without message or ack", tc.name)
		}
		if tc.wantGood {
			wantParsed(t, env.Msg, []byte(oddsChangeXML))
		} else if env.Msg.UnparsableMessage == nil || env.Msg.FeedMessage != nil {
			t.Fatalf("%s: want an unparsable envelope, got %+v", tc.name, env.Msg)
		}
		if ack.acks.Load() != 0 || ack.nacks.Load() != 0 {
			t.Fatalf("%s: consumer acked or nacked on admission", tc.name)
		}
		env.Ack()
		if ack.acks.Load() != 1 || ack.nacks.Load() != 0 {
			t.Fatalf("%s: acks %d nacks %d", tc.name, ack.acks.Load(), ack.nacks.Load())
		}
	}
}

func TestProcessDelivery_Gzip_MalformedBodiesAreUnparsable(t *testing.T) {
	c := newConsumerForProcessDelivery()
	good := gzipBytes(t, []byte(oddsChangeXML))
	member := func() []byte { return bytes.Clone(good) }

	var cases = map[string][]byte{}
	for n := 0; n < len(good); n++ {
		cases[fmt.Sprintf("cut %d", n)] = good[:n]
	}
	crc := member()
	crc[len(crc)-8] ^= 1
	cases["wrong crc"] = crc
	ln := member()
	ln[len(ln)-1] ^= 1
	cases["wrong length"] = ln
	cases["second member"] = append(member(), good...)
	cases["empty second member"] = append(member(), gzipBytes(t, nil)...)
	for _, n := range []int{1, 2, 7, 10, 20, 500} {
		cases[fmt.Sprintf("trailing %d", n)] = append(member(), bytes.Repeat([]byte("x"), n)...)
	}
	cases["100000 empty members"] = bytes.Repeat(gzipBytes(t, nil), 100_000)

	for name, body := range cases {
		done := make(chan *types.QueueMessage, 1)
		go func() { done <- c.processDelivery(t.Context(), gzipDelivery(gzipBadRoute, "gzip", body)) }()
		select {
		case qm := <-done:
			// Bytes as received (an empty body takes the empty-body path).
			wantUnparsable(t, qm, body)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: processDelivery did not return", name)
		}
	}
}

// A valid member holding malformed XML: unparsable, the raw message is the
// DECODED bytes.
func TestProcessDelivery_Gzip_MalformedXMLKeepsDecodedBytes(t *testing.T) {
	c := newConsumerForProcessDelivery()
	xml := []byte("<odds_change not closed")
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, xml))), xml)
	// Same for a malformed route.
	wantUnparsable(t, process(t, c, gzipDelivery("garbage.route", "gzip", gzipBytes(t, xml))), xml)
}

func TestProcessDelivery_Gzip_Cap(t *testing.T) {
	if feedXML.MaxFeedMessageBytes != 8<<20 {
		t.Fatalf("MaxFeedMessageBytes = %d", feedXML.MaxFeedMessageBytes)
	}
	c := newConsumerForProcessDelivery()
	pad := func(n int) []byte { // well-formed XML of exactly n bytes
		b := []byte(oddsChangeXML)
		return append(b, bytes.Repeat([]byte(" "), n-len(b))...)
	}

	// Exactly at the cap: decodes.
	wantParsed(t, process(t, c, gzipDelivery(gzipTestRoute, "gzip", gzipBytes(t, pad(8<<20)))), pad(8<<20))

	// One byte over: refused like its plain twin; the raw message is the
	// retained decoded prefix, the same bytes the plain twin retains.
	over := pad(8<<20 + 1)
	plain := process(t, c, gzipDelivery(gzipBadRoute, "", over))
	gzd := process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, over)))
	wantUnparsable(t, plain, over[:oversizedRetainBytes])
	wantUnparsable(t, gzd, over[:oversizedRetainBytes])

	// Many times the cap of zeros: refused, retained bytes bounded.
	huge := gzipBytes(t, make([]byte, 64<<20))
	qm := process(t, c, gzipDelivery(gzipBadRoute, "gzip", huge))
	wantUnparsable(t, qm, make([]byte, oversizedRetainBytes))

	// The body as received over the cap: refused before decoding, the
	// bytes as received kept to the retention bound.
	recv := make([]byte, 8<<20+1024)
	copy(recv, gzipBytes(t, []byte(oddsChangeXML)))
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "gzip", recv)), recv[:oversizedRetainBytes])
}

func reservedFlagBody(good []byte) []byte {
	b := bytes.Clone(good)
	b[3] |= 0x20
	return b
}

// windows returns every substring of b of n bytes.
func windows(b []byte, n int) [][]byte {
	var w [][]byte
	for i := 0; i+n <= len(b); i++ {
		w = append(w, b[i:i+n])
	}
	return w
}

// leaks reports every form in which a fragment of at least 8 bytes of src
// (its first 64 bytes) appears in out: as text, as hex (both cases) and as
// base64 (windows aligned to 3 bytes so that the encoding is verbatim).
func leaks(out string, src []byte) []string { return leaksExcept(out, src, nil) }

// leaksExcept is leaks ignoring the 8-byte windows of src that also occur in
// except (a short compressed body holds its text as literals).
func leaksExcept(out string, src, except []byte) []string {
	if len(src) > 64 {
		src = src[:64]
	}
	var found []string
	for _, w := range windows(src, 8) {
		if except != nil && bytes.Contains(except, w) {
			continue
		}
		for form, s := range map[string]string{
			"text": string(w), "quoted": strings.Trim(strconv.Quote(string(w)), `"`),
			"quoted twice": strings.Trim(strconv.Quote(strconv.Quote(string(w))), `"`),
			"hex":          hex.EncodeToString(w), "HEX": strings.ToUpper(hex.EncodeToString(w)),
			"%v": fmt.Sprintf("%v", w),
		} {
			if strings.Contains(out, s) {
				found = append(found, form+" "+s)
			}
		}
	}
	for i := 0; i+9 <= len(src); i += 3 {
		if except != nil && bytes.Contains(except, src[i:i+9]) {
			continue
		}
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			if s := enc.EncodeToString(src[i : i+9]); strings.Contains(out, s) {
				found = append(found, "base64 "+s)
			}
		}
	}
	return found
}

// recordHandler keeps every slog record whole: level, message and ALL
// attributes in order, as "group.key=value" entries - those added with With
// and the groups opened with WithGroup included, duplicates kept.
type recordHandler struct {
	recs   *[]logRecord
	groups []string
	attrs  []string
}

type logRecord struct {
	level slog.Level
	msg   string
	attrs []string
}

func (h recordHandler) qualify(a slog.Attr) string {
	return strings.Join(append(slices.Clone(h.groups), a.Key), ".") + "=" + a.Value.String()
}

func (h recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordHandler) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{level: r.Level, msg: r.Message, attrs: slices.Clone(h.attrs)}
	r.Attrs(func(a slog.Attr) bool { rec.attrs = append(rec.attrs, h.qualify(a)); return true })
	*h.recs = append(*h.recs, rec)
	return nil
}
func (h recordHandler) WithAttrs(as []slog.Attr) slog.Handler {
	n := recordHandler{recs: h.recs, groups: h.groups, attrs: slices.Clone(h.attrs)}
	for _, a := range as {
		n.attrs = append(n.attrs, h.qualify(a))
	}
	return n
}
func (h recordHandler) WithGroup(name string) slog.Handler {
	return recordHandler{recs: h.recs, groups: append(slices.Clone(h.groups), name), attrs: h.attrs}
}

// The log record of a gzip body that could NOT be decoded is exactly: the
// level, the message naming the route and the size received, and one
// attribute with the reason. Nothing else: no preview, hash or fragment of
// the body. A scan for fragments of the compressed bytes is the second line
// of defence.
func TestProcessDelivery_Gzip_UndecodableBodyLogHoldsNoBody(t *testing.T) {
	var recs []logRecord
	c := newConsumerForProcessDelivery()
	c.logger = log.New(slog.New(recordHandler{recs: &recs}))

	marker := []byte("ZQXMARKER-0123456789-abcdefghijklmno")
	good := gzipBytes(t, marker)
	broken := bytes.Clone(good)
	broken[len(broken)-6] ^= 1
	recv := make([]byte, 8<<20+1024)
	copy(recv, good)
	const notOne = "xml: feed payload is not a single valid gzip member: "

	for _, tc := range []struct {
		name string
		body []byte
		err  string // the error text the record must carry
	}{
		{"received over the limit", recv, fmt.Sprintf("xml: feed payload exceeds size cap (%d bytes received)", len(recv))},
		{"reserved flag", reservedFlagBody(good), notOne + "reserved header flags"},
		{"cut short", good[:len(good)-3], notOne + "stream"},
		{"damaged stream", broken, notOne + "stream"},
		{"second member", append(bytes.Clone(good), good...), notOne + "bytes after the member"},
		{"trailing bytes", append(bytes.Clone(good), 1, 2, 3, 4, 5, 6, 7, 8, 9), notOne + "bytes after the member"},
	} {
		recs = nil
		qm := process(t, c, gzipDelivery(gzipBadRoute, "gzip", tc.body))
		if qm.UnparsableMessage == nil {
			t.Fatalf("%s: not unparsable", tc.name)
		}
		if len(recs) != 1 {
			t.Fatalf("%s: %d log records, want 1: %+v", tc.name, len(recs), recs)
		}
		r := recs[0]
		wantMsg := fmt.Sprintf("failed to decode gzip body route %s (%d bytes received)", utils.RoutePreview(gzipBadRoute), len(tc.body))
		if r.level != slog.LevelError || r.msg != wantMsg {
			t.Errorf("%s: record = %v %q, want ERROR %q", tc.name, r.level, r.msg, wantMsg)
		}
		wantAttrs := []string{"err=" + utils.ErrorPreview(errors.New(tc.err)).Error()}
		if !slices.Equal(r.attrs, wantAttrs) {
			t.Errorf("%s: attributes = %v, want exactly %v", tc.name, r.attrs, wantAttrs)
		}
		// Second line of defence: no fragment of the compressed bytes anywhere
		// in the message or in any attribute.
		all := r.msg + " " + strings.Join(r.attrs, " ")
		for _, f := range leaks(all, tc.body) {
			t.Errorf("%s: the record holds a fragment of the compressed bytes as %s", tc.name, f)
		}
	}
}

// An error derived from the body is bounded in the log line: a decoder
// error can carry a whole attribute value.
func TestProcessDelivery_LogBoundsDecoderError(t *testing.T) {
	junk := strings.Repeat("J", 1<<20)
	xml := []byte(`<alive timestamp="1777832981632" product="` + junk + `" subscribed="1"/>`)
	for _, enc := range []string{"", "gzip"} {
		var buf bytes.Buffer
		c := newConsumerForProcessDelivery()
		c.logger = log.New(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.Level(-100)})))
		body := xml
		if enc == "gzip" {
			body = gzipBytes(t, xml)
		}
		qm := process(t, c, gzipDelivery(gzipBadRoute, enc, body))
		wantUnparsable(t, qm, xml)
		if buf.Len() == 0 || buf.Len() > 2048 {
			t.Errorf("%q: log output is %d bytes, want 1..2048", enc, buf.Len())
		}
		if strings.Contains(buf.String(), strings.Repeat("J", 300)) {
			t.Errorf("%q: the log holds a long run of the junk attribute", enc)
		}
	}
}

// The bytes an unparsable envelope retains for a body over the limit are a
// small COPY, not a subslice of the multi-megabyte buffer.
func TestDeliveryBody_OverLimitRetainsSmallCopy(t *testing.T) {
	c := newConsumerForProcessDelivery()
	check := func(name string, d amqp.Delivery) []byte {
		t.Helper()
		_, raw, err := c.deliveryBody(d)
		if !errors.Is(err, feedXML.ErrPayloadTooLarge) && err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(raw) == 0 || len(raw) > oversizedRetainBytes || cap(raw) > oversizedRetainBytes {
			t.Fatalf("%s: retained len %d cap %d, want a copy of at most %d", name, len(raw), cap(raw), oversizedRetainBytes)
		}
		return raw
	}

	// Received over the limit (gzip, not decoded) and a plain body over it.
	for _, enc := range []string{"gzip", ""} {
		in := bytes.Repeat([]byte{'a'}, 8<<20+1024)
		copy(in, gzipBytes(t, []byte(oddsChangeXML)))
		raw := check("received "+enc, gzipDelivery(gzipBadRoute, enc, in))
		want := bytes.Clone(raw)
		for i := range in {
			in[i] = 'Z'
		}
		if !bytes.Equal(raw, want) {
			t.Errorf("%q: the retained bytes changed with the input", enc)
		}
	}

	// Decoded over the limit: the retained bytes and the decoded prefix the
	// caller keeps are independent copies (a three-index subslice would pin
	// the 8 MiB decoded buffer in every queued unparsable message).
	big := bytes.Repeat([]byte{'a'}, 9<<20)
	body, raw, err := c.deliveryBody(gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, big)))
	if !errors.Is(err, feedXML.ErrPayloadTooLarge) {
		t.Fatalf("decoded over the limit: %v", err)
	}
	if len(body) != 8<<20+1 {
		t.Fatalf("decoded prefix is %d bytes, want the limit plus one", len(body))
	}
	if len(raw) != oversizedRetainBytes || cap(raw) > oversizedRetainBytes || !bytes.Equal(raw, big[:len(raw)]) {
		t.Fatalf("retained len %d cap %d, want a %d byte copy of the decoded prefix", len(raw), cap(raw), oversizedRetainBytes)
	}
	for i := range body {
		body[i] = 'Z'
	}
	if !bytes.Equal(raw, big[:len(raw)]) {
		t.Error("the retained bytes changed with the decoded prefix")
	}
	want := bytes.Clone(body)
	for i := range raw {
		raw[i] = 'Y'
	}
	if !bytes.Equal(body, want) {
		t.Error("the decoded prefix changed with the retained bytes")
	}
}

// retainedCap is the capacity of the raw bytes the unparsable envelope holds
// (not what RawMessage() returns, which is a clone).
func retainedCap(t *testing.T, u types.UnparsableMessage) int {
	t.Helper()
	f := reflect.ValueOf(u).FieldByName("rawMessage")
	if !f.IsValid() {
		t.Fatalf("no rawMessage field in %T", u)
	}
	return f.Cap()
}

// The envelope processDelivery returns holds its own small copy for a body
// over the limit: overwriting the oversized input afterwards does not change
// it, and its capacity is that of the copy (RawMessage() clones, so the
// envelope itself is inspected).
func TestProcessDelivery_OverLimitEnvelopeHoldsIndependentCopy(t *testing.T) {
	c := newConsumerForProcessDelivery()
	for _, enc := range []string{"", "gzip"} {
		in := bytes.Repeat([]byte{'a'}, 8<<20+1024)
		copy(in, gzipBytes(t, []byte(oddsChangeXML)))
		want := bytes.Clone(in[:oversizedRetainBytes])
		qm := process(t, c, gzipDelivery(gzipBadRoute, enc, in))
		for i := range in {
			in[i] = 'Z'
		}
		if got := qm.UnparsableMessage.RawMessage(); !bytes.Equal(got, want) {
			t.Errorf("%q: the envelope changed with the oversized input", enc)
		}
		if n := retainedCap(t, qm.UnparsableMessage); n > oversizedRetainBytes {
			t.Errorf("%q: the envelope holds a slice of capacity %d", enc, n)
		}
	}
	// Decoded over the limit: the decoded buffer is not reachable from here,
	// so the capacity of what the envelope holds is the proof.
	big := bytes.Repeat([]byte{'a'}, 9<<20)
	qm := process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, big)))
	if got := qm.UnparsableMessage.RawMessage(); !bytes.Equal(got, big[:oversizedRetainBytes]) {
		t.Error("decoded over the limit: not the decoded prefix")
	}
	if n := retainedCap(t, qm.UnparsableMessage); n > oversizedRetainBytes {
		t.Errorf("decoded over the limit: the envelope holds a slice of capacity %d", n)
	}
}

// The required-attribute branch keeps the decoded bytes of a gzip body.
func TestProcessDelivery_Gzip_RequiredAttributeRejectKeepsDecodedBytes(t *testing.T) {
	c := newConsumerForProcessDelivery()
	// A valid product and timestamp, `subscribed` omitted.
	xml := []byte(`<alive timestamp="1777832981632" product="2"/>`)
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "", xml)), xml)
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, xml))), xml)
}

// A gzip body that decodes but is rejected after the decode (an event
// payload on a system route) keeps the decoded bytes, like its plain twin.
func TestProcessDelivery_Gzip_RejectedAfterDecodeKeepsDecodedBytes(t *testing.T) {
	c := newConsumerForProcessDelivery()
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "", []byte(oddsChangeXML))), []byte(oddsChangeXML))
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, []byte(oddsChangeXML)))), []byte(oddsChangeXML))
}

// logOf runs one delivery and returns its log output.
func logOf(t *testing.T, d amqp.Delivery) string {
	t.Helper()
	var buf bytes.Buffer
	c := newConsumerForProcessDelivery()
	c.logger = log.New(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.Level(-100)})))
	if qm := process(t, c, d); qm.UnparsableMessage == nil {
		t.Fatal("not unparsable")
	}
	return buf.String()
}

var (
	logTime     = regexp.MustCompile(`^time=\S+ `)
	logGzipAddn = regexp.MustCompile(` gzip received=\d+`)
	logLenSum   = regexp.MustCompile(` len=\d+ sha256=[0-9a-f]+`)
)

// The log line of a gzip body that WAS decoded is the line of its plain twin
// (the bounded preview of the decoded bytes), apart from the size received it
// adds; it is bounded and holds no fragment of the compressed bytes.
func TestProcessDelivery_Gzip_DecodedBodyLogIsThePlainTwinLine(t *testing.T) {
	marker := []byte("ZQXMARKER-0123456789-abcdefghijklmno")
	cases := map[string]struct {
		decoded []byte
		route   string
	}{
		"malformed XML":             {append(bytes.Clone(marker), "<odds_change not closed"...), gzipBadRoute},
		"unknown root":              {[]byte(`<unknown_root timestamp="1" product="1"/>`), gzipBadRoute},
		"identity mismatch":         {[]byte(oddsChangeXML), gzipBadRoute},
		"required attribute absent": {[]byte(`<alive timestamp="1777832981632" product="2"/>`), gzipBadRoute},
	}
	for name, tc := range cases {
		plain := logOf(t, gzipDelivery(tc.route, "", tc.decoded))
		body := gzipBytes(t, tc.decoded)
		gz := logOf(t, gzipDelivery(tc.route, "GZIP", body))
		if !strings.Contains(gz, fmt.Sprintf("gzip received=%d", len(body))) {
			t.Errorf("%s: the gzip line does not say the size received: %s", name, gz)
		}
		norm := func(s string) string { return logGzipAddn.ReplaceAllString(logTime.ReplaceAllString(s, ""), "") }
		if norm(gz) != norm(plain) {
			t.Errorf("%s: gzip line differs from the plain twin\n gzip:  %s\n plain: %s", name, gz, plain)
		}
		if len(gz) > 1024 {
			t.Errorf("%s: line is %d bytes", name, len(gz))
		}
		for _, f := range leaksExcept(gz, body, tc.decoded) {
			t.Errorf("%s: the line holds a fragment of the compressed bytes as %s", name, f)
		}
	}

	// Decoded over the limit: the plain path previews the body over the
	// limit; the gzip line carries the same bounded preview of the decoded
	// prefix (its length is the limit plus one, all that was decoded).
	over := append(bytes.Clone(marker), make([]byte, 9<<20)...)
	body := gzipBytes(t, over)
	gz := logOf(t, gzipDelivery(gzipBadRoute, "gzip", body))
	plain := logOf(t, gzipDelivery(gzipBadRoute, "", over))
	// Apart from the length and hash of what was decoded (all of the plain
	// body; the limit plus one byte of the gzip one) and the size received,
	// the line is the plain one.
	norm := func(s string) string {
		return logLenSum.ReplaceAllString(logGzipAddn.ReplaceAllString(logTime.ReplaceAllString(s, ""), ""), "")
	}
	gzNorm := strings.Replace(norm(gz), "(decoded size over 8388608 bytes)", "(N bytes)", 1)
	plainNorm := regexp.MustCompile(`\(\d+ bytes\)`).ReplaceAllString(norm(plain), "(N bytes)")
	if !strings.Contains(gz, "level=ERROR") || !strings.Contains(gz, "decoded size over") || !strings.Contains(gz, fmt.Sprintf("gzip received=%d", len(body))) {
		t.Errorf("decoded over the limit: unexpected line: %s", gz)
	}
	if gzNorm != plainNorm {
		t.Errorf("decoded over the limit: line differs from the plain twin\n gzip:  %s\n plain: %s", gzNorm, plainNorm)
	}
	if len(gz) > 2048 {
		t.Errorf("decoded over the limit: line is %d bytes", len(gz))
	}
	for _, f := range leaks(gz, body) {
		t.Errorf("decoded over the limit: fragment of the compressed bytes as %s", f)
	}
}

// A valid gzip member that decodes to zero bytes, and an empty body labelled
// gzip, both take the empty-body path: one warning naming the route, an
// unparsable envelope, and an empty raw message for the client.
func TestProcessDelivery_Gzip_EmptyBodies(t *testing.T) {
	for name, body := range map[string][]byte{
		"member decoding to zero bytes": gzipBytes(t, nil),
		"empty body labelled gzip":      nil,
	} {
		var recs []logRecord
		c := newConsumerForProcessDelivery()
		c.logger = log.New(slog.New(recordHandler{recs: &recs}))
		qm := process(t, c, gzipDelivery(gzipBadRoute, "gzip", body))
		wantUnparsable(t, qm, nil)
		if got := qm.UnparsableMessage.RawMessage(); len(got) != 0 {
			t.Errorf("%s: raw message is %d bytes, want none", name, len(got))
		}
		want := "received message without proper body from " + utils.RoutePreview(gzipBadRoute)
		if len(recs) != 1 || recs[0].level != slog.LevelWarn || recs[0].msg != want || len(recs[0].attrs) != 0 {
			t.Errorf("%s: log = %+v, want exactly one warning %q", name, recs, want)
		}
	}
}

// ackFor builds the ack closure of a delivery whose body is large and
// returns it with a weak pointer to the body's backing array. It is not
// inlined and keeps no reference to the delivery, so that only the closure
// can keep the body alive.
//
//go:noinline
func ackFor(c *ChannelConsumer, ack amqp.Acknowledger, size int) (func(), weak.Pointer[byte]) {
	body := make([]byte, size)
	d := gzipDelivery(gzipBadRoute, "gzip", body)
	d.Acknowledger = ack
	d.DeliveryTag = 7
	return c.ackFunc(d, 0), weak.Make(&body[0])
}

// The ack closure that travels with an envelope holds the acknowledger, the
// tag and the route, not the delivery: the received body (up to 8 MiB, and
// for gzip a body the envelope does not even keep) is collectable while the
// closure is alive, and the closure still acks the right tag.
func TestAckFunc_DoesNotRetainTheReceivedBody(t *testing.T) {
	c := newConsumerForProcessDelivery()
	ack := &tagRecordingAcknowledger{}
	fn, body := ackFor(c, ack, 8<<20)
	for range 5 {
		runtime.GC()
	}
	if body.Value() != nil {
		t.Fatal("the received body is still reachable from the ack closure")
	}
	c.addUnsettled()
	fn()
	runtime.KeepAlive(fn)
	if got := ack.tags.Load(); got != 7 {
		t.Fatalf("acked tag %d, want 7", got)
	}
}

type tagRecordingAcknowledger struct{ tags atomic.Uint64 }

func (a *tagRecordingAcknowledger) Ack(tag uint64, _ bool) error  { a.tags.Store(tag); return nil }
func (a *tagRecordingAcknowledger) Nack(uint64, bool, bool) error { return nil }
func (a *tagRecordingAcknowledger) Reject(uint64, bool) error     { return nil }
