package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fssrepository/myscoutee-payment-simulator/internal/simulator"
)

var exitProcess = os.Exit

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], (*http.Server).ListenAndServe)
	stop()
	if err != nil {
		log.Print(err)
		exitProcess(1)
	}
}

func run(ctx context.Context, args []string, listen func(*http.Server) error) error {
	config, err := simulator.ConfigFromEnvironment()
	if err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "healthcheck" {
		return simulator.CheckHealth(config.ListenAddress)
	}
	handler, err := simulator.New(config)
	if err != nil {
		return err
	}
	defer handler.Close()
	server := &http.Server{
		Addr:              config.ListenAddress,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	// ListenAndServe returns as soon as shutdown starts. Wait for in-flight
	// handlers to drain before closing their SQLite store.
	drained := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drained <- server.Shutdown(shutdown)
	})
	log.Printf("MyScoutee payment simulator listening on %s (test-only, live keys rejected)", config.ListenAddress)
	err = listen(server)
	if !stop() {
		if shutdownErr := <-drained; shutdownErr != nil {
			return shutdownErr
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func init() {
	log.SetFlags(log.Ldate | log.Ltime | log.LUTC)
	log.SetPrefix(strings.TrimSpace("payment-simulator "))
}
