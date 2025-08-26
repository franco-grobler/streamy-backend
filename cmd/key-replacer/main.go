// Package main serves as the main entrypoint for the key replacer service.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"time"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth"
	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/jwt"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/fs"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/telemetry"
)

const interval = 12 * time.Hour

// runPeriodicTask creates a new private key.
func runPeriodicTask(fileSystem fs.FileSystem) {
	config := auth.GetConfig()
	keyPath := config.Jwt.Secrets.Directory

	err := jwt.WritePrivateKey(fileSystem, config.Jwt.Secrets.Directory)
	if err != nil {
		auth.Logger.Error("Failed to write key pair", "error", err)
	} else {
		auth.Logger.Info(
			"Key pair written successfully",
			"directory", keyPath,
		)
	}

	keep := 3
	if err := jwt.RemoveOldKeys(
		fileSystem,
		keep,
		keyPath,
	); err != nil {
		auth.Logger.Error("Failed to remove old keys", "error", err)
	} else {
		auth.Logger.Info("Old keys removed successfully, kept latest", "count", keep)
	}
}

func main() {
	config := auth.GetConfig()
	fileSystem := fs.NewLocal()

	files, _ := jwt.ListKeyFiles(fileSystem, config.Jwt.Secrets.Directory)
	if len(files) > 0 {
		auth.Logger.Info("Found existing key files", "files", files)
	} else {
		auth.Logger.Info("No existing key files found, generating new key pair")
		runPeriodicTask(fileSystem)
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
		ticker := time.NewTicker(interval)
		defer ticker.Stop() // Ensure the ticker is stopped when the goroutine exits

		for {
			select {
			case <-ticker.C:
				runPeriodicTask(fileSystem)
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
