package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	usersapi "github.com/franco-grobler/streamy-backend/internal/users/api"
	videoapi "github.com/franco-grobler/streamy-backend/internal/video/api"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// denyAll rejects every token, so a request to an authenticated route is
// answered by the generated server without reaching the (absent) handler.
type denyAll struct{}

func (denyAll) BearerAuth(context.Context, *http.Request, string) (context.Context, error) {
	return nil, errors.New("no")
}

// routesOnly is a module with the real route table of a module and nothing
// behind it.
type routesOnly struct {
	name     string
	register func(*http.ServeMux)
}

func (m routesOnly) Name() string                { return m.name }
func (m routesOnly) Register(mux *http.ServeMux) { m.register(mux) }
func (routesOnly) Subscribe() error              { return nil }
func (routesOnly) Run(ctx context.Context) error { <-ctx.Done(); return nil }

type spanSink struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

func (s *spanSink) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, spans...)

	return nil
}

func (*spanSink) Shutdown(context.Context) error { return nil }

func TestServerSpansBelongToTheModuleOwningTheRoute(t *testing.T) {
	sink := &spanSink{}
	sdk, err := telemetry.Setup(t.Context(), telemetry.Options{
		ServiceName:  serviceName,
		Architecture: telemetry.ArchitectureMonolith,
		Exporters:    &telemetry.Exporters{Spans: []sdktrace.SpanExporter{sink}},
	})
	require.NoError(t, err)

	modules := []platform.Module{
		routesOnly{"users", func(mux *http.ServeMux) { usersapi.Register(mux, nil, denyAll{}) }},
		routesOnly{"video", func(mux *http.ServeMux) { videoapi.Register(mux, nil, denyAll{}) }},
	}

	// The root mux is built as serve builds it.
	mux := http.NewServeMux()
	for _, m := range modules {
		m.Register(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	server := httptest.NewServer(instrument(mux, modules, sdk.Module, sdk.Global()))
	t.Cleanup(server.Close)

	for _, path := range []string{"/users/me", "/videos", "/users/me", "/healthz", "/nowhere"} {
		method := http.MethodGet
		if path == "/videos" {
			method = http.MethodPost
		}

		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer token")

		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
	}

	require.NoError(t, sdk.Shutdown(context.Background()))

	sink.mu.Lock()
	defer sink.mu.Unlock()

	services := map[string][]string{}
	for _, s := range sink.spans {
		name, _ := s.Resource().Set().Value(telemetry.AttrServiceName)
		services[s.Name()] = append(services[s.Name()], name.AsString())
	}

	assert.Equal(t, map[string][]string{
		"GET /users/me": {"users", "users"},
		"POST /videos":  {"video"},
		"GET /healthz":  {serviceName},
		"GET":           {serviceName},
	}, services)
}
