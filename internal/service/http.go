package service

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// check is one dependency readiness waits for.
type check struct {
	name string
	fn   func(context.Context) error
}

// readinessTimeout bounds one /readyz, so a hung dependency fails the probe
// rather than holding it.
const readinessTimeout = 2 * time.Second

// newHandler serves mux, which holds the module's routes, as the monolith
// serves its own: the error middleware renders every problem, and the
// server span and HTTP metrics are the module's, named by route. It adds
// /healthz, which answers while the process serves, and /readyz, which
// answers once every check passes; neither is recorded as the module's.
func newHandler(
	mux *http.ServeMux,
	module string,
	providers telemetry.Providers,
	logger *slog.Logger,
	checks []check,
) http.Handler {
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()

		for _, c := range checks {
			if err := c.fn(ctx); err != nil {
				http.Error(w, c.name+" is not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})

	inner := apierr.Middleware(apierr.Options{
		Logger: logger,
		TraceID: func(r *http.Request) string {
			if sc := trace.SpanContextFromContext(r.Context()); sc.HasTraceID() {
				return sc.TraceID().String()
			}
			return ""
		},
	})(mux)

	providers = providers.OrGlobal()
	instrumented := otelhttp.NewHandler(inner, module,
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method
		}),
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Probes are answered outside the module's telemetry: the monolith
		// records them as itself, not as a module.
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			health.ServeHTTP(w, r)
			return
		}

		fromClient(r)

		// The route is resolved before the span starts, so the span is
		// named after it, as the monolith resolves it to pick the owning
		// module.
		_, r.Pattern = mux.Handler(r)
		instrumented.ServeHTTP(w, r)
	})
}

// fromClient sets RemoteAddr to the address the gateway saw the client at:
// the last hop of X-Forwarded-For, which the gateway appended. Earlier hops
// are whatever the client claimed, and are ignored. A module then reads the
// client's address where it would in the monolith; analytics rate-limits
// anonymous beacons by it. Services are reachable only through the gateway,
// so the last hop is always the gateway's.
func fromClient(r *http.Request) {
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return
	}
	hops := strings.Split(values[len(values)-1], ",")
	last := strings.TrimSpace(hops[len(hops)-1])
	if net.ParseIP(last) == nil {
		return
	}

	r.RemoteAddr = net.JoinHostPort(last, "0")
}
