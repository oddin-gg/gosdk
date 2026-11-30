package feed

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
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

// The ack and the epoch handling are those of the plain twin: the envelope
// of a gzip delivery carries the ack and fires the delivery's Ack once.
func TestConsume_Gzip_AckLikePlainTwin(t *testing.T) {
	for _, tc := range []struct {
		route string
		body  []byte
	}{
		{gzipTestRoute, gzipBytes(t, []byte(oddsChangeXML))},
		{gzipBadRoute, gzipBytes(t, []byte(oddsChangeXML))[:30]},
	} {
		c := newDrainTestConsumer()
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
			t.Fatal("not admitted")
		}
		close(c.drainCh)
		<-done
		if env.Msg == nil || env.Ack == nil {
			t.Fatal("envelope without message or ack")
		}
		if ack.acks.Load() != 0 || ack.nacks.Load() != 0 {
			t.Fatal("consumer acked or nacked on admission")
		}
		env.Ack()
		if ack.acks.Load() != 1 || ack.nacks.Load() != 0 {
			t.Fatalf("acks %d nacks %d", ack.acks.Load(), ack.nacks.Load())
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

// The log line of a refused body holds no body bytes, in any form, at any
// level.
func TestProcessDelivery_Gzip_LogHoldsNoBody(t *testing.T) {
	var buf bytes.Buffer
	c := newConsumerForProcessDelivery()
	c.logger = log.New(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.Level(-100)})))

	secret := []byte("SECRETPAYLOAD-0123456789-abcdefghijkl")
	good := gzipBytes(t, secret)
	broken := bytes.Clone(good)
	broken[len(broken)-6] ^= 1
	over := make([]byte, 64<<20)
	copy(over, secret)
	bodies := map[string][]byte{
		"crc":       broken,
		"cut":       good[:len(good)-3],
		"trailing":  append(bytes.Clone(good), 1, 2, 3),
		"too large": gzipBytes(t, over),
	}
	for name, body := range bodies {
		buf.Reset()
		qm := process(t, c, gzipDelivery(gzipBadRoute, "gzip", body))
		if qm.UnparsableMessage == nil {
			t.Fatalf("%s: not unparsable", name)
		}
		out := buf.String()
		if out == "" {
			t.Fatalf("%s: no log line", name)
		}
		forms := map[string]string{
			"secret": string(secret), "body": string(body),
			"hex": hex.EncodeToString(body), "HEX": strings.ToUpper(hex.EncodeToString(body)),
			"b64": base64.StdEncoding.EncodeToString(body), "b64url": base64.URLEncoding.EncodeToString(body),
			"b64raw": base64.RawStdEncoding.EncodeToString(body),
			"%v":     fmt.Sprintf("%v", body), "%x": fmt.Sprintf("%x", body), "%q": fmt.Sprintf("%q", body),
			"secret hex": hex.EncodeToString(secret), "secret b64": base64.StdEncoding.EncodeToString(secret),
			"secret %v": fmt.Sprintf("%v", secret),
		}
		for form, s := range forms {
			if s != "" && strings.Contains(out, s) {
				t.Errorf("%s: log holds the body as %s", name, form)
			}
		}
		// Not even a prefix of the body in either encoding.
		for _, p := range []string{hex.EncodeToString(body[:12]), fmt.Sprintf("%v", body[:12]), fmt.Sprintf("%q", body[:12])} {
			if strings.Contains(out, p) {
				t.Errorf("%s: log holds a body prefix %q", name, p)
			}
		}
	}
}

// A gzip body that decodes but is rejected after the decode (an event
// payload on a system route) keeps the decoded bytes, like its plain twin.
func TestProcessDelivery_Gzip_RejectedAfterDecodeKeepsDecodedBytes(t *testing.T) {
	c := newConsumerForProcessDelivery()
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "", []byte(oddsChangeXML))), []byte(oddsChangeXML))
	wantUnparsable(t, process(t, c, gzipDelivery(gzipBadRoute, "gzip", gzipBytes(t, []byte(oddsChangeXML)))), []byte(oddsChangeXML))
}
