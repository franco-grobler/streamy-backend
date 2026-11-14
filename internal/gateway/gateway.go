package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// StatusClientClosedRequest is recorded when the client went away before
// the service answered: nobody receives it, but the gateway's telemetry must
// not count the request as a success.
const StatusClientClosedRequest = 499

// Options configure New.
type Options struct {
	// Telemetry are the gateway's own providers. Zero records through the
	// global providers.
	Telemetry telemetry.Providers
	// Logger receives failed proxy attempts. Default slog.Default().
	Logger *slog.Logger
}

// Gateway is the handler of the micro-services build's public API.
type Gateway struct {
	http.Handler

	transport *http.Transport
	stop      chan struct{}
	stopOnce  sync.Once
}

// New returns the gateway: every route in Routes, proxied to its module's
// upstream in cfg. Close stops its background work.
func New(cfg Config, opts Options) (*Gateway, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	providers := opts.Telemetry.OrGlobal()

	base := newTransport(cfg)
	transport := otelhttp.NewTransport(base,
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
	)
	buffers := &bufferPool{}
	errorLog := slog.NewLogLogger(opts.Logger.Handler(), slog.LevelWarn)

	proxies := map[string]http.Handler{}
	mux := http.NewServeMux()
	for _, r := range Routes {
		proxy, ok := proxies[r.Module]
		if !ok {
			target, err := upstream(cfg, r.Module)
			if err != nil {
				return nil, err
			}
			proxy = newProxy(r.Module, target, transport, buffers, errorLog, opts.Logger)
			proxies[r.Module] = proxy
		}
		mux.Handle(r.Pattern, proxy)
	}

	mux.HandleFunc("GET /healthz", noContent)
	mux.HandleFunc("GET /readyz", noContent)

	instrumented := otelhttp.NewHandler(mux, "gateway",
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method
		}),
	)

	g := &Gateway{
		// The route is resolved before the span starts, so the span is
		// named after it, as the monolith's are.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, r.Pattern = mux.Handler(r)
			instrumented.ServeHTTP(w, r)
		}),
		transport: base,
		stop:      make(chan struct{}),
	}
	if every := cfg.Transport.RotateEvery; every > 0 {
		go g.rotate(every)
	}

	return g, nil
}

// Close stops rotating connections and closes the idle ones.
func (g *Gateway) Close() {
	g.stopOnce.Do(func() { close(g.stop) })
	g.transport.CloseIdleConnections()
}

// rotate retires the pooled connections every interval. kube-proxy picks a
// pod per connection, and under steady traffic a pooled connection is never
// idle long enough to time out, so without this a replica added later would
// receive almost none of the gateway's requests. A connection busy with a
// request is retired once it returns to the pool.
func (g *Gateway) rotate(every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-g.stop:
			return
		case <-ticker.C:
			g.transport.CloseIdleConnections()
		}
	}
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
// open, and tear down, a connection for nearly every request. It ignores
// HTTP_PROXY, which must never carry traffic between services, and leaves
// compression to the client, as the monolith does.
func newTransport(cfg Config) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DisableCompression = true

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
// query, headers and body, with X-Forwarded-For appended to and
// X-Forwarded-Host and -Proto set.
//
// No error middleware wraps it. When a service's response breaks off, the
// proxy aborts the client's connection so the client sees it break, as it
// would talking to the monolith; a middleware recovering that abort would
// instead finish the response as if it were whole.
func newProxy(
	module string,
	target *url.URL,
	transport http.RoundTripper,
	buffers httputil.BufferPool,
	errorLog *log.Logger,
	logger *slog.Logger,
) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			// Keep the chain an ingress in front of the gateway started.
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetXForwarded()
			// The gateway answers Expect: 100-continue itself when the body
			// is first read; the service sending its own 100 as well would be
			// the first status the gateway's telemetry sees.
			pr.Out.Header.Del("Expect")
		},
		Transport:  transport,
		BufferPool: buffers,
		// The proxy's own complaints (a body copy that broke) go to the
		// structured log, not the standard logger.
		ErrorLog: errorLog,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if body, ok := r.Context().Value(bodyKey{}).(*inbound); ok && body.err != nil {
				writeProblem(w, r, http.StatusBadRequest, "bad_request", "Bad request",
					"the request body could not be read")
				return
			}
			if r.Context().Err() != nil {
				// The client went away; there is nobody to answer.
				w.WriteHeader(StatusClientClosedRequest)
				return
			}
			logger.WarnContext(r.Context(), "gateway: service unreachable",
				"module", module, "route", r.Pattern, "error", err)
			writeProblem(w, r, http.StatusBadGateway, "bad_gateway", "Bad gateway",
				"the service answering this request could not be reached")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			body := &inbound{ReadCloser: r.Body}
			r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, body))
			r.Body = body
		}
		proxy.ServeHTTP(w, r)
	})
}

type bodyKey struct{}

// inbound records an error reading the client's body, so a failure the
// client caused is not reported as the service's.
type inbound struct {
	io.ReadCloser

	err error
}

func (b *inbound) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}

	return n, err
}

// problem is the platform's error document (RFC 9457), as apierr renders it.
type problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
	TraceID  string `json:"trace_id,omitempty"`
}

func writeProblem(w http.ResponseWriter, r *http.Request, status int, slug, title, detail string) {
	p := problem{Type: slug, Title: title, Status: status, Detail: detail, Instance: r.URL.Path}
	if sc := trace.SpanContextFromContext(r.Context()); sc.HasTraceID() {
		p.TraceID = sc.TraceID().String()
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

// bufferPool lends the proxies their copy buffers, which the proxy would
// otherwise allocate, 32 KiB at a time, for every request.
type bufferPool struct{ pool sync.Pool }

const bufferSize = 32 << 10

func (b *bufferPool) Get() []byte {
	if buf, ok := b.pool.Get().(*[]byte); ok {
		return *buf
	}

	return make([]byte, bufferSize)
}

func (b *bufferPool) Put(buf []byte) {
	if cap(buf) != bufferSize {
		return
	}
	buf = buf[:bufferSize]
	b.pool.Put(&buf)
}
