package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/franco-grobler/streamy-backend/internal/playback/services"
)

// The generated server knows only JSON responses: for the two manifest
// operations, whose bodies are playlists, it writes a bare 200. Mount closes
// that gap. Each request carries a body slot the handler fills, and the
// response writer emits the slot's headers and body when the generated code
// writes the status.

type bodySlot struct {
	contentType string
	body        []byte
}

type slotKey struct{}

// respond sets the body of a successful response.
func respond(ctx context.Context, contentType string, body []byte) {
	if s, ok := ctx.Value(slotKey{}).(*bodySlot); ok {
		s.contentType, s.body = contentType, body
	}
}

type slotWriter struct {
	http.ResponseWriter
	slot *bodySlot
}

func (w slotWriter) WriteHeader(code int) {
	if w.slot.body == nil || code != http.StatusOK {
		w.ResponseWriter.WriteHeader(code)
		return
	}

	h := w.Header()
	h.Set("Content-Type", w.slot.contentType)
	// Signed, per-viewer and checked for access on every request.
	h.Set("Cache-Control", "private, no-store")
	w.ResponseWriter.WriteHeader(code)
	_, _ = w.Write(w.slot.body)
}

func withBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slot := &bodySlot{}
		next.ServeHTTP(slotWriter{ResponseWriter: w, slot: slot},
			r.WithContext(context.WithValue(r.Context(), slotKey{}, slot)))
	})
}

// patterns are the routes of cmd/playback/api.yaml, registered on the
// binary's mux one by one so that its tracing still sees each route
// template.
var patterns = []string{
	"GET /playback/{videoId}",
	"GET /playback/{videoId}/manifest.m3u8",
	"GET /playback/{videoId}/manifest.mpd",
	"GET /playback/{videoId}/position",
	"PUT /playback/{videoId}/position",
	"POST /playback/sessions",
	"DELETE /playback/sessions/{id}",
	"POST /playback/sessions/{id}/heartbeat",
}

// timingWriter adds the request's live store time as Server-Timing before
// the response's headers go out.
type timingWriter struct {
	http.ResponseWriter
	timing *services.LiveTiming
	sent   bool
}

func (w *timingWriter) stamp() {
	if w.sent {
		return
	}
	w.sent = true
	if v := serverTiming(w.timing); v != "" {
		w.Header().Add("Server-Timing", v)
	}
}

func (w *timingWriter) WriteHeader(code int) {
	w.stamp()
	w.ResponseWriter.WriteHeader(code)
}

func (w *timingWriter) Write(b []byte) (int, error) {
	w.stamp()
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *timingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serverTiming is the live store's share of a request, e.g.
// `live;dur=0.412;desc="valkey 1 op"`, or "" when the request did not use it.
// Durations are milliseconds, as Server-Timing specifies.
func serverTiming(t *services.LiveTiming) string {
	total, calls := t.Total()
	if calls == 0 {
		return ""
	}
	unit := "ops"
	if calls == 1 {
		unit = "op"
	}

	return fmt.Sprintf(`live;dur=%.3f;desc="%s %d %s"`,
		float64(total.Microseconds())/1000, t.Store(), calls, unit)
}

// withLiveTiming reports how long each request waited on the live session
// store, so that a load test can separate that wait from the rest of the
// request; see services.LiveTiming.
func withLiveTiming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, timing := services.WithLiveTiming(r.Context())
		tw := &timingWriter{ResponseWriter: w, timing: timing}
		next.ServeHTTP(tw, r.WithContext(ctx))
		// A failed request has written nothing yet: apierr.Middleware, outside
		// this handler, renders its problem into the same headers.
		tw.stamp()
	})
}

// Mount adds every route to mux, as Register does, with manifest bodies
// written and the live store's share of each request in Server-Timing.
func Mount(mux *http.ServeMux, h Handler, a Authenticator) {
	inner := http.NewServeMux()
	Register(inner, h, a)

	handler := withLiveTiming(withBody(inner))
	for _, p := range patterns {
		mux.Handle(p, handler)
	}
}
