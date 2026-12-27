package herdrcore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Binary multiplexed frame constants after `hello {"framed": true}`.
// Wire header: [channel: uint32 LE][kind: uint8][length: uint32 LE] (9 bytes).
const (
	FrameHeaderSize = 9
	MaxFrameSize    = 16 << 20 // 16 MiB maximum frame payload
	maxInputChunk   = 64 << 10 // 64 KiB chunking for large terminal writes

	FrameData           uint8 = 0
	FrameCredit         uint8 = 1
	FrameClose          uint8 = 2
	FrameResize         uint8 = 3
	FrameFocus          uint8 = 4
	FrameFacts          uint8 = 5
	FrameAutomaticInput uint8 = 6

	reconnectMinBackoff = 25 * time.Millisecond
	reconnectMaxBackoff = 250 * time.Millisecond
	reconnectWindow     = 5 * time.Second
)

const (
	maxRetainedReadBufCap = 64 << 10
	stashedFrameOverhead  = 64
	maxStashedOpenBytes   = MaxFrameSize + stashedFrameOverhead
	maxReapPending        = 256
	reapPendingTTL        = 2 * time.Minute
)

var (
	frameDataPool1K  = sync.Pool{New: func() any { b := make([]byte, 1<<10); return &b }}
	frameDataPool4K  = sync.Pool{New: func() any { b := make([]byte, 4<<10); return &b }}
	frameDataPool16K = sync.Pool{New: func() any { b := make([]byte, 16<<10); return &b }}
	frameDataPool64K = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}
)

func getFrameDataBuf(n int) ([]byte, *[]byte) {
	var p *sync.Pool
	switch {
	case n <= 1<<10:
		p = &frameDataPool1K
	case n <= 4<<10:
		p = &frameDataPool4K
	case n <= 16<<10:
		p = &frameDataPool16K
	case n <= 64<<10:
		p = &frameDataPool64K
	default:
		return make([]byte, n), nil
	}
	bp := p.Get().(*[]byte)
	return (*bp)[:n], bp
}

func putFrameDataBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	c := cap(*bp)
	*bp = (*bp)[:c]
	switch c {
	case 1 << 10:
		frameDataPool1K.Put(bp)
	case 4 << 10:
		frameDataPool4K.Put(bp)
	case 16 << 10:
		frameDataPool16K.Put(bp)
	case 64 << 10:
		frameDataPool64K.Put(bp)
	}
}

type rawFrame struct {
	channel uint32
	kind    uint8
	payload []byte
	poolBuf *[]byte
}

func (f rawFrame) stashSize() int {
	// The entire pool bucket stays live until the open completes.
	return cap(f.payload) + stashedFrameOverhead
}

type channelSink interface {
	deliver(f rawFrame)
	disconnect(err error)
}

type pendingRPC struct {
	ch          chan rpcEnvelope
	reap        bool
	abandonedAt time.Time
}

type framedConn struct {
	conn   net.Conn
	br     *bufio.Reader
	hello  HelloResult
	seq    *atomic.Int64
	closed atomic.Bool
	done   chan struct{}

	writeSlot   chan struct{}
	writeInline [FrameHeaderSize + 256]byte
	writeBufs   [2][]byte
	writeVec    net.Buffers

	pendingMu sync.Mutex
	pending   map[string]*pendingRPC

	mu           sync.Mutex
	pendingOpens int
	stashedBytes int
	stashed      map[uint32][]rawFrame // nil entry means this open exceeded the buffer limit
	channels     map[uint32]channelSink
	closeErr     error

	onDisconnect func(*framedConn, error)
}

func newFramedConn(conn net.Conn, br *bufio.Reader, hello HelloResult, seq *atomic.Int64, onDisconnect func(*framedConn, error)) *framedConn {
	fc := &framedConn{
		conn:         conn,
		br:           br,
		hello:        hello,
		seq:          seq,
		done:         make(chan struct{}),
		writeSlot:    make(chan struct{}, 1),
		pending:      map[string]*pendingRPC{},
		stashed:      map[uint32][]rawFrame{},
		channels:     map[uint32]channelSink{},
		onDisconnect: onDisconnect,
	}
	go fc.readLoop()
	return fc
}

func (fc *framedConn) writeFrame(channel uint32, kind uint8, payload []byte) error {
	return fc.writeFrameContext(context.Background(), channel, kind, payload, nil)
}

func (fc *framedConn) writeFrameContext(ctx context.Context, channel uint32, kind uint8, payload []byte, expected channelSink) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("herdr-core frame payload %d exceeds max %d", len(payload), MaxFrameSize)
	}
	if fc.closed.Load() {
		return fc.errOrDisconnected()
	}

	select {
	case fc.writeSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-fc.done:
		return fc.errOrDisconnected()
	}
	defer func() { <-fc.writeSlot }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if fc.closed.Load() {
		return fc.errOrDisconnected()
	}

	// Recheck ownership after waiting for the shared slot. Detach and
	// abandoned opens send CLOSE only while the channel is unregistered.
	if expected != nil || kind == FrameClose {
		fc.mu.Lock()
		current := fc.channels[channel] == expected
		fc.mu.Unlock()
		if !current {
			if kind == FrameClose {
				return nil
			}
			return ErrDisconnected
		}
	}

	// Bound the shared write slot even for channel frames and long-running RPCs.
	// Each writer replaces this deadline under the slot, leaving reads alone.
	if err := fc.conn.SetWriteDeadline(time.Now().Add(defaultCallTimeout)); err != nil {
		fc.shutdown(fmt.Errorf("%w: set frame write deadline: %w", ErrDisconnected, err))
		return fc.errOrDisconnected()
	}
	if ctx.Done() != nil {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = fc.conn.SetWriteDeadline(time.Unix(1, 0))
			close(done)
		})
		defer func() {
			// A running callback must finish before the next writer sets its deadline.
			if !stop() {
				<-done
			}
		}()
	}

	binary.LittleEndian.PutUint32(fc.writeInline[0:4], channel)
	fc.writeInline[4] = kind
	binary.LittleEndian.PutUint32(fc.writeInline[5:9], uint32(len(payload)))

	var written int64
	var err error
	const inlinePayloadMax = 256
	if len(payload) <= inlinePayloadMax {
		// Pack header + small payload (CREDIT, RESIZE, FOCUS, keystrokes, short RPC)
		// into the embedded inline buffer to halve write syscalls with zero allocs.
		copy(fc.writeInline[FrameHeaderSize:], payload)
		n, writeErr := fc.conn.Write(fc.writeInline[:FrameHeaderSize+len(payload)])
		written, err = int64(n), writeErr
	} else {
		fc.writeBufs[0] = fc.writeInline[:FrameHeaderSize]
		fc.writeBufs[1] = payload
		fc.writeVec = fc.writeBufs[:]
		written, err = fc.writeVec.WriteTo(fc.conn)
		fc.writeBufs[0] = nil
		fc.writeBufs[1] = nil
		fc.writeVec = nil
	}
	if err != nil {
		// A failed write may have put part of the frame on the wire.
		fc.shutdown(fmt.Errorf("%w: write frame: %w", ErrDisconnected, err))
		if channel != 0 && (kind == FrameData || kind == FrameAutomaticInput) && written == int64(FrameHeaderSize+len(payload)) {
			// The peer can execute a complete frame. Only this sender has
			// an ambiguous result; other waiters can reconnect as usual.
			return fmt.Errorf("%w: %v", ErrInputUncertain, err)
		}
		return fc.errOrDisconnected()
	}
	return nil
}

func (fc *framedConn) errOrDisconnected() error {
	fc.mu.Lock()
	err := fc.closeErr
	fc.mu.Unlock()
	if err != nil {
		return err
	}
	return ErrDisconnected
}

func (fc *framedConn) readLoop() {
	for {
		var hdr [FrameHeaderSize]byte
		if _, err := io.ReadFull(fc.br, hdr[:]); err != nil {
			fc.shutdown(fmt.Errorf("%w: read frame header: %v", ErrDisconnected, err))
			return
		}
		channel := binary.LittleEndian.Uint32(hdr[0:4])
		kind := hdr[4]
		length := binary.LittleEndian.Uint32(hdr[5:9])
		if length > MaxFrameSize {
			fc.shutdown(fmt.Errorf("herdr-core frame of %d bytes exceeds %d", length, MaxFrameSize))
			return
		}
		var payload []byte
		var poolBuf *[]byte
		if length > 0 {
			if channel != 0 && kind == FrameData {
				payload, poolBuf = getFrameDataBuf(int(length))
			} else {
				payload = make([]byte, length)
			}
			if _, err := io.ReadFull(fc.br, payload); err != nil {
				putFrameDataBuf(poolBuf)
				fc.shutdown(fmt.Errorf("%w: read frame payload: %v", ErrDisconnected, err))
				return
			}
		}
		fc.dispatch(rawFrame{channel: channel, kind: kind, payload: payload, poolBuf: poolBuf})
	}
}

func (fc *framedConn) dispatch(f rawFrame) {
	if f.channel == 0 {
		if f.kind != FrameData {
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(f.payload, &env); err != nil {
			return
		}
		if env.Method != "" {
			return
		}
		rawID := string(bytes.TrimSpace(env.ID))
		fc.pendingMu.Lock()
		waiter := fc.pending[rawID]
		reap := false
		if waiter != nil {
			reap = waiter.reap
			delete(fc.pending, rawID)
			if !reap {
				waiter.ch <- env
			}
		}
		fc.pendingMu.Unlock()
		if waiter != nil && reap {
			go fc.reapOpenedChannel(env)
		}
		return
	}

	fc.mu.Lock()
	sink := fc.channels[f.channel]
	if sink == nil && fc.pendingOpens > 0 {
		// RESIZE/DATA can precede the RPC reply. Never install a stream
		// with missing bytes: the peer would wait forever for their credit.
		early, seen := fc.stashed[f.channel]
		switch need := f.stashSize(); {
		case seen && early == nil:
			// Keep dropping frames for this failed open until its reply.
		case fc.stashedBytes+need <= maxStashedOpenBytes:
			fc.stashed[f.channel] = append(early, f)
			fc.stashedBytes += need
			fc.mu.Unlock()
			return
		case !seen && len(fc.stashed) >= fc.pendingOpens+maxReapPending:
			// Bound rejected IDs too. Cancelled opens can still have late frames.
			fc.mu.Unlock()
			putFrameDataBuf(f.poolBuf)
			fc.shutdown(fmt.Errorf("%w: too many unclaimed channels during open", ErrDisconnected))
			return
		default:
			frames, _ := fc.takeStashedLocked(f.channel)
			for _, old := range frames {
				putFrameDataBuf(old.poolBuf)
			}
			fc.stashed[f.channel] = nil
		}
	}
	if sink != nil && f.kind == FrameClose {
		delete(fc.channels, f.channel)
	}
	fc.mu.Unlock()

	if sink != nil {
		sink.deliver(f)
	} else {
		putFrameDataBuf(f.poolBuf)
	}
}

func (fc *framedConn) takeStashedLocked(ch uint32) (frames []rawFrame, overflow bool) {
	frames, seen := fc.stashed[ch]
	delete(fc.stashed, ch)
	for _, f := range frames {
		fc.stashedBytes -= f.stashSize()
	}
	return frames, seen && frames == nil
}

func (fc *framedConn) clearStashedLocked() {
	for _, frames := range fc.stashed {
		for _, f := range frames {
			putFrameDataBuf(f.poolBuf)
		}
	}
	clear(fc.stashed)
	fc.stashedBytes = 0
}

func (fc *framedConn) reapOpenedChannel(env rpcEnvelope) {
	var chRes struct {
		Channel *uint32 `json:"channel"`
	}
	if env.Error != nil || len(env.Result) == 0 || json.Unmarshal(env.Result, &chRes) != nil || chRes.Channel == nil || *chRes.Channel == 0 {
		return
	}
	ch := *chRes.Channel
	fc.mu.Lock()
	early, _ := fc.takeStashedLocked(ch)
	fc.mu.Unlock()
	closedInEarly := false
	for _, ef := range early {
		putFrameDataBuf(ef.poolBuf)
		if ef.kind == FrameClose {
			closedInEarly = true
		}
	}
	if !closedInEarly && !fc.closed.Load() {
		_ = fc.writeFrame(ch, FrameClose, nil)
	}
}

func (fc *framedConn) shutdown(err error) {
	if !fc.closed.CompareAndSwap(false, true) {
		return
	}
	if err == nil {
		err = ErrDisconnected
	}
	_ = fc.conn.Close()

	fc.mu.Lock()
	fc.closeErr = err
	sinks := make([]channelSink, 0, len(fc.channels))
	for ch, s := range fc.channels {
		sinks = append(sinks, s)
		delete(fc.channels, ch)
	}
	// A confirmed open can still be installing. Its caller owns the early
	// frames until it installs the channel or the last pending open returns.
	if fc.pendingOpens == 0 {
		fc.clearStashedLocked()
	}
	fc.mu.Unlock()

	fc.pendingMu.Lock()
	clear(fc.pending)
	fc.pendingMu.Unlock()

	close(fc.done)
	for _, s := range sinks {
		s.disconnect(err)
	}
	if fc.onDisconnect != nil {
		fc.onDisconnect(fc, err)
	}
}

func (fc *framedConn) call(ctx context.Context, timeout time.Duration, method string, params, out any) error {
	_, err := fc.callOpeningChannel(ctx, timeout, method, params, out, nil)
	return err
}

// callOpeningChannel executes a channel-0 RPC while stashing early frames for
// any newly created channel, then invokes install(out) under fc.mu with the
// stashed frames for that channel before new frames can overtake them.
func (fc *framedConn) callOpeningChannel(
	ctx context.Context,
	timeout time.Duration,
	method string,
	params any,
	out any,
	install func() (uint32, func(stashed []rawFrame) channelSink),
) (channelSink, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("herdr-core %s: %w", method, err)
	}
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	id := fc.seq.Add(1)
	idStr := strconv.FormatInt(id, 10)
	req, enc, err := encodeRequest(id, method, params, false)
	if err != nil {
		return nil, err
	}

	waiter := &pendingRPC{ch: make(chan rpcEnvelope, 1)}
	if install != nil {
		fc.mu.Lock()
		if fc.closed.Load() {
			err := fc.closeErr
			fc.mu.Unlock()
			putReqEncoder(enc)
			if err == nil {
				err = ErrDisconnected
			}
			return nil, err
		}
		fc.pendingOpens++
		fc.mu.Unlock()
	}
	fc.pendingMu.Lock()
	if fc.closed.Load() {
		fc.pendingMu.Unlock()
		if install != nil {
			fc.mu.Lock()
			fc.pendingOpens--
			if fc.pendingOpens == 0 {
				fc.clearStashedLocked()
			}
			fc.mu.Unlock()
		}
		putReqEncoder(enc)
		return nil, fc.errOrDisconnected()
	}
	fc.pending[idStr] = waiter
	fc.pendingMu.Unlock()

	cleanupPending := func(markReap bool) {
		now := time.Now()
		fc.pendingMu.Lock()
		if markReap && install != nil && !fc.closed.Load() {
			for k, p := range fc.pending {
				if p.reap && now.Sub(p.abandonedAt) >= reapPendingTTL {
					delete(fc.pending, k)
				}
			}
			if cur := fc.pending[idStr]; cur == waiter && len(fc.pending) <= maxReapPending {
				waiter.reap = true
				waiter.abandonedAt = now
			} else {
				delete(fc.pending, idStr)
			}
		} else {
			delete(fc.pending, idStr)
		}
		fc.pendingMu.Unlock()
		if install != nil {
			fc.mu.Lock()
			fc.pendingOpens--
			if fc.pendingOpens == 0 {
				fc.clearStashedLocked()
			}
			fc.mu.Unlock()
		}
	}

	err = fc.writeFrameContext(cctx, 0, FrameData, req, nil)
	putReqEncoder(enc)
	if err != nil {
		cleanupPending(false)
		if ctxErr := cctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("herdr-core %s: %w", method, ctxErr)
		}
		return nil, err
	}

	var env rpcEnvelope
	select {
	case env = <-waiter.ch:
	case <-fc.done:
		if install == nil {
			cleanupPending(false)
			return nil, fc.errOrDisconnected()
		}
		// Shutdown clears pending RPCs before closing done. A reply already
		// in the waiter can still identify a channel with buffered output.
		select {
		case env = <-waiter.ch:
		default:
			cleanupPending(false)
			return nil, fc.errOrDisconnected()
		}

	case <-cctx.Done():
		cleanupPending(true)
		if install != nil {
			select {
			case env := <-waiter.ch:
				go fc.reapOpenedChannel(env)
			default:
			}
		}
		return nil, fmt.Errorf("herdr-core %s: %w", method, cctx.Err())
	}
	if err := env.decode(out); err != nil {
		cleanupPending(false)
		return nil, err
	}
	if install == nil {
		return nil, nil
	}

	chID, builder := install()
	fc.mu.Lock()
	if chID == 0 || fc.channels[chID] != nil {
		fc.mu.Unlock()
		cleanupPending(false)
		return nil, fmt.Errorf("herdr-core %s: invalid or busy channel %d", method, chID)
	}
	early, overflow := fc.takeStashedLocked(chID)
	fc.pendingOpens--
	if fc.pendingOpens == 0 {
		fc.clearStashedLocked()
	}
	if overflow {
		fc.mu.Unlock()
		// As with a cancelled open, a stalled CLOSE must not hold up Attach.
		go fc.writeFrame(chID, FrameClose, nil)
		return nil, fmt.Errorf("herdr-core %s: early frames exceed buffer limit", method)
	}
	sink := builder(early)
	// If early frames already ended with FrameClose, do not leave channel registered.
	closedInEarly := false
	for _, ef := range early {
		if ef.kind == FrameClose {
			closedInEarly = true
			break
		}
	}
	closedNow := fc.closed.Load()
	if !closedInEarly && !closedNow {
		fc.channels[chID] = sink
	}
	closeErr := fc.closeErr
	fc.mu.Unlock()
	if closedNow && !closedInEarly {
		sink.disconnect(closeErr)
	}
	return sink, nil
}

func (fc *framedConn) detachChannel(ch uint32, expected channelSink) error {
	fc.mu.Lock()
	if fc.channels[ch] != expected {
		fc.mu.Unlock()
		return nil
	}
	delete(fc.channels, ch)
	fc.mu.Unlock()
	return fc.writeFrame(ch, FrameClose, nil)
}

type connectAttempt struct {
	done chan struct{}
	conn *framedConn
	err  error
}

// FramedClient maintains a persistent multiplexed binary framed connection to
// herdr-core and transparently reconnects with fast backoff (25ms..250ms up to 5s)
// across planned hot restarts (`hc update` / `server.restart`).
type FramedClient struct {
	base         *Client
	clientCtx    context.Context
	clientCancel context.CancelFunc

	mu            sync.Mutex
	active        *framedConn
	connecting    *connectAttempt
	everConnected atomic.Bool
	noReconnect   atomic.Bool
	closed        atomic.Bool
	reconnectGen  atomic.Uint64
}

// NewFramedClient creates a persistent multiplexed framed client using opts.
func NewFramedClient(opts ClientOptions) (*FramedClient, error) {
	base, err := NewClient(opts)
	if err != nil {
		return nil, err
	}
	cctx, ccancel := context.WithCancel(context.Background())
	return &FramedClient{base: base, clientCtx: cctx, clientCancel: ccancel}, nil
}

// Connect establishes (or waits for) the underlying framed connection.
func (fc *FramedClient) Connect(ctx context.Context) (*HelloResult, error) {
	conn, err := fc.ensureConn(ctx)
	if err != nil {
		return nil, err
	}
	h := conn.hello
	return &h, nil
}

// ReconnectGeneration increments each time an established framed connection is established.
func (fc *FramedClient) ReconnectGeneration() uint64 {
	return fc.reconnectGen.Load()
}

// DisableReconnect prevents future reconnect/auto-start attempts while keeping
// any already-established active connection open for shutdown RPCs.
func (fc *FramedClient) DisableReconnect() {
	fc.noReconnect.Store(true)
	if fc.clientCancel != nil {
		fc.clientCancel()
	}
}

func (fc *FramedClient) callActive(ctx context.Context, timeout time.Duration, method string, params, out any) error {
	if fc.closed.Load() {
		return net.ErrClosed
	}
	fc.mu.Lock()
	conn := fc.active
	fc.mu.Unlock()
	if conn == nil || conn.closed.Load() {
		return ErrDisconnected
	}
	return conn.call(ctx, timeout, method, params, out)
}

func (fc *FramedClient) ActiveTerminalList(ctx context.Context, params ListParams) (*ListResult, error) {
	var out *ListResult
	if err := fc.callActive(ctx, defaultListTimeout, "terminal.list", params, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("herdr-core terminal.list: missing result")
	}
	return out, nil
}

func (fc *FramedClient) ActiveServerStop(ctx context.Context) (*StopResult, error) {
	var out StopResult
	if err := fc.callActive(ctx, defaultCallTimeout, "server.stop", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Close shuts down the framed client and closes any active connection.
func (fc *FramedClient) Close() error {
	fc.closed.Store(true)
	if fc.clientCancel != nil {
		fc.clientCancel()
	}
	fc.mu.Lock()
	cur := fc.active
	fc.active = nil
	fc.mu.Unlock()
	if cur != nil {
		cur.shutdown(net.ErrClosed)
	}
	return nil
}

func (fc *FramedClient) onConnDisconnect(dead *framedConn, err error) {
	fc.mu.Lock()
	if fc.active == dead {
		fc.active = nil
	}
	shouldBgReconnect := !fc.closed.Load() && !fc.noReconnect.Load() && fc.everConnected.Load() && errors.Is(err, ErrDisconnected)
	fc.mu.Unlock()

	if shouldBgReconnect {
		// Kick off fast background reconnect immediately so callers re-attaching
		// or re-subscribing find the connection ready or already mid-backoff.
		go func() {
			parent := fc.clientCtx
			if parent == nil {
				parent = context.Background()
			}
			rctx, cancel := context.WithTimeout(parent, reconnectWindow)
			defer cancel()
			_, _ = fc.ensureConn(rctx)
		}()
	}
}

func (fc *FramedClient) ensureConn(ctx context.Context) (*framedConn, error) {
	for {
		if fc.closed.Load() {
			return nil, net.ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		fc.mu.Lock()
		if fc.closed.Load() {
			fc.mu.Unlock()
			return nil, net.ErrClosed
		}
		if fc.active != nil && !fc.active.closed.Load() {
			conn := fc.active
			fc.mu.Unlock()
			return conn, nil
		}
		attempt := fc.connecting
		if attempt == nil {
			attempt = &connectAttempt{done: make(chan struct{})}
			fc.connecting = attempt
			wasConnected := fc.everConnected.Load()
			parent := fc.clientCtx
			if parent == nil {
				parent = context.Background()
			}
			go fc.runConnectAttempt(parent, attempt, wasConnected)
		}
		fc.mu.Unlock()

		select {
		case <-attempt.done:
			if fc.closed.Load() {
				return nil, net.ErrClosed
			}
			if attempt.conn != nil && !attempt.conn.closed.Load() {
				return attempt.conn, nil
			}
			fc.mu.Lock()
			active := fc.active
			fc.mu.Unlock()
			if active != nil && !active.closed.Load() {
				return active, nil
			}
			if attempt.err != nil {
				if errors.Is(attempt.err, context.Canceled) {
					continue
				}
				return nil, attempt.err
			}
			continue
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (fc *FramedClient) runConnectAttempt(parent context.Context, attempt *connectAttempt, wasConnected bool) {
	dialTimeout := reconnectWindow + defaultDialTimeout + defaultHelloTimeout
	if fc.base != nil && fc.base.AutoStart {
		dialTimeout = defaultStartTimeout + reconnectWindow + defaultHelloTimeout
	}
	dialCtx, cancel := context.WithTimeout(parent, dialTimeout)
	defer cancel()

	conn, err := fc.dialFramedWithResilience(dialCtx, wasConnected)

	fc.mu.Lock()
	closedAfterDial := fc.closed.Load()
	if closedAfterDial {
		err = net.ErrClosed
	} else if err == nil {
		fc.active = conn
		fc.everConnected.Store(true)
		fc.reconnectGen.Add(1)
	}
	attempt.conn = conn
	attempt.err = err
	if fc.connecting == attempt {
		fc.connecting = nil
	}
	close(attempt.done)
	fc.mu.Unlock()

	if closedAfterDial && conn != nil {
		conn.shutdown(net.ErrClosed)
	}
}

func (fc *FramedClient) dialFramedWithResilience(ctx context.Context, wasConnected bool) (*framedConn, error) {
	if !wasConnected {
		rawConn, br, helloRes, err := fc.base.dialAndHandshake(ctx, true, fc.base.AutoStart)
		if err == nil {
			return newFramedConn(rawConn, br, *helloRes, &fc.base.seq, fc.onConnDisconnect), nil
		}
		// A stopping core can drop or reject the initial hello. No command has
		// been sent yet, so the same bounded reconnect loop is safe here.
		if !fc.base.AutoStart || !retryFramedRequest(ctx, err) {
			return nil, err
		}
	}

	// Poll with fast backoff 25ms..250ms up to 5s to let a replacement core
	// come up cleanly. Never spawn a duplicate server while busy.
	deadline := time.Now().Add(reconnectWindow)
	backoff := reconnectMinBackoff
	startedFallback := false
	start := time.Now()
	var lastErr error

	for {
		rawConn, br, helloRes, err := fc.base.dialAndHandshake(ctx, true, false)
		if err == nil {
			return newFramedConn(rawConn, br, *helloRes, &fc.base.seq, fc.onConnDisconnect), nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrBusy) {
			return nil, err
		}
		var rpcErr *Error
		if errors.As(err, &rpcErr) && rpcErr.Kind != "unavailable" {
			return nil, err
		}
		// If AutoStart is enabled and the socket stayed absent past the typical
		// hot-restart handoff window, allow one serialized EnsureServer.
		if fc.base.AutoStart && !startedFallback && errors.Is(err, ErrNoSocket) && time.Since(start) >= 400*time.Millisecond {
			startedFallback = true
			_ = fc.base.EnsureServer(ctx)
			continue
		}
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		sleep := backoff
		if rem := time.Until(deadline); sleep > rem {
			sleep = rem
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > reconnectMaxBackoff {
			backoff = reconnectMaxBackoff
		}
	}
}

func isIdempotentRPC(method string) bool {
	switch method {
	case "hello", "server.status", "terminal.list", "terminal.get", "terminal.read", "doc.get":
		return true
	default:
		return false
	}
}

// A core in handoff can reject a request as unavailable on an otherwise
// healthy connection. Retry only hello, reads and channel opens.
func retryFramedRequest(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, ErrDisconnected) {
		return true
	}
	if !IsKind(err, "unavailable") {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(reconnectMinBackoff):
		return true
	}
}

// Call executes one JSON-RPC 2.0 request over channel 0 of the framed connection.
func (fc *FramedClient) Call(ctx context.Context, timeout time.Duration, method string, params, out any) error {
	conn, err := fc.ensureConn(ctx)
	if err != nil {
		return err
	}
	err = conn.call(ctx, timeout, method, params, out)
	if err != nil && isIdempotentRPC(method) && retryFramedRequest(ctx, err) {
		conn2, rerr := fc.ensureConn(ctx)
		if rerr != nil {
			return rerr
		}
		return conn2.call(ctx, timeout, method, params, out)
	}
	return err
}

// ServerStatus calls server.status on channel 0.
func (fc *FramedClient) ServerStatus(ctx context.Context) (*StatusResult, error) {
	var out StatusResult
	if err := fc.Call(ctx, defaultCallTimeout, "server.status", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ServerRestart calls server.restart on channel 0.
func (fc *FramedClient) ServerRestart(ctx context.Context, environment map[string]string) (*StopResult, error) {
	var out StopResult
	if err := fc.Call(ctx, defaultCallTimeout, "server.restart", serverRestartParam{Environment: environment}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HotRestart delegates to the underlying Client's zero-drop HotRestart; the
// FramedClient will automatically reconnect on its next operation (or in background).
func (fc *FramedClient) HotRestart(ctx context.Context, newBin string) (bool, error) {
	return fc.base.HotRestart(ctx, newBin)
}

// ServerStop calls server.stop on channel 0.
func (fc *FramedClient) ServerStop(ctx context.Context) (*StopResult, error) {
	var out StopResult
	if err := fc.Call(ctx, defaultCallTimeout, "server.stop", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRun calls terminal.run on channel 0.
func (fc *FramedClient) TerminalRun(ctx context.Context, params RunParams) (*Terminal, error) {
	timeout := defaultRunTimeout
	if params.Wait && params.Timeout != nil && *params.Timeout > 0 {
		timeout = time.Duration(*params.Timeout*float64(time.Second)) + 10*time.Second
	}
	var out Terminal
	if err := fc.Call(ctx, timeout, "terminal.run", params.withInitialSeen(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalList calls terminal.list on channel 0.
func (fc *FramedClient) TerminalList(ctx context.Context, params ListParams) (*ListResult, error) {
	var out ListResult
	if err := fc.Call(ctx, defaultListTimeout, "terminal.list", params, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalGet calls terminal.get on channel 0.
func (fc *FramedClient) TerminalGet(ctx context.Context, terminal string) (*Terminal, error) {
	var out Terminal
	if err := fc.Call(ctx, defaultCallTimeout, "terminal.get", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRead calls terminal.read on channel 0.
func (fc *FramedClient) TerminalRead(ctx context.Context, terminal string, lines int) (*ReadResult, error) {
	if lines < 0 {
		lines = 0
	}
	var out ReadResult
	if err := fc.Call(ctx, defaultCallTimeout, "terminal.read", terminalReadParam{Terminal: terminal, Lines: lines}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalLabel calls terminal.label on channel 0.
func (fc *FramedClient) TerminalLabel(ctx context.Context, terminal string, labels map[string]string) (*Terminal, error) {
	if labels == nil {
		labels = emptyStringMap
	}
	var out Terminal
	if err := fc.Call(ctx, defaultCallTimeout, "terminal.label", terminalLabelParam{Terminal: terminal, Labels: labels}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalKill calls terminal.kill on channel 0.
func (fc *FramedClient) TerminalKill(ctx context.Context, terminal string) (*Terminal, error) {
	var out Terminal
	if err := fc.Call(ctx, defaultKillTimeout, "terminal.kill", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TerminalRm calls terminal.rm on channel 0.
func (fc *FramedClient) TerminalRm(ctx context.Context, terminal string) (*RemoveResult, error) {
	var out RemoveResult
	if err := fc.Call(ctx, defaultCallTimeout, "terminal.rm", terminalParam{Terminal: terminal}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DocGet calls doc.get on channel 0.
func (fc *FramedClient) DocGet(ctx context.Context, name string) (*DocGetResult, error) {
	var out DocGetResult
	if err := fc.Call(ctx, defaultListTimeout, "doc.get", docGetParam{Name: name}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DocSet calls doc.set on channel 0.
func (fc *FramedClient) DocSet(ctx context.Context, name string, value any, version uint64) (*DocSetResult, error) {
	var out DocSetResult
	if err := fc.Call(ctx, defaultCallTimeout, "doc.set", docSetParam{Name: name, Value: value, Version: version}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AttachEvent represents one server-to-client frame on an attached terminal channel.
type AttachEvent struct {
	Kind    uint8
	Data    []byte          // Kind == FrameData
	Cols    uint16          // Kind == FrameResize
	Rows    uint16          // Kind == FrameResize
	Facts   json.RawMessage // Kind == FrameFacts
	Close   *CloseInfo      // Kind == FrameClose
	poolBuf *[]byte
}

// Release returns any pooled FrameData backing buffer owned by ev.
// It is idempotent; callers must not access ev.Data after calling Release.
func (ev *AttachEvent) Release() {
	if ev == nil || ev.poolBuf == nil {
		return
	}
	bp := ev.poolBuf
	ev.poolBuf = nil
	ev.Data = nil
	putFrameDataBuf(bp)
}

// Attachment is a multiplexed terminal.attach channel.
type Attachment struct {
	Result AttachResult

	conn         *framedConn
	manualCredit bool
	observe      bool

	mu        sync.Mutex
	queue     []AttachEvent
	queueHead int
	readBuf   []byte
	readOff   int
	notify    chan struct{}
	ended     bool // no more delivery after peer CLOSE or local detach
	closed    bool // local Close also discards unread bytes
	discErr   error
}

func (a *Attachment) queueLenLocked() int {
	return len(a.queue) - a.queueHead
}

func (a *Attachment) popQueueLocked() AttachEvent {
	ev := a.queue[a.queueHead]
	a.queue[a.queueHead] = AttachEvent{}
	a.queueHead++
	if a.queueHead == len(a.queue) {
		a.queue = a.queue[:0]
		a.queueHead = 0
	} else if a.queueHead >= 64 && a.queueHead*2 >= len(a.queue) {
		n := copy(a.queue, a.queue[a.queueHead:])
		clear(a.queue[n:])
		a.queue = a.queue[:n]
		a.queueHead = 0
	}
	return ev
}

// Attach opens a multiplexed terminal stream via terminal.attach, replaying any
// early RESIZE/DATA frames sent before the channel-0 AttachResult arrived.
func (fc *FramedClient) Attach(ctx context.Context, params AttachParams) (*Attachment, error) {
	for attempt := range 2 {
		conn, err := fc.ensureConn(ctx)
		if err != nil {
			return nil, err
		}
		var res AttachResult
		sink, err := conn.callOpeningChannel(ctx, defaultCallTimeout, "terminal.attach", params, &res, func() (uint32, func(stashed []rawFrame) channelSink) {
			return res.Channel, func(stashed []rawFrame) channelSink {
				att := &Attachment{
					Result:       res,
					conn:         conn,
					manualCredit: params.ManualCredit,
					observe:      params.Observe,
					notify:       make(chan struct{}, 1),
				}
				for _, f := range stashed {
					att.deliver(f)
				}
				return att
			}
		})
		if err != nil {
			if attempt == 0 && retryFramedRequest(ctx, err) {
				continue
			}
			return nil, err
		}
		return sink.(*Attachment), nil
	}
	return nil, ErrDisconnected
}

func (a *Attachment) deliver(f rawFrame) {
	ev, ok := decodeAttachFrame(f)
	if !ok {
		putFrameDataBuf(f.poolBuf)
		return
	}
	a.mu.Lock()
	if a.ended {
		a.mu.Unlock()
		ev.Release()
		return
	}
	a.queue = append(a.queue, ev)
	if ev.Kind == FrameClose {
		a.ended = true
	}
	a.signalLocked()
	a.mu.Unlock()
}

func decodeAttachFrame(f rawFrame) (AttachEvent, bool) {
	switch f.kind {
	case FrameData:
		return AttachEvent{Kind: FrameData, Data: f.payload, poolBuf: f.poolBuf}, true
	case FrameResize:
		if len(f.payload) < 4 {
			return AttachEvent{}, false
		}
		return AttachEvent{
			Kind: FrameResize,
			Cols: binary.LittleEndian.Uint16(f.payload[0:2]),
			Rows: binary.LittleEndian.Uint16(f.payload[2:4]),
		}, true
	case FrameFacts:
		return AttachEvent{Kind: FrameFacts, Facts: json.RawMessage(f.payload)}, true
	case FrameClose:
		var info CloseInfo
		if len(f.payload) > 0 {
			_ = json.Unmarshal(f.payload, &info)
		}
		return AttachEvent{Kind: FrameClose, Close: &info}, true
	default:
		return AttachEvent{}, false
	}
}

func (a *Attachment) disconnect(err error) {
	a.mu.Lock()
	if !a.ended && a.discErr == nil {
		if err == nil {
			err = ErrDisconnected
		}
		a.discErr = err
		a.signalLocked()
	}
	a.mu.Unlock()
}

func (a *Attachment) signalLocked() {
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

// Next returns the next AttachEvent in exact wire order. Unless ManualCredit was
// set on AttachParams, Next automatically sends a CREDIT(kind=1, uint32 LE) frame
// for consumed FrameData bytes. After a FrameClose event is returned, subsequent
// calls return io.EOF; if the framed connection drops mid-stream, Next returns
// ErrDisconnected once queued frames are drained.
func (a *Attachment) Next(ctx context.Context) (AttachEvent, error) {
	ev, err := a.NextWithManualCredit(ctx)
	if ev.Kind == FrameData && len(ev.Data) > 0 && !a.manualCredit {
		_ = a.Credit(uint32(len(ev.Data)))
	}
	return ev, err
}

// Read implements io.Reader over DATA(kind=0) bytes, sending CREDIT(kind=1)
// strictly as bytes are copied into p. Control frames (RESIZE/FACTS) are skipped,
// and server FrameClose terminates Read with io.EOF.
func (a *Attachment) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		a.mu.Lock()
		if a.readOff < len(a.readBuf) {
			n := copy(p, a.readBuf[a.readOff:])
			a.readOff += n
			if a.readOff == len(a.readBuf) {
				if cap(a.readBuf) > maxRetainedReadBufCap {
					a.readBuf = nil
				} else {
					a.readBuf = a.readBuf[:0]
				}
				a.readOff = 0
			}
			a.mu.Unlock()
			if n > 0 && !a.manualCredit {
				_ = a.Credit(uint32(n))
			}
			return n, nil
		}
		a.mu.Unlock()

		ev, err := a.NextWithManualCredit(context.Background())
		if err != nil {
			return 0, err
		}
		switch ev.Kind {
		case FrameData:
			if len(ev.Data) == 0 {
				ev.Release()
				continue
			}
			n := copy(p, ev.Data)
			if n < len(ev.Data) {
				a.mu.Lock()
				// Close may have cleared the reader while we copied the prefix.
				if !a.closed {
					a.readBuf = append(a.readBuf[:0], ev.Data[n:]...)
					a.readOff = 0
				}
				a.mu.Unlock()
			}
			ev.Release()
			if n > 0 && !a.manualCredit {
				_ = a.Credit(uint32(n))
			}
			return n, nil
		case FrameClose:
			return 0, io.EOF
		}
	}
}

// HasQueued reports whether at least one event is currently buffered in memory.
func (a *Attachment) HasQueued() bool {
	a.mu.Lock()
	has := a.queueLenLocked() > 0
	a.mu.Unlock()
	return has
}

// DrainDataInto copies one or more already-queued FrameData payloads into dst
// under a single a.mu lock, stopping before any non-FrameData event
// (RESIZE/FACTS/CLOSE) or when dst is full. Any remainder of a partially copied
// frame is appended onto overflowBuf[:0] and returned as overflow. Pooled
// FrameData buffers are released after unlocking a.mu.
func (a *Attachment) DrainDataInto(dst, overflowBuf []byte) (n int, overflow []byte) {
	if len(dst) == 0 {
		return 0, nil
	}
	var stackRelease [16]*[]byte
	release := stackRelease[:0]

	a.mu.Lock()
	for n < len(dst) && a.queueLenLocked() > 0 && a.queue[a.queueHead].Kind == FrameData {
		ev := a.popQueueLocked()
		if len(ev.Data) > 0 {
			c := copy(dst[n:], ev.Data)
			n += c
			if c < len(ev.Data) {
				overflow = append(overflowBuf[:0], ev.Data[c:]...)
			}
		}
		if ev.poolBuf != nil {
			release = append(release, ev.poolBuf)
		}
		if overflow != nil {
			break
		}
	}
	if a.queueLenLocked() > 0 || a.ended || a.discErr != nil {
		a.signalLocked()
	}
	a.mu.Unlock()

	for _, bp := range release {
		putFrameDataBuf(bp)
	}
	return n, overflow
}

// TryNextDataEventWithManualCredit pops the next queued event ONLY if it is a
// FrameData already buffered in memory (never blocking and never overtaking
// RESIZE/FACTS/CLOSE boundaries). Callers may call ev.Release() once done with
// ev.Data to recycle its pooled backing buffer.
func (a *Attachment) TryNextDataEventWithManualCredit() (AttachEvent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queueLenLocked() == 0 || a.queue[a.queueHead].Kind != FrameData {
		return AttachEvent{}, false
	}
	ev := a.popQueueLocked()
	if a.queueLenLocked() > 0 || a.ended || a.discErr != nil {
		a.signalLocked()
	}
	return ev, true
}

// TryNextDataWithManualCredit pops the next queued event ONLY if it is a
// FrameData already buffered in memory (never blocking and never overtaking
// RESIZE/FACTS/CLOSE boundaries).
func (a *Attachment) TryNextDataWithManualCredit() ([]byte, bool) {
	ev, ok := a.TryNextDataEventWithManualCredit()
	if !ok {
		return nil, false
	}
	return ev.Data, true
}

// NextWithManualCredit pops the next AttachEvent without sending automatic credit.
func (a *Attachment) NextWithManualCredit(ctx context.Context) (AttachEvent, error) {
	for {
		a.mu.Lock()
		if a.queueLenLocked() > 0 {
			ev := a.popQueueLocked()
			if a.queueLenLocked() > 0 || a.ended || a.discErr != nil {
				a.signalLocked()
			}
			a.mu.Unlock()
			return ev, nil
		}
		if a.ended {
			a.mu.Unlock()
			return AttachEvent{}, io.EOF
		}
		if a.discErr != nil {
			err := a.discErr
			a.mu.Unlock()
			return AttachEvent{}, err
		}
		a.mu.Unlock()

		select {
		case <-ctx.Done():
			return AttachEvent{}, ctx.Err()
		case <-a.notify:
		}
	}
}

// Credit sends a CREDIT(kind=1, uint32 LE) flow-control frame for n consumed bytes.
func (a *Attachment) Credit(n uint32) error {
	if n == 0 {
		return nil
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], n)
	return a.writeChannel(context.Background(), FrameCredit, buf[:])
}

// ErrInputUncertain means the full input frame was written with an error.
// Replaying it on a new attachment could execute the same command twice.
var ErrInputUncertain = errors.New("herdr-core input delivery uncertain")

// WriteInput writes terminal input bytes:
//   - user == true (human keystrokes/paste): sends DATA(kind=0).
//   - user == false (programmatic/DA/DSR/agent input): sends AUTOMATIC_INPUT(kind=6)
//     when AttachResult.AutomaticInput is true so herdr-core's 60s human draft_wait
//     is never triggered; falls back to DATA(kind=0) otherwise.
func (a *Attachment) WriteInput(data []byte, user bool) error {
	return a.WriteInputContext(context.Background(), data, user)
}

// WriteInputContext also interrupts a queued or stalled frame on cancellation.
func (a *Attachment) WriteInputContext(ctx context.Context, data []byte, user bool) error {
	if len(data) == 0 {
		return nil
	}
	kind := FrameData
	if !user && a.Result.AutomaticInput {
		kind = FrameAutomaticInput
	}
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxInputChunk {
			chunk = data[:maxInputChunk]
		}
		if err := a.writeChannel(ctx, kind, chunk); err != nil {
			if ctx.Err() != nil && !errors.Is(err, ErrInputUncertain) {
				return ctx.Err()
			}
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

// ErrReadOnly means no bytes were sent on a passive attachment.
var ErrReadOnly = errors.New("herdr-core observer is read-only")

func (a *Attachment) writeChannel(ctx context.Context, kind byte, data []byte) error {
	if a.observe && kind != FrameCredit {
		return ErrReadOnly
	}
	return a.conn.writeFrameContext(ctx, a.Result.Channel, kind, data, a)
}

// Resize sends a RESIZE(kind=3, cols uint16 LE, rows uint16 LE) frame.
func (a *Attachment) Resize(cols, rows uint16) error {
	var buf [4]byte
	binary.LittleEndian.PutUint16(buf[0:2], cols)
	binary.LittleEndian.PutUint16(buf[2:4], rows)
	return a.writeChannel(context.Background(), FrameResize, buf[:])
}

// Facts updates this viewer's display without taking size or focus ownership.
func (a *Attachment) Facts(display Display) error {
	payload, err := json.Marshal(display)
	if err != nil {
		return err
	}
	return a.writeChannel(context.Background(), FrameFacts, payload)
}

// Focus sends a FOCUS(kind=4, 1 byte) frame.
func (a *Attachment) Focus(focused bool) error {
	var b byte
	if focused {
		b = 1
	}
	return a.writeChannel(context.Background(), FrameFocus, []byte{b})
}

// Observing reports whether this attachment was opened read-only.
func (a *Attachment) Observing() bool { return a.observe }

// Detach stops delivery but lets Next drain frames received before the
// switch to another channel. A blocked reader wakes even on an idle stream.
func (a *Attachment) Detach() error {
	return a.close(true)
}

// Close detaches this channel and discards any unread data.
func (a *Attachment) Close() error {
	return a.close(false)
}

func (a *Attachment) close(drain bool) error {
	var pending []AttachEvent
	a.mu.Lock()
	detach := !a.ended
	a.ended = true
	if !drain {
		a.closed = true
		pending = a.queue[a.queueHead:]
		a.queue = nil
		a.queueHead = 0
		a.readBuf = nil
		a.readOff = 0
	}
	a.signalLocked()
	a.mu.Unlock()

	for i := range pending {
		pending[i].Release()
	}
	if !detach || a.conn.closed.Load() {
		return nil
	}
	return a.conn.detachChannel(a.Result.Channel, a)
}

// Subscription is a multiplexed events.subscribe stream over a FramedClient.
type Subscription struct {
	Result SubscribeResult

	conn *framedConn
	chID uint32

	mu            sync.Mutex
	buf           bytes.Buffer
	events        []Event
	eventsHead    int
	pendingCredit uint32
	notify        chan struct{}
	closed        bool
	serverDone    bool
	discErr       error
}

func (s *Subscription) eventsLenLocked() int {
	return len(s.events) - s.eventsHead
}

func (s *Subscription) popEventLocked() Event {
	ev := s.events[s.eventsHead]
	s.events[s.eventsHead] = Event{}
	s.eventsHead++
	if s.eventsHead == len(s.events) {
		s.events = s.events[:0]
		s.eventsHead = 0
	} else if s.eventsHead >= 64 && s.eventsHead*2 >= len(s.events) {
		n := copy(s.events, s.events[s.eventsHead:])
		clear(s.events[n:])
		s.events = s.events[:n]
		s.eventsHead = 0
	}
	return ev
}

// Subscribe opens a multiplexed events.subscribe channel on the FramedClient.
func (fc *FramedClient) Subscribe(ctx context.Context, params SubscribeParams) (*Subscription, error) {
	for attempt := range 2 {
		conn, err := fc.ensureConn(ctx)
		if err != nil {
			return nil, err
		}
		var res SubscribeResult
		sink, err := conn.callOpeningChannel(ctx, defaultCallTimeout, "events.subscribe", params, &res, func() (uint32, func(stashed []rawFrame) channelSink) {
			var chID uint32
			if res.Channel != nil {
				chID = *res.Channel
			}
			return chID, func(stashed []rawFrame) channelSink {
				sub := &Subscription{
					Result: res,
					conn:   conn,
					chID:   chID,
					notify: make(chan struct{}, 1),
				}
				for _, f := range stashed {
					sub.deliver(f)
				}
				return sub
			}
		})
		if err != nil {
			if attempt == 0 && retryFramedRequest(ctx, err) {
				continue
			}
			return nil, err
		}
		return sink.(*Subscription), nil
	}
	return nil, ErrDisconnected
}

func (s *Subscription) deliver(f rawFrame) {
	defer putFrameDataBuf(f.poolBuf)
	s.mu.Lock()
	if s.closed || s.serverDone {
		s.mu.Unlock()
		return
	}
	switch f.kind {
	case FrameData:
		s.pendingCredit += uint32(len(f.payload))
		_, _ = s.buf.Write(f.payload)
		for {
			data := s.buf.Bytes()
			nl := bytes.IndexByte(data, '\n')
			if nl < 0 {
				break
			}
			line := bytes.TrimRight(data[:nl], "\r")
			if len(line) > 0 {
				var env rpcEnvelope
				if json.Unmarshal(line, &env) == nil {
					if ev, ok := decodeNotificationEvent(env); ok {
						s.events = append(s.events, ev)
					}
				}
			}
			s.buf.Next(nl + 1)
		}
		if s.buf.Len() == 0 && s.buf.Cap() > maxRetainedReadBufCap {
			s.buf = bytes.Buffer{}
		}
	case FrameClose:
		s.serverDone = true
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

func (s *Subscription) flushCredit(n uint32) {
	if n == 0 || s.chID == 0 || s.conn.closed.Load() {
		return
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], n)
	_ = s.conn.writeFrameContext(context.Background(), s.chID, FrameCredit, buf[:], s)
}

func (s *Subscription) disconnect(err error) {
	s.mu.Lock()
	if !s.closed && !s.serverDone && s.discErr == nil {
		if err == nil {
			err = ErrDisconnected
		}
		s.discErr = err
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
}

// Next returns the next Event on the subscription, io.EOF on server CLOSE, or
// ErrDisconnected if the framed connection dropped (e.g. during a hot restart).
func (s *Subscription) Next(ctx context.Context) (Event, error) {
	for {
		s.mu.Lock()
		credit := s.pendingCredit
		s.pendingCredit = 0
		if s.eventsLenLocked() > 0 {
			ev := s.popEventLocked()
			if s.eventsLenLocked() > 0 || s.serverDone || s.discErr != nil || s.closed {
				select {
				case s.notify <- struct{}{}:
				default:
				}
			}
			s.mu.Unlock()
			s.flushCredit(credit)
			return ev, nil
		}
		if s.closed || s.serverDone {
			s.mu.Unlock()
			return Event{}, io.EOF
		}
		if s.discErr != nil {
			err := s.discErr
			s.mu.Unlock()
			return Event{}, err
		}
		s.mu.Unlock()
		s.flushCredit(credit)

		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-s.notify:
		}
	}
}

// Close closes the subscription channel on the framed connection.
func (s *Subscription) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.buf = bytes.Buffer{}
	s.events = nil
	s.eventsHead = 0
	s.pendingCredit = 0
	alreadyDone := s.serverDone
	select {
	case s.notify <- struct{}{}:
	default:
	}
	s.mu.Unlock()

	if alreadyDone || s.conn.closed.Load() || s.chID == 0 {
		return nil
	}
	return s.conn.detachChannel(s.chID, s)
}
