// Package valkeytest gives integration tests a Valkey client.
//
// Tests run against the server named by STREAMY_TEST_VALKEY_ADDR and skip
// without it, so the default `go test ./...` needs no Valkey:
//
//	STREAMY_TEST_VALKEY_ADDR=localhost:26379 go test ./...
//
// Tests share the server, so each one works under a key prefix of its own
// (Prefix), whose keys are deleted when the test ends. A test that must
// flush a whole database picks a database number no other test uses.
package valkeytest

import (
	"context"
	"os"
	"testing"
	"uuid"

	"github.com/valkey-io/valkey-go"
)

// Env names the address of the integration server.
const Env = "STREAMY_TEST_VALKEY_ADDR"

// New connects to database db of the integration server, skipping t when no
// server is configured. The client is closed when the test ends.
func New(t testing.TB, db int) valkey.Client {
	t.Helper()

	addr := os.Getenv(Env)
	if addr == "" {
		t.Skipf("set %s to run the Valkey integration tests", Env)
	}

	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:  []string{addr},
		SelectDB:     db,
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("valkeytest: connect to %s: %v", addr, err)
	}
	t.Cleanup(client.Close)

	return client
}

// Prefix is a key prefix unique to t. Every key under it is deleted when the
// test ends.
func Prefix(t testing.TB, client valkey.Client) string {
	t.Helper()

	prefix := "test:" + uuid.NewV4().String() + ":"
	t.Cleanup(func() {
		ctx := context.Background()
		var cursor uint64
		for {
			entry, err := client.Do(ctx,
				client.B().Scan().Cursor(cursor).Match(prefix+"*").Count(500).Build()).AsScanEntry()
			if err != nil {
				t.Logf("valkeytest: scan %s: %v", prefix, err)
				return
			}
			if len(entry.Elements) > 0 {
				_ = client.Do(ctx, client.B().Del().Key(entry.Elements...).Build()).Error()
			}
			if entry.Cursor == 0 {
				return
			}
			cursor = entry.Cursor
		}
	})

	return prefix
}
