package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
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
}

// New returns the gateway: every route in Routes, proxied to its module's
// upstream in cfg. Close closes its idle connections.
func New(cfg Config, opts Options) (*Gateway, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	providers := opts.Telemetry.OrGlobal()

	targets := map[string]*url.URL{}
	for _, r := range Routes {
		if _, ok := targets[r.Module]; ok {
			continue
		}
		target, err := upstream(cfg, r.Module)
		if err != nil {
			return nil, err
		}
		targets[r.Module] = target
	}

	base := newTransport(cfg)
	var rt http.RoundTripper = base
	if every := cfg.Transport.RotateEvery; every > 0 {
		base.DialContext = aging(base.DialContext, every)
		rt = retiring{base: base}
	}
	transport := otelhttp.NewTransport(rt,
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
			proxy = newProxy(r.Module, targets[r.Module], transport, buffers, errorLog, opts.Logger)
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
	}

	return g, nil
}

// Close closes the idle connections.
func (g *Gateway) Close() {
	g.transport.CloseIdleConnections()
}

// Connections to the services are retired one at a time, as each ages.
// kube-proxy picks a pod per connection, and under steady traffic a pooled
// connection is never idle long enough to time out, so without retiring
// them a replica added later would receive almost none of the gateway's
// requests. The services' gRPC servers age their connections out for the
// same reason.
//
// Each connection is given a lifetime when it is dialled. The first request
// to draw it from the pool once that has passed asks the service to close
// it after answering, so the transport opens a new connection for a later
// request. No connection is closed under a request, and none on a timer.
// Retirements to one service are spaced at least half a lifetime over the
// connections open to it apart: twice the rate they fall due on average, so
// steady load keeps up, while when many are due at once, as after a lull,
// the pool turns over across half a lifetime rather than all together.

// service is what the connections to one service share.
type service struct {
	every time.Duration
	open  atomic.Int64 // connections open to it
	next  atomic.Int64 // unix nanoseconds before which none is retired
}

// agedConn is a connection due for retirement at retireAt.
type agedConn struct {
	net.Conn

	service  *service
	retireAt time.Time
	closed   atomic.Bool
}

func (c *agedConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.service.open.Add(-1)
	}

	return c.Conn.Close()
}

// due reports whether the connection is to be retired now: it is past its
// lifetime, and no other connection to its service was retired too
// recently.
func (c *agedConn) due(now time.Time) bool {
	if now.Before(c.retireAt) {
		return false
	}

	s := c.service
	for {
		next := s.next.Load()
		if now.UnixNano() < next {
			return false
		}
		gap := s.every / time.Duration(2*max(s.open.Load(), 1))
		if s.next.CompareAndSwap(next, now.Add(gap).UnixNano()) {
			return true
		}
	}
}

// lifetime is how long a connection is kept: every, give or take a quarter,
// so connections opened together, as a burst of traffic opens them, fall
// due at different times.
func lifetime(every time.Duration) time.Duration {
	return every*3/4 + rand.N(every/2+1)
}

// aging wraps dial so that each connection carries its lifetime, and the
// service it reaches, by the address dialled.
func aging(
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
	every time.Duration,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var services sync.Map // address -> *service

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		v, _ := services.LoadOrStore(addr, &service{every: every})
		s := v.(*service)
		s.open.Add(1)

		return &agedConn{Conn: conn, service: s, retireAt: time.Now().Add(lifetime(every))}, nil
	}
}

// retiring asks the service to close a connection that is due, on the
// request that draws it.
type retiring struct {
	base http.RoundTripper
}

func (t retiring) RoundTrip(req *http.Request) (*http.Response, error) {
	hasBody := req.Body != nil && req.Body != http.NoBody
	var out *http.Request
	trace := &httptrace.ClientTrace{
		// Called once a connection is drawn and before the transport starts
		// writing the request on it.
		GotConn: func(info httptrace.GotConnInfo) {
			conn := info.Conn
			if tc, ok := conn.(*tls.Conn); ok {
				conn = tc.NetConn()
			}
			if aged, ok := conn.(*agedConn); ok && info.Reused && aged.due(time.Now()) {
				out.Close = true
				if hasBody {
					out.Header.Set("Connection", "close")
				}
			}
		},
	}
	out = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	if hasBody {
		// The transport copies a request with a body before it draws a
		// connection, so Close set above would not reach what it writes;
		// the copy shares the header, though, which is given one of its own
		// to change.
		out.Header = req.Header.Clone()
	}

	return t.base.RoundTrip(out)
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
