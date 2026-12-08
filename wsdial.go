package infoway

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsTextMessage   = 1
	wsBinaryMessage = 2
	wsCloseMessage  = 8
	wsPingMessage   = 9
	wsPongMessage   = 10
	wsCloseNormal   = 1000
	maxWSMessage    = 8 << 20
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// wsConn is the socket used by the quote and news clients.
type wsConn interface {
	ReadMessage() (int, []byte, error)
	WriteJSON(v any) error
	WriteControl(messageType int, data []byte, deadline time.Time) error
	SetWriteDeadline(t time.Time) error
	Close() error
}

func wsClosePayload(reason string) []byte {
	b := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(b, wsCloseNormal)
	copy(b[2:], reason)
	return b
}

// dialWS opens a WebSocket. When compress is set, the offer is exactly
// "permessage-deflate". Netty drops the whole extension if the offer includes
// server_no_context_takeover, so gorilla's EnableCompression never negotiates
// with this server. Context takeover follows the selected response: a
// client_no_context_takeover parameter resets our compressor, and
// server_no_context_takeover resets our inflater.
func dialWS(ctx context.Context, rawURL string, compress bool) (wsConn, *http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, nil, fmt.Errorf("websocket: unsupported scheme %q", u.Scheme)
	}
	host := u.Host
	if _, _, splitErr := net.SplitHostPort(host); splitErr != nil {
		port := "80"
		if u.Scheme == "wss" {
			port = "443"
		}
		host = net.JoinHostPort(u.Hostname(), port)
	}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var netConn net.Conn
	dialer := &net.Dialer{}
	netConn, err = dialer.DialContext(hctx, "tcp", host)
	if err != nil {
		return nil, nil, err
	}
	if u.Scheme == "wss" {
		tlsConn := tls.Client(netConn, &tls.Config{ServerName: u.Hostname()})
		if err = tlsConn.HandshakeContext(hctx); err != nil {
			netConn.Close()
			return nil, nil, err
		}
		netConn = tlsConn
	}
	deadline, _ := hctx.Deadline()
	_ = netConn.SetDeadline(deadline)

	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", u.RequestURI())
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	key, err := wsChallengeKey()
	if err != nil {
		netConn.Close()
		return nil, nil, err
	}
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	if compress {
		req.WriteString("Sec-WebSocket-Extensions: permessage-deflate\r\n")
	}
	req.WriteString("\r\n")
	if _, err = io.WriteString(netConn, req.String()); err != nil {
		netConn.Close()
		return nil, nil, err
	}

	br := bufio.NewReaderSize(netConn, 16*1024)
	dummy, _ := http.NewRequest(http.MethodGet, "http://example/", nil)
	resp, err := http.ReadResponse(br, dummy)
	if err != nil {
		netConn.Close()
		return nil, nil, err
	}
	if resp.Body != nil {
		resp.Body.Close()
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		netConn.Close()
		return nil, resp, fmt.Errorf("websocket: bad handshake: HTTP %d", resp.StatusCode)
	}
	if !headerHasToken(resp.Header, "Upgrade", "websocket") || !headerHasToken(resp.Header, "Connection", "upgrade") {
		netConn.Close()
		return nil, resp, errors.New("websocket: bad handshake: missing upgrade")
	}
	if resp.Header.Get("Sec-Websocket-Accept") != wsAcceptKey(key) {
		netConn.Close()
		return nil, resp, errors.New("websocket: bad handshake: accept key mismatch")
	}
	_ = netConn.SetDeadline(time.Time{})

	sock := &wsSocket{conn: netConn, br: br}
	if compress {
		ext := resp.Header.Get("Sec-Websocket-Extensions")
		ok, serverNoCtx, clientNoCtx := parsePermessageDeflate(ext)
		if ok {
			sock.negotiated = true
			sock.serverNoCtx = serverNoCtx
			sock.clientNoCtx = clientNoCtx
			sock.extension = ext
			if !serverNoCtx {
				sock.dec = newContextDecompressor()
			}
		}
	}
	return sock, resp, nil
}

type wsSocket struct {
	conn net.Conn
	br   *bufio.Reader

	wmu           sync.Mutex
	writeDeadline time.Time
	closed        bool

	negotiated  bool
	clientNoCtx bool
	serverNoCtx bool
	extension   string

	fw  *flate.Writer
	tw  *tailWriter
	dec *contextDecompressor
}

func (s *wsSocket) ReadMessage() (int, []byte, error) {
	var (
		op         int
		compressed bool
		buf        []byte
		started    bool
	)
	for {
		fin, opcode, rsv1, payload, err := s.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch opcode {
		case wsPingMessage:
			_ = s.writeControl(wsPongMessage, payload, time.Now().Add(5*time.Second))
			continue
		case wsPongMessage:
			continue
		case wsCloseMessage:
			_ = s.writeControl(wsCloseMessage, payload, time.Now().Add(time.Second))
			return 0, nil, io.EOF
		case wsTextMessage, wsBinaryMessage:
			if started {
				return 0, nil, errors.New("websocket: data frame before fin")
			}
			if rsv1 && !s.negotiated {
				return 0, nil, errors.New("websocket: unexpected rsv1")
			}
			started = true
			op = opcode
			compressed = rsv1
			buf = append(buf, payload...)
		case 0:
			if !started {
				return 0, nil, errors.New("websocket: continuation without start")
			}
			if rsv1 {
				return 0, nil, errors.New("websocket: rsv1 on continuation")
			}
			buf = append(buf, payload...)
		default:
			return 0, nil, fmt.Errorf("websocket: bad opcode %d", opcode)
		}
		if len(buf) > maxWSMessage {
			return 0, nil, errors.New("websocket: message too large")
		}
		if fin && started {
			if compressed {
				plain, err := s.inflate(buf)
				if err != nil {
					return 0, nil, err
				}
				buf = plain
			}
			return op, buf, nil
		}
	}
}

func (s *wsSocket) WriteJSON(v any) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		return err
	}
	return s.writeData(wsTextMessage, buf.Bytes())
}

func (s *wsSocket) WriteControl(messageType int, data []byte, deadline time.Time) error {
	return s.writeControl(messageType, data, deadline)
}

func (s *wsSocket) SetWriteDeadline(t time.Time) error {
	s.wmu.Lock()
	s.writeDeadline = t
	s.wmu.Unlock()
	return nil
}

func (s *wsSocket) Close() error {
	s.wmu.Lock()
	s.closed = true
	s.wmu.Unlock()
	if s.dec != nil {
		s.dec.shutdown()
	}
	return s.conn.Close()
}

func (s *wsSocket) writeData(op int, payload []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed {
		return errors.New("websocket: closed")
	}
	rsv1 := false
	if s.negotiated {
		var err error
		payload, err = s.deflate(payload)
		if err != nil {
			return err
		}
		rsv1 = true
	}
	return s.writeFrameLocked(op, payload, rsv1, s.writeDeadline)
}

func (s *wsSocket) writeControl(op int, payload []byte, deadline time.Time) error {
	if op != wsCloseMessage && op != wsPingMessage && op != wsPongMessage {
		return errors.New("websocket: bad control opcode")
	}
	if len(payload) > 125 {
		return errors.New("websocket: control frame too large")
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed && op != wsCloseMessage {
		return errors.New("websocket: closed")
	}
	return s.writeFrameLocked(op, payload, false, deadline)
}

func (s *wsSocket) writeFrameLocked(op int, payload []byte, rsv1 bool, deadline time.Time) error {
	if len(payload) > maxWSMessage {
		return errors.New("websocket: message too large")
	}
	b0 := byte(op) | 0x80
	if rsv1 {
		b0 |= 0x40
	}
	n := len(payload)
	var hdr []byte
	switch {
	case n < 126:
		hdr = []byte{b0, 0x80 | byte(n)}
	case n <= 0xffff:
		hdr = []byte{b0, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0] = b0
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	frame := make([]byte, len(hdr)+4+n)
	copy(frame, hdr)
	copy(frame[len(hdr):], key[:])
	copy(frame[len(hdr)+4:], payload)
	mask := frame[len(hdr)+4:]
	for i := range mask {
		mask[i] ^= key[i&3]
	}
	if err := s.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	_, err := s.conn.Write(frame)
	return err
}

func (s *wsSocket) readFrame() (fin bool, op int, rsv1 bool, payload []byte, err error) {
	hdr, err := s.readN(2)
	if err != nil {
		return
	}
	b0, b1 := hdr[0], hdr[1]
	if b0&0x30 != 0 {
		err = errors.New("websocket: rsv2 or rsv3 set")
		return
	}
	fin = b0&0x80 != 0
	rsv1 = b0&0x40 != 0
	op = int(b0 & 0x0f)
	if b1&0x80 != 0 {
		err = errors.New("websocket: frame from server is masked")
		return
	}
	n := int64(b1 & 0x7f)
	switch n {
	case 126:
		b, readErr := s.readN(2)
		if readErr != nil {
			err = readErr
			return
		}
		n = int64(binary.BigEndian.Uint16(b))
	case 127:
		b, readErr := s.readN(8)
		if readErr != nil {
			err = readErr
			return
		}
		u := binary.BigEndian.Uint64(b)
		if u > uint64(maxWSMessage) {
			err = errors.New("websocket: frame too large")
			return
		}
		n = int64(u)
	}
	if op == wsCloseMessage || op == wsPingMessage || op == wsPongMessage {
		if !fin || n > 125 {
			err = errors.New("websocket: bad control frame")
			return
		}
	}
	if n > maxWSMessage {
		err = errors.New("websocket: frame too large")
		return
	}
	payload, err = s.readN(int(n))
	return
}

func (s *wsSocket) readN(n int) ([]byte, error) {
	if n == 0 {
		return []byte{}, nil
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(s.br, buf)
	return buf, err
}

func (s *wsSocket) deflate(payload []byte) ([]byte, error) {
	if s.clientNoCtx {
		tw := &tailWriter{}
		var buf bytes.Buffer
		tw.reset(&buf)
		fw, err := flate.NewWriter(tw, flate.BestSpeed)
		if err != nil {
			return nil, err
		}
		return finishDeflate(fw, tw, &buf, payload)
	}
	if s.fw == nil {
		s.tw = &tailWriter{}
		s.tw.reset(io.Discard)
		fw, err := flate.NewWriter(s.tw, flate.BestSpeed)
		if err != nil {
			return nil, err
		}
		s.fw = fw
	}
	var buf bytes.Buffer
	s.tw.reset(&buf)
	return finishDeflate(s.fw, s.tw, &buf, payload)
}

func finishDeflate(fw *flate.Writer, tw *tailWriter, buf *bytes.Buffer, payload []byte) ([]byte, error) {
	if _, err := fw.Write(payload); err != nil {
		return nil, err
	}
	if err := fw.Flush(); err != nil {
		return nil, err
	}
	if tw.n != 4 || tw.hold != [4]byte{0, 0, 0xff, 0xff} {
		return nil, errors.New("websocket: bad deflate sync tail")
	}
	tw.n = 0
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out, nil
}

func (s *wsSocket) inflate(payload []byte) ([]byte, error) {
	if s.serverNoCtx {
		return inflateNoContext(payload)
	}
	if s.dec == nil {
		return nil, errors.New("websocket: deflate reader is not initialized")
	}
	return s.dec.inflate(payload)
}

func inflateNoContext(payload []byte) ([]byte, error) {
	// The empty stored block finishes the message. The final block gives
	// flate.Reader a clean EOF so the reader can be discarded.
	src := io.MultiReader(bytes.NewReader(payload), strings.NewReader("\x00\x00\xff\xff\x01\x00\x00\xff\xff"))
	fr := flate.NewReader(src)
	defer fr.Close()
	return io.ReadAll(fr)
}

// tailWriter keeps the last four bytes so a sync flush can be removed.
type tailWriter struct {
	dst  io.Writer
	hold [4]byte
	n    int
}

func (t *tailWriter) reset(dst io.Writer) {
	t.dst = dst
	t.n = 0
}

func (t *tailWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	combined := p
	if t.n > 0 {
		combined = make([]byte, 0, t.n+len(p))
		combined = append(combined, t.hold[:t.n]...)
		combined = append(combined, p...)
	}
	if len(combined) <= 4 {
		copy(t.hold[:], combined)
		t.n = len(combined)
		return len(p), nil
	}
	if _, err := t.dst.Write(combined[:len(combined)-4]); err != nil {
		return 0, err
	}
	copy(t.hold[:], combined[len(combined)-4:])
	t.n = 4
	return len(p), nil
}

// contextDecompressor keeps one raw deflate stream across messages.
// Each message is the compressed payload plus the 00 00 ff ff sync tail.
type contextDecompressor struct {
	once sync.Once
	fr   io.Reader

	mu      sync.Mutex
	cond    *sync.Cond
	in      []byte
	out     []byte
	waiting bool
	closed  bool
	inflErr error
}

func newContextDecompressor() *contextDecompressor {
	d := &contextDecompressor{}
	d.cond = sync.NewCond(&d.mu)
	return d
}

func (d *contextDecompressor) start() {
	d.once.Do(func() {
		d.fr = flate.NewReader(&inflateFeeder{d: d})
		go d.loop()
	})
}

func (d *contextDecompressor) loop() {
	buf := make([]byte, 32*1024)
	for {
		n, err := d.fr.Read(buf)
		d.mu.Lock()
		if n > 0 {
			d.out = append(d.out, buf[:n]...)
		}
		if err != nil {
			if d.inflErr == nil {
				d.inflErr = err
			}
			d.cond.Broadcast()
			d.mu.Unlock()
			return
		}
		d.cond.Broadcast()
		d.mu.Unlock()
	}
}

func (d *contextDecompressor) inflate(payload []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, io.ErrClosedPipe
	}
	d.start()
	d.in = append(d.in, payload...)
	d.in = append(d.in, 0x00, 0x00, 0xff, 0xff)
	d.cond.Broadcast()

	var out []byte
	for {
		if len(d.out) > 0 {
			out = append(out, d.out...)
			d.out = d.out[:0]
			continue
		}
		if d.closed {
			return nil, io.ErrClosedPipe
		}
		if d.inflErr != nil {
			return nil, d.inflErr
		}
		if len(d.in) == 0 && d.waiting {
			return out, nil
		}
		d.cond.Wait()
	}
}

func (d *contextDecompressor) shutdown() {
	d.mu.Lock()
	d.closed = true
	d.cond.Broadcast()
	d.mu.Unlock()
}

type inflateFeeder struct{ d *contextDecompressor }

func (f *inflateFeeder) Read(p []byte) (int, error) {
	d := f.d
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(d.in) == 0 && !d.closed && d.inflErr == nil {
		d.waiting = true
		d.cond.Broadcast()
		d.cond.Wait()
	}
	d.waiting = false
	if len(d.in) == 0 {
		return 0, io.EOF
	}
	n := copy(p, d.in)
	if n == len(d.in) {
		d.in = nil
	} else {
		rest := make([]byte, len(d.in)-n)
		copy(rest, d.in[n:])
		d.in = rest
	}
	return n, nil
}

func (f *inflateFeeder) ReadByte() (byte, error) {
	var b [1]byte
	_, err := f.Read(b[:])
	return b[0], err
}

func parsePermessageDeflate(header string) (ok, serverNoContext, clientNoContext bool) {
	for _, part := range strings.Split(header, ",") {
		params := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(params[0]), "permessage-deflate") {
			continue
		}
		ok = true
		for _, p := range params[1:] {
			p = strings.ToLower(strings.TrimSpace(p))
			switch {
			case strings.HasPrefix(p, "server_no_context_takeover"):
				serverNoContext = true
			case strings.HasPrefix(p, "client_no_context_takeover"):
				clientNoContext = true
			}
		}
		return
	}
	return
}

func headerHasToken(h http.Header, name, want string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

func wsChallengeKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

func wsAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
