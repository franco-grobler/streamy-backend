package gateway

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// Options configure New.
type Options struct {
	// Telemetry are the gateway's own providers. Zero records through the
	// global providers.
	Telemetry telemetry.Providers
	// Logger receives failed proxy attempts. Default slog.Default().
	Logger *slog.Logger
}

// New returns the gateway: every route in Routes, proxied to its module's
// upstream in cfg.
func New(cfg Config, opts Options) (http.Handler, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	providers := opts.Telemetry.OrGlobal()

	transport := otelhttp.NewTransport(newTransport(cfg),
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
	)

	proxies := map[string]http.Handler{}
	mux := http.NewServeMux()
	for _, r := range Routes {
		proxy, ok := proxies[r.Module]
		if !ok {
			target, err := upstream(cfg, r.Module)
			if err != nil {
				return nil, err
			}
			proxy = newProxy(r.Module, target, transport, opts.Logger)
			proxies[r.Module] = proxy
		}
		mux.Handle(r.Pattern, proxy)
	}

	mux.HandleFunc("GET /healthz", noContent)
	mux.HandleFunc("GET /readyz", noContent)

	// The monolith's error middleware, so a failed proxy is a problem
	// document like every other error.
	inner := apierr.Middleware(apierr.Options{
		Logger: opts.Logger,
		TraceID: func(r *http.Request) string {
			if sc := trace.SpanContextFromContext(r.Context()); sc.HasTraceID() {
				return sc.TraceID().String()
			}
			return ""
		},
	})(mux)

	instrumented := otelhttp.NewHandler(inner, "gateway",
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method
		}),
	)

	// The route is resolved before the span starts, so the span is named
	// after it, as the monolith's are.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, r.Pattern = mux.Handler(r)
		instrumented.ServeHTTP(w, r)
	}), nil
}

func noContent(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func upstream(cfg Config, module string) (*url.URL, error) {
	raw, ok := cfg.Upstreams[module]
	if !ok || raw == "" {
		return nil, fmt.Errorf("gateway: no upstream for %s", module)
	}

	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("gateway: upstream for %s, %q, is not an http URL", module, raw)
	}

	return target, nil
}

// newTransport keeps connections to every service open between requests.
// Go's default of two idle connections per host would make a busy gateway
// open, and tear down, a connection for nearly every request.
func newTransport(cfg Config) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()

	perHost := cfg.Transport.MaxIdleConnsPerHost
	if perHost <= 0 {
		perHost = 256
	}
	t.MaxIdleConnsPerHost = perHost
	t.MaxIdleConns = 0 // no limit across hosts beyond the per-host one

	if cfg.Transport.IdleConnTimeout > 0 {
		t.IdleConnTimeout = cfg.Transport.IdleConnTimeout
	}
	dial := cfg.Transport.DialTimeout
	if dial <= 0 {
		dial = 5 * time.Second
	}
	t.DialContext = (&net.Dialer{Timeout: dial, KeepAlive: 30 * time.Second}).DialContext

	return t
}

// newProxy forwards a request to target unchanged: the client's Host, path,
// query, headers and body, with X-Forwarded-For, -Host and -Proto added.
func newProxy(
	module string,
	target *url.URL,
	transport http.RoundTripper,
	logger *slog.Logger,
) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			// Keep the chain an ingress in front of the gateway started.
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetXForwarded()
		},
		Transport: transport,
		ErrorHandler: func(_ http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				// The client went away; there is nobody to answer.
				return
			}
			logger.WarnContext(r.Context(), "gateway: service unreachable",
				"module", module, "route", r.Pattern, "error", err)
			apierr.Fail(r, apierr.New(http.StatusBadGateway, "bad-gateway",
				http.StatusText(http.StatusBadGateway)).
				WithDetail("the %s service could not be reached", module))
		},
	}
}
