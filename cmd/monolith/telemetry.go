package main

import (
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/pkg/platform"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// Every module reports as its own service, as docs/design/telemetry.md
// requires: its spans, metrics and logs carry service.name=<module>, exactly
// as they will from the module's own process in micro-services. The
// telemetry.SDK gives each module providers of its own over one shared
// export pipeline; this file hands them out.
//
//   - Module code records through its root package's Tracer, Meter and
//     Logger, which the module's New points at platform.Deps.Telemetry.
//   - The bus records consumer spans and bus metrics on the providers of
//     the module that subscribed or published (bus.Scoped), the outbox relay
//     and the resilience policies on the module that owns them.
//   - Inbound HTTP server spans and metrics are recorded on the providers of
//     the module that owns the route; see instrument.
//   - What belongs to no module, the health checks and local blob serving,
//     reports as the process, streamy-monolith.

// serviceName is service.name of the global providers: the monolith process
// itself, for the little that belongs to no module.
const serviceName = "streamy-monolith"

// providers are the module's providers, or zero (the globals) when the
// infrastructure was built without telemetry.
func (i infra) providers(module string) telemetry.Providers {
	if i.moduleTelemetry == nil {
		return telemetry.Providers{}
	}

	return i.moduleTelemetry(module)
}

// moduleLogger writes to stderr as the process logger does, and through the
// module's own logger provider, tagged with the module's name.
func moduleLogger(module string, p telemetry.Providers) *slog.Logger {
	p = p.OrGlobal()

	return slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(os.Stderr, nil),
		otelslog.NewHandler("github.com/franco-grobler/streamy-backend/cmd/monolith",
			otelslog.WithLoggerProvider(p.Logger)),
	)).With("module", module)
}

// instrument wraps the mux in what every request passes through: problem
// rendering for errors a handler returns, then tracing, so the error is
// recorded on the request's span.
//
// The server span and HTTP metrics are recorded on the providers of the
// module that owns the matched route, so a request to a users route is a
// users span, as it is when users serves it alone. Requests no module owns
// are recorded on fallback.
func instrument(
	mux *http.ServeMux,
	modules []platform.Module,
	providers func(module string) telemetry.Providers,
	fallback telemetry.Providers,
) http.Handler {
	errorOptions := apierr.Options{
		Logger: logger,
		TraceID: func(r *http.Request) string {
			if sc := trace.SpanContextFromContext(r.Context()); sc.HasTraceID() {
				return sc.TraceID().String()
			}
			return ""
		},
	}
	inner := apierr.Middleware(errorOptions)(mux)

	wrap := func(p telemetry.Providers) http.Handler {
		p = p.OrGlobal()

		return otelhttp.NewHandler(inner, "streamy",
			otelhttp.WithTracerProvider(p.Tracer),
			otelhttp.WithMeterProvider(p.Meter),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				if r.Pattern != "" {
					return r.Pattern
				}
				return r.Method
			}),
		)
	}

	owners := newRouteOwners(mux, modules)
	handlers := map[string]http.Handler{"": wrap(fallback)}
	for _, m := range modules {
		handlers[m.Name()] = wrap(providers(m.Name()))
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner, pattern := owners.owner(r)
		// The mux sets the pattern only on the request it routes, a copy
		// below the error middleware, so the span would otherwise be named
		// by the method alone. Setting it here names the span, and its
		// http.route, by the route template from the start.
		r.Pattern = pattern
		handlers[owner].ServeHTTP(w, r)
	})
}

// routeOwners resolves which module owns a request. The root mux holds every
// route; each module's routes are also registered on a mux of its own, so the
// module whose mux matches the same pattern as the root is the owner.
// Answers are cached by pattern, so a route is resolved once.
type routeOwners struct {
	root    *http.ServeMux
	modules []moduleMux
	byRoute sync.Map // pattern -> module name, "" for none
}

type moduleMux struct {
	name string
	mux  *http.ServeMux
}

func newRouteOwners(root *http.ServeMux, modules []platform.Module) *routeOwners {
	o := &routeOwners{root: root}
	for _, m := range modules {
		mux := http.NewServeMux()
		m.Register(mux)
		o.modules = append(o.modules, moduleMux{name: m.Name(), mux: mux})
	}

	return o
}

// owner is the name of the module that owns the route r matches, or "", and
// the route's pattern.
func (o *routeOwners) owner(r *http.Request) (string, string) {
	_, pattern := o.root.Handler(r)
	if pattern == "" {
		return "", ""
	}

	if name, ok := o.byRoute.Load(pattern); ok {
		return name.(string), pattern
	}

	var owner string
	for _, m := range o.modules {
		if _, p := m.mux.Handler(r); p == pattern {
			owner = m.name
			break
		}
	}
	o.byRoute.Store(pattern, owner)

	return owner, pattern
}
