package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// Requests write events to the outbox, not to the broker, so a broker
// outage must not take a service out of rotation: the monolith has no such
// failure, and a NATS blip would otherwise take the whole API down.
func TestAServiceStaysReadyWhileTheBrokerIsDown(t *testing.T) {
	db := pgtest.New(t)
	ns, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: server.RANDOM_PORT, JetStream: true,
		StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	require.NoError(t, err)
	go ns.Start()
	require.True(t, ns.ReadyForConnections(10*time.Second))
	b, err := bus.NewNATS(t.Context(), bus.NATSOptions{URL: ns.ClientURL()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	rt := &Runtime{db: db.DB, bus: b}
	h := newHandler(http.NewServeMux(), "things", rt.providers, rt.logger, rt.checks())

	ns.Shutdown()
	require.Eventually(t, func() bool { return !b.Connected() }, 5*time.Second, 10*time.Millisecond)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}
