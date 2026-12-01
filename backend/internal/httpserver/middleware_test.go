package httpserver

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLoggingID(t *testing.T) {
	var ctxID string
	h := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxID = RequestID(r.Context())
		w.WriteHeader(409)
	}))
	a := httptest.NewRecorder()
	b := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Request-ID", "untrusted")
	h.ServeHTTP(a, r)
	firstCtxID := ctxID
	h.ServeHTTP(b, r)
	if a.Code != 409 || a.Header().Get("X-Request-ID") == "untrusted" || a.Header().Get("X-Request-ID") == b.Header().Get("X-Request-ID") {
		t.Fatal("request ID isolation or status failed")
	}
	if firstCtxID == "" || firstCtxID != a.Header().Get("X-Request-ID") || ctxID != b.Header().Get("X-Request-ID") {
		t.Fatalf("context request ID mismatch: first=%q headerA=%q second=%q headerB=%q", firstCtxID, a.Header().Get("X-Request-ID"), ctxID, b.Header().Get("X-Request-ID"))
	}
}

func TestTraceparentPropagation(t *testing.T) {
	var gotTraceID string
	h := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceID = TraceID(r.Context())
		w.WriteHeader(200)
	}))
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if gotTraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || w.Header().Get("X-Trace-ID") != gotTraceID {
		t.Fatalf("expected trace id preserved, got ctx=%q header=%q", gotTraceID, w.Header().Get("X-Trace-ID"))
	}
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

func TestStatusWriterImplementsHijacker(t *testing.T) {
	rec := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	var gotHijack bool
	h := Logging(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("expected http.Hijacker on wrapped ResponseWriter")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack failed: %v", err)
		}
		_ = conn.Close()
		gotHijack = true
	}))
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/realtime/ws", nil))
	if !gotHijack || !rec.hijacked {
		t.Fatal("expected Hijack to delegate to underlying ResponseWriter")
	}
}
