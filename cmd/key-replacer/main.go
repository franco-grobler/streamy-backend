// Package main serves as the main entrypoint for the key replacer service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	keyreplacer "github.com/franco-grobler/streamy-backend/internal/key-replacer"
	"github.com/franco-grobler/streamy-backend/pkg/fs"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const interval = 12 * time.Hour

// retryInterval is how soon a failed rotation is tried again.
const retryInterval = time.Minute

// untilDue returns how long until the newest key in keyPath is interval old,
// and zero when it already is or there is no key.
func untilDue(fileSystem fs.FileSystem, keyPath string, now time.Time) time.Duration {
	written, ok := keyreplacer.NewestKeyWritten(fileSystem, keyPath)
	if !ok {
		return 0
	}

	return max(written.Add(interval).Sub(now), 0)
}

// runPeriodicTask creates a new private key, reporting whether it did.
func runPeriodicTask(fileSystem fs.FileSystem) error {
	config := auth.GetConfig()
	keyPath := config.Jwt.Secrets.Directory

	err := keyreplacer.WritePrivateKey(fileSystem, config.Jwt.Secrets.Directory)
	if err != nil {
		auth.Logger.Error("Failed to write key pair", "error", err)
		return err
	}
	auth.Logger.Info(
		"Key pair written successfully",
		"directory", keyPath,
	)

	keep := 3
	if err := keyreplacer.RemoveOldKeys(
		fileSystem,
		keep,
		keyPath,
	); err != nil {
		auth.Logger.Error("Failed to remove old keys", "error", err)
	} else {
		auth.Logger.Info("Old keys removed successfully, kept latest", "count", keep)
	}

	return nil
}

func main() {
	once := flag.Bool(
		"once",
		false,
		"write a key and exit, rather than rotating on a schedule",
	)
	flag.Parse()

	fileSystem := fs.NewLocal()

	if *once {
		// Telemetry is not set up for a one-shot run, so the logger goes
		// nowhere; a failure must still fail the process, or an init
		// container would report success without having written a key.
		if err := runPeriodicTask(fileSystem); err != nil {
			fmt.Fprintln(os.Stderr, "key-replacer:", err)
			os.Exit(1)
		}
		return
	}

	// Handle SIGINT (CTRL+C) gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Set up OpenTelemetry.
	otelShutdown, err := telemetry.SetupOTelSDK(ctx)
	if err != nil {
		return
	}
	// Handle shutdown properly so nothing leaks.
	defer func() {
		err = errors.Join(err, otelShutdown(context.Background()))
	}()

	// Start HTTP server.
	srvErr := make(chan error, 1)

	go func() {
		keyPath := auth.GetConfig().Jwt.Secrets.Directory

		// Rotate when the newest key is due, not whenever the replacer starts:
		// a restart, such as on every upgrade, would otherwise push out a key
		// that the API's processes have not loaded yet. A fresh deployment
		// has no key, so it writes one at once.
		timer := time.NewTimer(untilDue(fileSystem, keyPath, time.Now()))
		defer timer.Stop()

		for {
			select {
			case <-timer.C:
				if err := runPeriodicTask(fileSystem); err != nil {
					timer.Reset(retryInterval) // Logged; retried soon.
					continue
				}
				timer.Reset(untilDue(fileSystem, keyPath, time.Now()))
			case <-ctx.Done(): // Listen for the context cancellation signal
				return
			}
		}
	}()

	// Wait for interruption.
	select {
	case err = <-srvErr:
		return
	case <-ctx.Done():
		// Wait for first CTRL+C.
		// Stop receiving signal notifications as soon as possible.
		stop()
	}
}
