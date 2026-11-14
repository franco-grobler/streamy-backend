package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/franco-grobler/streamy-backend/internal/gateway"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// everyModule points every module at one upstream handler.
func everyModule(t *testing.T, h http.Handler) (map[string]string, *httptest.Server) {
	t.Helper()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	urls := map[string]string{}
	for _, r := range gateway.Routes {
		urls[r.Module] = srv.URL
	}

	return urls, srv
}

// served runs the gateway behind a real server, as a client meets it: the
// proxy behaves differently on a real connection than on a recorder.
func served(t *testing.T, cfg gateway.Config, opts gateway.Options) *httptest.Server {
	t.Helper()

	h, err := gateway.New(cfg, opts)
	require.NoError(t, err)
	t.Cleanup(h.Close)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return srv
}

// A service that dies mid-response must not reach the client as a complete
// answer: the client must see the response break, as it would talking to the
// monolith directly.
func TestATruncatedResponseIsNotDeliveredAsComplete(t *testing.T) {
	urls, _ := everyModule(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[` + strings.Repeat(`"x",`, 2000)))
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	gw := served(t, gateway.Config{Upstreams: urls}, gateway.Options{})

	res, err := http.Get(gw.URL + "/categories")
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, readErr := io.ReadAll(res.Body)

	assert.Error(t, readErr, "a broken response must read as broken")
	assert.False(t, strings.Contains(string(body), "internal_error"),
		"no error document is appended to the broken body")
}

// A request whose body is malformed is the client's fault, not the service's.
func TestAMalformedRequestBodyIsABadRequest(t *testing.T) {
	urls, _ := everyModule(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	gw := served(t, gateway.Config{Upstreams: urls}, gateway.Options{})

	conn, err := net.Dial("tcp", strings.TrimPrefix(gw.URL, "http://"))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = fmt.Fprint(
		conn,
		"POST /users HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"+
			"Transfer-Encoding: chunked\r\n\r\nzz\r\nnot a chunk\r\n0\r\n\r\n",
	)
	require.NoError(t, err)

	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()

	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
}

func TestTheBadGatewayProblemFollowsThePlatformsConventions(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	urls := map[string]string{}
	for _, r := range gateway.Routes {
		urls[r.Module] = dead.URL
	}
	gw := served(t, gateway.Config{Upstreams: urls}, gateway.Options{})

	res, err := http.Get(gw.URL + "/categories")
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()

	assert.Equal(t, http.StatusBadGateway, res.StatusCode)
	assert.Equal(t, "application/problem+json", res.Header.Get("Content-Type"))
	var problem map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&problem))
	assert.Equal(t, "bad_gateway", problem["type"])
	assert.Equal(t, "Bad gateway", problem["title"])
	assert.Equal(t, "/categories", problem["instance"])
	assert.NotContains(t, problem["detail"], "video", "the detail does not name the topology")
}

// Telemetry records what the client actually got: a 201, not the 100 the
// service sent first.
func TestExpectContinueIsAnsweredByTheGateway(t *testing.T) {
	var sawExpect atomic.Bool
	urls, _ := everyModule(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawExpect.Store(r.Header.Get("Expect") != "")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	gw := served(t, gateway.Config{Upstreams: urls},
		gateway.Options{Telemetry: telemetry.Providers{Tracer: tp}})

	req, err := http.NewRequest(http.MethodPost, gw.URL+"/users", strings.NewReader(`{"a":1}`))
	require.NoError(t, err)
	req.Header.Set("Expect", "100-continue")
	res, err := (&http.Client{Transport: &http.Transport{ExpectContinueTimeout: time.Second}}).Do(
		req,
	)
	require.NoError(t, err)
	_ = res.Body.Close()

	assert.Equal(t, http.StatusCreated, res.StatusCode)
	assert.False(t, sawExpect.Load(), "the service is not asked to send 100 Continue")
	require.Eventually(t, func() bool {
		for _, s := range spans.Ended() {
			if s.Name() == "POST /users" {
				for _, a := range s.Attributes() {
					if a.Key == "http.response.status_code" {
						return a.Value.AsInt64() == http.StatusCreated
					}
				}
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
}

// Under steady traffic, a pooled connection is never idle long enough to
// time out, and would stay on the replica it first reached. The gateway
// retires each connection after about RotateEvery, so a replica added since
// starts receiving requests.
func TestConnectionsToAServiceAreRotated(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	urls := map[string]string{}
	for _, r := range gateway.Routes {
		urls[r.Module] = srv.URL
	}
	cfg := gateway.Config{Upstreams: urls}
	cfg.Transport.RotateEvery = 100 * time.Millisecond
	gw := served(t, cfg, gateway.Options{})

	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		res, err := http.Get(gw.URL + "/categories")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		time.Sleep(5 * time.Millisecond)
	}

	assert.GreaterOrEqual(t, conns.Load(), int32(3), "connections were retired and reopened")
}

// A connection that has reached its lifetime is retired by the next
// request, which asks the service to close the connection once it has
// answered. Nothing closes connections on a timer, so they are not all
// reopened at once, and an idle one is left alone until a request comes.
func TestAnOldConnectionIsRetiredByTheNextRequest(t *testing.T) {
	type hit struct {
		remote string
		close  bool
	}
	seen := make(chan hit, 8)
	urls, _ := everyModule(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- hit{remote: r.RemoteAddr, close: r.Close}
		w.WriteHeader(http.StatusOK)
	}))
	cfg := gateway.Config{Upstreams: urls}
	cfg.Transport.RotateEvery = 40 * time.Millisecond
	gw := served(t, cfg, gateway.Options{})
	get := func() hit {
		t.Helper()
		res, err := http.Get(gw.URL + "/categories")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		return <-seen
	}

	first := get()
	assert.False(t, first.close, "a young connection is kept")
	time.Sleep(100 * time.Millisecond) // past the oldest a lifetime can be

	old := get()
	assert.Equal(t, first.remote, old.remote, "the idle connection was not closed")
	assert.True(t, old.close, "the request on the old connection retires it")

	next := get()
	assert.NotEqual(t, first.remote, next.remote, "the next request opens a new one")
	assert.False(t, next.close)
}

// Retiring connections never fails a request, however many are in flight.
func TestRotatingConnectionsUnderLoadFailsNoRequest(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(time.Millisecond)
			w.WriteHeader(http.StatusCreated)
		}),
	)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	urls := map[string]string{}
	for _, r := range gateway.Routes {
		urls[r.Module] = srv.URL
	}
	cfg := gateway.Config{Upstreams: urls}
	cfg.Transport.RotateEvery = 20 * time.Millisecond
	gw := served(t, cfg, gateway.Options{})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}

	var failed atomic.Int32
	done := make(chan struct{})
	for range 16 {
		go func() {
			defer func() { done <- struct{}{} }()
			deadline := time.Now().Add(400 * time.Millisecond)
			for time.Now().Before(deadline) {
				// A POST, which the transport would not retry on another
				// connection had the one it drew been closed under it.
				res, err := client.Post(
					gw.URL+"/users",
					"application/json",
					strings.NewReader("{}"),
				)
				if err != nil {
					failed.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if res.StatusCode != http.StatusCreated {
					failed.Add(1)
				}
			}
		}()
	}
	for range 16 {
		<-done
	}

	assert.Zero(t, failed.Load())
	assert.Greater(t, conns.Load(), int32(16), "connections were retired and reopened")
}

// The cost the gateway adds to one request, which the thesis subtracts.
func BenchmarkGatewayProxiesARequest(b *testing.B) {
	body := strings.Repeat("x", 16<<10)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	b.Cleanup(up.Close)
	urls := map[string]string{}
	for _, r := range gateway.Routes {
		urls[r.Module] = up.URL
	}
	h, err := gateway.New(gateway.Config{Upstreams: urls}, gateway.Options{})
	require.NoError(b, err)
	b.Cleanup(h.Close)
	gw := httptest.NewServer(h)
	b.Cleanup(gw.Close)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := client.Get(gw.URL + "/categories")
		if err != nil {
			b.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
}
