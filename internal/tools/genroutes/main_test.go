package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The gateway's table must hold exactly what the generated servers register,
// or a route would reach no service, or the wrong one.
func TestRoutesAreCurrent(t *testing.T) {
	want, err := generate("../../..")
	require.NoError(t, err)

	got, err := os.ReadFile("../../gateway/routes.gen.go")
	require.NoError(t, err)

	assert.Equal(t, string(want), string(got), "the route table is stale: run `just gen-api`")
}

func writeServer(t *testing.T, root, module, src string) {
	t.Helper()

	dir := filepath.Join(root, "internal", module, "api")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.gen.go"), []byte(src), 0o600))
}

func TestGenerateFindsEveryRegisteredPattern(t *testing.T) {
	root := t.TempDir()
	writeServer(t, root, "demo", `package api

import "net/http"

type registrar interface{ Handle(string, http.Handler) }

func register(mux *http.ServeMux, other registrar) {
	mux.Handle("GET /demo/{id}", nil)
	mux.HandleFunc("POST /demo", nil)
	other.Handle("GET /not-a-route", nil)
}
`)
	writeServer(t, root, "alpha", `package api

import "net/http"

func register(mux *http.ServeMux) {
	mux.Handle("DELETE /alpha/{id}", nil)
}
`)

	src, err := generate(root)

	require.NoError(t, err)
	out := string(src)
	assert.Contains(t, out, `{Pattern: "GET /demo/{id}", Module: "demo"}`)
	assert.Contains(t, out, `{Pattern: "POST /demo", Module: "demo"}`)
	assert.Contains(t, out, `{Pattern: "DELETE /alpha/{id}", Module: "alpha"}`)
	assert.NotContains(t, out, "not-a-route")
	assert.Less(t, indexOf(out, "alpha"), indexOf(out, "demo"), "modules are sorted")
}

func TestGenerateRefusesAPatternTwoModulesRegister(t *testing.T) {
	root := t.TempDir()
	for _, m := range []string{"one", "two"} {
		writeServer(t, root, m, `package api

import "net/http"

func register(mux *http.ServeMux) { mux.Handle("GET /shared", nil) }
`)
	}

	_, err := generate(root)

	assert.ErrorContains(t, err, "GET /shared")
}

func TestGenerateRefusesATreeWithNoServers(t *testing.T) {
	_, err := generate(t.TempDir())

	assert.Error(t, err)
}

func indexOf(s, sub string) int {
	for i := range len(s) - len(sub) + 1 {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// The mux is found by its type, not its name, so a generator that renames
// the parameter still has every route read.
func TestGenerateFindsTheMuxWhateverItIsCalled(t *testing.T) {
	root := t.TempDir()
	writeServer(t, root, "demo", `package api

import "net/http"

func register(m *http.ServeMux) { m.Handle("GET /demo", nil) }
`)

	src, err := generate(root)

	require.NoError(t, err)
	assert.Contains(t, string(src), `{Pattern: "GET /demo", Module: "demo"}`)
}

// A server registering nothing is a generator change this tool has not
// caught up with, not a module without routes.
func TestGenerateRefusesAServerWithNoRoutes(t *testing.T) {
	root := t.TempDir()
	writeServer(t, root, "demo", `package api

import "net/http"

func register(mux *http.ServeMux) { _ = mux }
`)

	_, err := generate(root)

	assert.ErrorContains(t, err, "demo")
}
