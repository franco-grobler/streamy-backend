package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

func serveHTTP(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))

	return rec
}

func newTestHandler(t *testing.T, checks ...check) (http.Handler, *tracetest.SpanRecorder) {
	t.Helper()

	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /things/{id}", func(_ http.ResponseWriter, r *http.Request) {
		apierr.Fail(r, apierr.NotFound("thing", r.PathValue("id")))
	})

	return newHandler(mux, "things", telemetry.Providers{Tracer: tp},
		slog.New(slog.DiscardHandler), checks), spans
}

func TestHealthzAnswersWhileTheProcessServes(t *testing.T) {
	h, _ := newTestHandler(t, check{"database", func(context.Context) error {
		return errors.New("down")
	}})

	assert.Equal(t, http.StatusNoContent, serveHTTP(h, http.MethodGet, "/healthz").Code)
}

func TestReadyzAnswersWhenEveryCheckPasses(t *testing.T) {
	ok := func(context.Context) error { return nil }
	h, _ := newTestHandler(t, check{"database", ok}, check{"bus", ok})

	assert.Equal(t, http.StatusNoContent, serveHTTP(h, http.MethodGet, "/readyz").Code)
}

func TestReadyzNamesTheCheckThatFailed(t *testing.T) {
	h, _ := newTestHandler(t,
		check{"database", func(context.Context) error { return nil }},
		check{"bus", func(context.Context) error { return errors.New("not connected") }},
	)

	rec := serveHTTP(h, http.MethodGet, "/readyz")

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	body, _ := io.ReadAll(rec.Body)
	assert.Contains(t, string(body), "bus")
}

// A module's errors are rendered by the same middleware as in the monolith,
// and its server spans are named by route, as the monolith names them.
func TestModuleRoutesRenderProblemsAndAreNamedByRoute(t *testing.T) {
	h, spans := newTestHandler(t)

	rec := serveHTTP(h, http.MethodGet, "/things/42")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	require.Len(t, spans.Ended(), 1)
	assert.Equal(t, "GET /things/{id}", spans.Ended()[0].Name())
}

// An unknown path answers exactly as the monolith's mux does.
func TestUnknownRoutesAnswerAsTheMonolith(t *testing.T) {
	h, _ := newTestHandler(t)
	monolith := http.NewServeMux()
	monolith.HandleFunc("GET /things/{id}", func(http.ResponseWriter, *http.Request) {})

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/nothing"},
		{http.MethodPost, "/things/42"},
	} {
		got := serveHTTP(h, tc.method, tc.path)
		want := serveHTTP(monolith, tc.method, tc.path)

		assert.Equal(t, want.Code, got.Code, tc)
		assert.Equal(t, want.Header().Get("Allow"), got.Header().Get("Allow"), tc)
		assert.Equal(t, want.Body.String(), got.Body.String(), tc)
	}
}

// The gateway appends the address it saw the client at to X-Forwarded-For.
// A service takes the client's address from that last hop, so what a module
// reads from RemoteAddr (analytics rate-limits anonymous beacons by it) is
// the client, as in the monolith, not the gateway. Earlier hops are the
// client's own claims and are ignored.
func TestModulesSeeTheClientsAddressNotTheGateways(t *testing.T) {
	var seen string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /whoami", func(_ http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
	})
	h := newHandler(mux, "things", telemetry.Providers{}, slog.New(slog.DiscardHandler), nil)

	req := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	req.RemoteAddr = "10.244.0.30:41234" // the gateway
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.7")
	h.ServeHTTP(httptest.NewRecorder(), req)

	host, _, err := net.SplitHostPort(seen)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", host)

	direct := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	direct.RemoteAddr = "192.0.2.1:5000"
	h.ServeHTTP(httptest.NewRecorder(), direct)
	assert.Equal(t, "192.0.2.1:5000", seen, "without the header the peer is the client")
}

// Probes are not the module's traffic: the monolith records them as itself,
// not as a module, so a service must not count them as its own requests.
func TestProbesAreNotRecordedAsTheModulesRequests(t *testing.T) {
	h, spans := newTestHandler(t)

	serveHTTP(h, http.MethodGet, "/healthz")
	serveHTTP(h, http.MethodGet, "/readyz")

	assert.Empty(t, spans.Ended())
}
