package realtime

// DeltaRing stores the most recent fixed window of authoritative tick deltas
// inside the single-goroutine Room Actor (lock-free by actor confinement).
type DeltaRing struct {
	buf   []TickDeltaView
	cap   int
	head  int
	count int
}

func NewDeltaRing(capacity int) *DeltaRing {
	if capacity < 8 {
		capacity = 128
	}
	return &DeltaRing{
		buf: make([]TickDeltaView, capacity),
		cap: capacity,
	}
}

func (r *DeltaRing) Push(frame TickDeltaView) {
	idx := (r.head + r.count) % r.cap
	if r.count < r.cap {
		r.buf[idx] = frame
		r.count++
		return
	}
	r.buf[r.head] = frame
	r.head = (r.head + 1) % r.cap
}

// CatchUp returns missing frames after lastSeq when lastSeq is still within the ring window.
// When lastSeq is too old (or 0), ok=false signals the caller to send a full snapshot instead.
func (r *DeltaRing) CatchUp(lastSeq uint64) (frames []TickDeltaView, ok bool) {
	if r.count == 0 || lastSeq == 0 {
		return nil, lastSeq == 0 && r.count == 0
	}
	oldest := r.buf[r.head].Seq
	newest := r.buf[(r.head+r.count-1)%r.cap].Seq
	if lastSeq == newest {
		return nil, true
	}
	if lastSeq+1 < oldest || lastSeq > newest {
		return nil, false
	}
	out := make([]TickDeltaView, 0, int(newest-lastSeq))
	for i := 0; i < r.count; i++ {
		item := r.buf[(r.head+i)%r.cap]
		if item.Seq > lastSeq {
			out = append(out, item)
		}
	}
	return out, true
}
