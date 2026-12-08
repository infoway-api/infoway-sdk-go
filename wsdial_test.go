package infoway

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func stdlibDeflate(fw *flate.Writer, tw *tailWriter, payload []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw.reset(&buf)
	if _, err := fw.Write(payload); err != nil {
		return nil, err
	}
	if err := fw.Flush(); err != nil {
		return nil, err
	}
	if tw.n != 4 || tw.hold != [4]byte{0, 0, 0xff, 0xff} {
		return nil, io.ErrUnexpectedEOF
	}
	tw.n = 0
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out, nil
}

func TestContextTakeoverRoundTrip(t *testing.T) {
	// Low internal redundancy, so the second copy only gets small if the
	// compressor keeps the first message in its window.
	var msg bytes.Buffer
	for i := 0; i < 800; i++ {
		fmt.Fprintf(&msg, "%04x", i)
	}
	payload := msg.Bytes()
	tw := &tailWriter{}
	tw.reset(io.Discard)
	fw, err := flate.NewWriter(tw, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	first, err := stdlibDeflate(fw, tw, payload)
	if err != nil {
		t.Fatal(err)
	}
	second, err := stdlibDeflate(fw, tw, payload)
	if err != nil {
		t.Fatal(err)
	}
	freshTw := &tailWriter{}
	freshTw.reset(io.Discard)
	fresh, err := flate.NewWriter(freshTw, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	alone, err := stdlibDeflate(fresh, freshTw, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) >= len(alone) {
		t.Fatalf("context takeover did not shrink the second message: %d >= %d", len(second), len(alone))
	}

	dec := newContextDecompressor()
	defer dec.shutdown()
	got1, err := dec.inflate(first)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := dec.inflate(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got1, payload) || !bytes.Equal(got2, payload) {
		t.Fatalf("round trip len %d %d", len(got1), len(got2))
	}
	if plain, err := inflateNoContext(second); err == nil && bytes.Equal(plain, payload) {
		t.Fatal("second frame decoded without the first message's context")
	}
}

func TestNoContextRoundTrip(t *testing.T) {
	msg := []byte(`{"code":10008,"data":{"s":"BTCUSDT"}}`)
	tw := &tailWriter{}
	var buf bytes.Buffer
	tw.reset(&buf)
	fw, err := flate.NewWriter(tw, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := stdlibDeflate(fw, tw, msg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := inflateNoContext(comp)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("%q", got)
	}
}

func TestDialOffersBarePermessageDeflate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	msg := bytes.Repeat([]byte(`{"s":"BTCUSDT","p":"1"}`), 20)
	tw := &tailWriter{}
	tw.reset(io.Discard)
	fw, err := flate.NewWriter(tw, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	frames := make([][]byte, 2)
	for i := range frames {
		frames[i], err = stdlibDeflate(fw, tw, msg)
		if err != nil {
			t.Fatal(err)
		}
	}
	gotHeader := make(chan string, 1)
	serveErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			serveErr <- err
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			serveErr <- err
			return
		}
		gotHeader <- req.Header.Get("Sec-Websocket-Extensions")
		accept := wsAcceptKey(req.Header.Get("Sec-Websocket-Key"))
		_, err = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\nSec-WebSocket-Extensions: permessage-deflate\r\n\r\n")
		if err != nil {
			serveErr <- err
			return
		}
		for _, payload := range frames {
			if err := writeServerText(c, payload, true); err != nil {
				serveErr <- err
				return
			}
		}
		serveErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock, _, err := dialWS(ctx, "ws://"+ln.Addr().String()+"/ws", true)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	ws := sock.(*wsSocket)
	select {
	case h := <-gotHeader:
		if h != "permessage-deflate" {
			t.Fatalf("offer = %q", h)
		}
		if strings.Contains(h, "no_context_takeover") {
			t.Fatalf("offer includes no_context_takeover: %q", h)
		}
	case <-ctx.Done():
		t.Fatal("server did not see the handshake")
	}
	if ws.extension != "permessage-deflate" || ws.clientNoCtx || ws.serverNoCtx {
		t.Fatalf("negotiated %#v client=%v server=%v", ws.extension, ws.clientNoCtx, ws.serverNoCtx)
	}
	for i := 0; i < 2; i++ {
		_, raw, err := sock.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, msg) {
			t.Fatalf("message %d = %q", i, raw)
		}
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("server did not finish")
	}
}

func TestDialPlainWhenExtensionDeclined(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		accept := wsAcceptKey(req.Header.Get("Sec-Websocket-Key"))
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = writeServerText(c, []byte(`{"ok":true}`), false)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock, _, err := dialWS(ctx, "ws://"+ln.Addr().String()+"/ws", true)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	if sock.(*wsSocket).negotiated {
		t.Fatal("extension was not selected")
	}
	_, raw, err := sock.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("%s", raw)
	}
}

func TestDial401(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		_, _ = http.ReadRequest(br)
		_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, resp, err := dialWS(ctx, "ws://"+ln.Addr().String()+"/ws", true)
	if err == nil {
		t.Fatal("expected handshake error")
	}
	if resp == nil || resp.StatusCode != 401 {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
}

func TestDialGorillaNoContextCompression(t *testing.T) {
	up := websocket.Upgrader{
		CheckOrigin:       func(*http.Request) bool { return true },
		EnableCompression: true,
	}
	got := make(chan []byte, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for i := 0; i < 2; i++ {
			_, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			got <- raw
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"n":1}`))
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"n":2}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock, _, err := dialWS(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	ws := sock.(*wsSocket)
	if !ws.negotiated || !ws.clientNoCtx || !ws.serverNoCtx {
		t.Fatalf("ext=%q client=%v server=%v", ws.extension, ws.clientNoCtx, ws.serverNoCtx)
	}
	body := bytes.Repeat([]byte("BTCUSDT"), 30)
	if err := sock.WriteJSON(map[string]any{"a": string(body)}); err != nil {
		t.Fatal(err)
	}
	if err := sock.WriteJSON(map[string]any{"a": string(body)}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		select {
		case raw := <-got:
			if !bytes.Contains(raw, body) {
				t.Fatalf("%s", raw)
			}
		case <-ctx.Done():
			t.Fatal("server did not read the compressed write")
		}
	}
	for i := 0; i < 2; i++ {
		_, raw, err := sock.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(`{"n":`)) {
			t.Fatalf("%s", raw)
		}
	}
}

func TestDialRepliesToPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pong := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		accept := wsAcceptKey(req.Header.Get("Sec-Websocket-Key"))
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_, _ = c.Write([]byte{0x89, 0x04, 'p', 'i', 'n', 'g'})
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return
		}
		if hdr[0]&0x0f != wsPongMessage {
			pong <- hdr
			return
		}
		n := int(hdr[1] & 0x7f)
		rest := make([]byte, 4+n)
		if _, err := io.ReadFull(br, rest); err != nil {
			return
		}
		mask := rest[:4]
		payload := rest[4:]
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
		pong <- append([]byte(nil), payload...)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock, _, err := dialWS(ctx, "ws://"+ln.Addr().String()+"/ws", false)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	go func() { _, _, _ = sock.ReadMessage() }()
	select {
	case got := <-pong:
		if string(got) != "ping" && (len(got) != 2 || got[0]&0x0f != wsPongMessage) {
			if string(got) != "ping" {
				t.Fatalf("pong payload %q", got)
			}
		}
	case <-ctx.Done():
		t.Fatal("no pong")
	}
}

func writeServerText(w io.Writer, payload []byte, compressed bool) error {
	b0 := byte(0x81)
	if compressed {
		b0 |= 0x40
	}
	n := len(payload)
	var hdr []byte
	switch {
	case n < 126:
		hdr = []byte{b0, byte(n)}
	case n <= 0xffff:
		hdr = []byte{b0, 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0] = b0
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
