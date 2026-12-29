package realtime

import (
	"encoding/json"
	"miniverse/backend/internal/telemetry"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait           = 3 * time.Second
	pongWait            = 15 * time.Second
	pingPeriod          = 5 * time.Second
	maxMessageSize      = 65536
	sendQueueCap        = 64
	inputRatePerSec     = 40.0
	inputBurst          = 60.0
	inputFloodDropLimit = 200
	inputDropDecayPerS  = 10.0
)

type tokenBucket struct {
	tokens float64
	burst  float64
	rate   float64
	last   time.Time
}

func newTokenBucket(rate, burst float64) tokenBucket {
	return tokenBucket{tokens: burst, burst: burst, rate: rate, last: time.Now()}
}

func (b *tokenBucket) Allow(now time.Time) bool {
	if b.rate <= 0 || b.burst <= 0 {
		return true
	}
	if b.last.IsZero() {
		b.last = now
		b.tokens = b.burst
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

// ClientConn wraps one WebSocket connection with separated readPump and writePump goroutines.
//
// Concurrency invariants:
//   - Only the Room Actor (or Close) closes sendCh via closeOnce.
//   - TrySend / TrySendRaw never block the Room Actor: if sendCh (cap=64) is full, the slow client is
//     force-closed and dropped so one stalled TCP receiver never stalls room ticks.
//   - writePump is the sole writer to ws.Conn; readPump is the sole reader.
type ClientConn struct {
	PlayerID  string
	Role      string
	ws        *websocket.Conn
	sendCh    chan []byte
	startOnce sync.Once
	closeOnce sync.Once
	drainOnce sync.Once
	closedCh  chan struct{}
	drainCh   chan struct{}
	limiter   tokenBucket
	onInput   func(ClientFrame)
	onClose   func(*ClientConn)
	tel       *telemetry.Recorder
	wg        sync.WaitGroup
}

func NewClientConn(playerID string, ws *websocket.Conn, tel *telemetry.Recorder, onInput func(ClientFrame), onClose func(*ClientConn)) *ClientConn {
	c := NewClientConnWithRole(playerID, "", ws, tel, onInput, onClose)
	c.Start()
	return c
}

func NewClientConnWithRole(playerID, role string, ws *websocket.Conn, tel *telemetry.Recorder, onInput func(ClientFrame), onClose func(*ClientConn)) *ClientConn {
	c := &ClientConn{
		PlayerID: playerID,
		Role:     role,
		ws:       ws,
		sendCh:   make(chan []byte, sendQueueCap),
		closedCh: make(chan struct{}),
		drainCh:  make(chan struct{}),
		limiter:  newTokenBucket(inputRatePerSec, inputBurst),
		onInput:  onInput,
		onClose:  onClose,
		tel:      tel,
	}
	if tel != nil {
		tel.AddWSConnections(1)
	}
	return c
}

func (c *ClientConn) Start() {
	c.startOnce.Do(func() {
		c.wg.Add(2)
		go c.writePump()
		go c.readPump()
	})
}

func (c *ClientConn) TrySend(frame ServerFrame) bool {
	raw, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	return c.TrySendRaw(raw)
}

func (c *ClientConn) TrySendRaw(raw []byte) bool {
	select {
	case <-c.closedCh:
		return false
	case <-c.drainCh:
		return false
	default:
	}
	select {
	case c.sendCh <- raw:
		return true
	default:
		// Slow-consumer backpressure protection: drop stalled receiver rather than blocking Room ticks.
		if c.tel != nil {
			c.tel.RecordRoomSlowDrop()
		}
		c.Close("slow_consumer_backpressure")
		return false
	}
}

// GracefulClose signals writePump to flush already-queued frames (e.g. match_over)
// and send a WebSocket close frame before closing the underlying socket.
func (c *ClientConn) GracefulClose() {
	c.drainOnce.Do(func() {
		close(c.drainCh)
	})
}

func (c *ClientConn) Close(reason string) {
	_ = reason
	c.closeOnce.Do(func() {
		close(c.closedCh)
		_ = c.ws.Close()
		if c.tel != nil {
			c.tel.AddWSConnections(-1)
		}
	})
}

func (c *ClientConn) Wait() { c.wg.Wait() }

func (c *ClientConn) readPump() {
	defer func() {
		c.Close("")
		if c.onClose != nil {
			c.onClose(c)
		}
		c.wg.Done()
	}()
	c.ws.SetReadLimit(maxMessageSize)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(pongWait))
	})
	var drops float64
	lastDrop := time.Now()
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		now := time.Now()
		if !c.limiter.Allow(now) {
			if c.tel != nil {
				c.tel.RecordRoomInputDrop()
			}
			if elapsed := now.Sub(lastDrop).Seconds(); elapsed > 0 && drops > 0 {
				drops -= elapsed * inputDropDecayPerS
				if drops < 0 {
					drops = 0
				}
			}
			lastDrop = now
			drops += 1.0
			if drops > float64(inputFloodDropLimit) {
				c.Close("input_flood")
				return
			}
			continue
		}
		var frame ClientFrame
		if json.Unmarshal(data, &frame) != nil {
			continue
		}
		if c.onInput != nil {
			c.onInput(frame)
		}
	}
}

func (c *ClientConn) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.Close("")
		c.wg.Done()
	}()
	for {
		select {
		case <-c.closedCh:
			return
		case <-c.drainCh:
			for {
				select {
				case msg := <-c.sendCh:
					_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
					if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
						return
					}
				default:
					_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "room_closed"), time.Now().Add(writeWait))
					return
				}
			}
		case msg := <-c.sendCh:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
