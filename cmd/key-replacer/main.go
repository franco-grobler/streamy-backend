package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/Franco-from-Owlish/streamy/internal/auth"
	"github.com/Franco-from-Owlish/streamy/internal/auth/jwt"
	"github.com/Franco-from-Owlish/streamy/pkg/telemetry"

	"github.com/spf13/afero"
)

var fs afero.Fs

func init() {
	fs = afero.NewOsFs()
}

func runPeriodicTask() {
	err := jwt.WriteKeyPair(fs, auth.Config.Jwt.SecretsDirectory)
	if err != nil {
		auth.Logger.Error("Failed to write key pair", "error", err)
	}
	auth.Logger.Info("Key pair written successfully", "directory", auth.Config.Jwt.SecretsDirectory)
}

func main() {
	interval := 24 * 2 * time.Second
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
				runPeriodicTask()
			case <-ctx.Done(): // Listen for the context cancellation signal
				fmt.Println("Periodic task goroutine stopping...")
				return
			}
		}
	}()

	// Wait for interruption.
	select {
	case err = <-srvErr:
		// Error when starting HTTP server.
		return
	case <-ctx.Done():
		// Wait for first CTRL+C.
		// Stop receiving signal notifications as soon as possible.
		stop()
	}
}
