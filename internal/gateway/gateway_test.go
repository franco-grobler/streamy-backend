package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/gateway"
)

// seen is what an upstream service received.
type seen struct {
	Module, Method, Path, Query, Host, Body, Auth string
	ForwardedFor, ForwardedHost, ForwardedProto   string
}

// upstreams starts a service per module that answers with what it received.
func upstreams(t *testing.T) map[string]string {
	t.Helper()

	urls := map[string]string{}
	for _, r := range gateway.Routes {
		if _, ok := urls[r.Module]; ok {
			continue
		}
		module := r.Module
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/somewhere")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(seen{
				Module: module, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
				Host: r.Host, Body: string(body), Auth: r.Header.Get("Authorization"),
				ForwardedFor:   r.Header.Get("X-Forwarded-For"),
				ForwardedHost:  r.Header.Get("X-Forwarded-Host"),
				ForwardedProto: r.Header.Get("X-Forwarded-Proto"),
			})
		}))
		t.Cleanup(srv.Close)
		urls[module] = srv.URL
	}

	return urls
}

func newGateway(t *testing.T, urls map[string]string) http.Handler {
	t.Helper()

	cfg := gateway.Config{Upstreams: urls}
	h, err := gateway.New(cfg, gateway.Options{})
	require.NoError(t, err)
	t.Cleanup(h.Close)

	return h
}

// concrete fills a pattern's wildcards, so the path matches it.
func concrete(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	var b strings.Builder
	for seg := range strings.SplitSeq(path, "/") {
		if b.Len() > 0 || strings.HasPrefix(path, "/") {
			b.WriteString("/")
		}
		if strings.HasPrefix(seg, "{") {
			seg = "0190d8a6-7d1c-7cc3-8e0a-1a2b3c4d5e6f"
		}
		b.WriteString(seg)
	}

	return method, strings.TrimPrefix(b.String(), "/")
}

func do(h http.Handler, req *http.Request) (*httptest.ResponseRecorder, seen) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var s seen
	_ = json.Unmarshal(rec.Body.Bytes(), &s)

	return rec, s
}

func TestEveryRouteReachesTheModuleThatServesIt(t *testing.T) {
	h := newGateway(t, upstreams(t))

	for _, r := range gateway.Routes {
		method, path := concrete(r.Pattern)

		rec, got := do(h, httptest.NewRequest(method, path, nil))

		require.Equal(t, http.StatusCreated, rec.Code, r.Pattern)
		assert.Equal(t, r.Module, got.Module, r.Pattern)
		assert.Equal(t, path, got.Path, r.Pattern)
	}
}

func TestTheRequestArrivesAsTheClientSentIt(t *testing.T) {
	h := newGateway(t, upstreams(t))
	req := httptest.NewRequest(http.MethodPost, "/users?invite=abc&x=1",
		strings.NewReader(`{"username":"someone"}`))
	req.Host = "api.streamy.example"
	req.RemoteAddr = "203.0.113.7:51234"
	req.Header.Set("Authorization", "Bearer token")

	rec, got := do(h, req)

	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "/somewhere", rec.Header().Get("Location"))
	assert.Equal(t, "users", got.Module)
	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "invite=abc&x=1", got.Query)
	assert.Equal(t, `{"username":"someone"}`, got.Body)
	assert.Equal(t, "Bearer token", got.Auth)
	assert.Equal(t, "api.streamy.example", got.Host)
	assert.Equal(t, "203.0.113.7", got.ForwardedFor)
	assert.Equal(t, "api.streamy.example", got.ForwardedHost)
	assert.Equal(t, "http", got.ForwardedProto)
}

// A proxy in front of the gateway (an ingress) has already named the
// client; the gateway adds to that chain rather than replacing it.
func TestTheForwardedChainIsKept(t *testing.T) {
	h := newGateway(t, upstreams(t))
	req := httptest.NewRequest(http.MethodGet, "/categories", nil)
	req.RemoteAddr = "10.0.0.5:4000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")

	_, got := do(h, req)

	assert.Equal(t, "203.0.113.7, 10.0.0.5", got.ForwardedFor)
}

// The gateway's mux holds the monolith's patterns, so a request no module
// serves answers exactly as the monolith's mux answers it.
func TestUnroutedRequestsAnswerAsTheMonolith(t *testing.T) {
	h := newGateway(t, upstreams(t))
	monolith := http.NewServeMux()
	for _, r := range gateway.Routes {
		monolith.HandleFunc(r.Pattern, func(http.ResponseWriter, *http.Request) {})
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/nothing/here"},
		{http.MethodDelete, "/categories"},
		{http.MethodPatch, "/auth/token"},
	} {
		got, _ := do(h, httptest.NewRequest(tc.method, tc.path, nil))
		want := httptest.NewRecorder()
		monolith.ServeHTTP(want, httptest.NewRequest(tc.method, tc.path, nil))

		assert.Equal(t, want.Code, got.Code, tc)
		assert.Equal(t, want.Header().Get("Allow"), got.Header().Get("Allow"), tc)
		assert.Equal(t, want.Body.String(), got.Body.String(), tc)
	}
}

func TestAnUnreachableServiceIsABadGateway(t *testing.T) {
	urls := upstreams(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	urls["video"] = dead.URL
	h := newGateway(t, urls)

	rec, _ := do(h, httptest.NewRequest(http.MethodGet, "/categories", nil))

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	var problem struct {
		Status int    `json:"status"`
		Title  string `json:"title"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, http.StatusBadGateway, problem.Status)
}

func TestNewRefusesAModuleWithNoUpstream(t *testing.T) {
	urls := upstreams(t)
	delete(urls, "search")

	_, err := gateway.New(gateway.Config{Upstreams: urls}, gateway.Options{})

	assert.ErrorContains(t, err, "search")
}

func TestNewRefusesAnUpstreamThatIsNotAURL(t *testing.T) {
	urls := upstreams(t)
	urls["search"] = "search:8080"

	_, err := gateway.New(gateway.Config{Upstreams: urls}, gateway.Options{})

	assert.ErrorContains(t, err, "search")
}

func TestHealthAnswersFromTheGatewayItself(t *testing.T) {
	h := newGateway(t, upstreams(t))

	for _, path := range []string{"/healthz", "/readyz"} {
		rec, _ := do(h, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusNoContent, rec.Code, path)
	}
}
