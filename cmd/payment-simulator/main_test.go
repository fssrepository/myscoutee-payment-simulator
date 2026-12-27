package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolatedEnvironment(t *testing.T) string {
	t.Helper()
	for _, key := range []string{"API_KEY", "WEBHOOK_URL", "PUBLIC_BASE_URL", "WEBHOOK_SECRET", "BARION_POS_KEY", "BARION_CALLBACK_URL", "LISTEN_ADDR"} {
		t.Setenv("PAYMENT_SIMULATOR_"+key, "")
	}
	path := filepath.Join(t.TempDir(), "state.db")
	t.Setenv("PAYMENT_SIMULATOR_DATABASE_PATH", path)
	return path
}
func TestHealthcheckUsesConfiguredListenerWithoutCreatingStore(t *testing.T) {
	path := isolatedEnvironment(t)
	args, exit := os.Args, exitProcess
	defer func() { os.Args = args; exitProcess = exit }()
	os.Args = []string{"simulator", "healthcheck"}
	for _, status := range []int{200, 503} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				t.Error("wrong health target")
			}
			w.WriteHeader(status)
		}))
		t.Setenv("PAYMENT_SIMULATOR_LISTEN_ADDR", strings.TrimPrefix(h.URL, "http://"))
		code := 0
		exitProcess = func(c int) { code = c }
		main()
		h.Close()
		if (code == 0) != (status == 200) {
			t.Fatalf("status %d returned %d", status, code)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("probe created a database")
	}
}

func TestStartupAndOrderlyShutdown(t *testing.T) {
	path := isolatedEnvironment(t)
	t.Setenv("PAYMENT_SIMULATOR_LISTEN_ADDR", "invalid")
	if err := run(t.Context(), nil, nil); err == nil {
		t.Fatal("bad config")
	}
	t.Setenv("PAYMENT_SIMULATOR_LISTEN_ADDR", "127.0.0.1:0")
	t.Setenv("PAYMENT_SIMULATOR_DATABASE_PATH", filepath.Dir(path))
	if err := run(t.Context(), nil, nil); err == nil {
		t.Fatal("unwritable database")
	}
	t.Setenv("PAYMENT_SIMULATOR_DATABASE_PATH", path)
	failure := errors.New("bind failed")
	if err := run(t.Context(), []string{"serve"}, func(*http.Server) error { return failure }); !errors.Is(err, failure) {
		t.Fatal("lost listener error", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := run(ctx, nil, func(server *http.Server) error {
		w := httptest.NewRecorder()
		server.Handler.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
		if w.Code != 200 || server.ReadHeaderTimeout != 5*time.Second {
			t.Fatal("listener setup")
		}
		shutdown := make(chan struct{})
		server.RegisterOnShutdown(func() { close(shutdown) })
		cancel()
		select {
		case <-shutdown:
		case <-time.After(3 * time.Second):
			t.Fatal("shutdown not requested")
		}
		return http.ErrServerClosed
	})
	if err != nil {
		t.Fatal(err)
	}
}

type failingCloseListener struct {
	net.Listener
	cancel  context.CancelFunc
	failure error
}

func (l *failingCloseListener) Accept() (net.Conn, error) {
	// Start shutdown only after Serve has registered this listener.
	l.cancel()
	return l.Listener.Accept()
}
func (l *failingCloseListener) Close() error {
	_ = l.Listener.Close()
	return l.failure
}

func TestShutdownReportsListenerFailure(t *testing.T) {
	isolatedEnvironment(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("listener close failed")
	err = run(ctx, nil, func(server *http.Server) error {
		return server.Serve(&failingCloseListener{listener, cancel, failure})
	})
	if !errors.Is(err, failure) {
		t.Fatalf("shutdown returned %v", err)
	}
}
