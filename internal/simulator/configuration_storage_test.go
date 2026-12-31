package simulator

import (
	"bytes"
	"embed"
	"encoding/gob"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComponentSimulatorStartupStorageAndOriginConstraints(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if s.config.APIKey != defaultAPIKey || s.config.DatabasePath != ".state/payment-simulator.db" || s.now().IsZero() {
		t.Fatal("missing defaults")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if (*Server)(nil).Close() != nil || (&Server{}).Close() != nil {
		t.Fatal("empty server close")
	}
	t.Setenv("PAYMENT_SIMULATOR_ALLOW_NON_LOOPBACK", "false")
	cfg := testConfig("state.db")
	cfg.BarionPOSKey = defaultBarionPOSKey
	for _, host := range []string{"0.0.0.0:8000", "host:8000"} {
		cfg.ListenAddress = host
		if _, err := New(cfg); err == nil {
			t.Fatal("non-local listener accepted", host)
		}
	}
	t.Setenv("PAYMENT_SIMULATOR_ALLOW_NON_LOOPBACK", "true")
	cfg.PublicBaseURL = "https://sandbox.example"
	cfg.WebhookURL = "https://shop.example/stripe"
	cfg.BarionCallbackURL = "https://shop.example/barion"
	if err := validateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.BarionCallbackURL = "http://localhost/test"
	for _, bad := range []string{"%", "relative", "file://host/path"} {
		for _, field := range []string{"public", "hook", "barion"} {
			c := cfg
			switch field {
			case "public":
				c.PublicBaseURL = bad
			case "hook":
				c.WebhookURL = bad
			case "barion":
				c.BarionCallbackURL = bad
			}
			if err := validateConfig(c); err == nil {
				t.Fatal("bad callback origin", field, bad)
			}
		}
	}
	if err := os.WriteFile("invalid.db", bytes.Repeat([]byte("invalid"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"invalid.db", filepath.Join("invalid.db", "sim.db")} {
		cfg.DatabasePath = path
		if s, err := New(cfg); err == nil {
			s.Close()
			t.Fatal("invalid database accepted", path)
		}
	}
}

func TestComponentStateUpgradeAndCorruptStorage(t *testing.T) {
	s, err := New(testConfig(filepath.Join(t.TempDir(), "simulator.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	db := s.store.(sqliteStateStore)
	for _, provider := range []string{"barion", "none", "unsupported"} {
		var state persistedState
		state.Configuration.Provider = provider
		state.Configuration.Requires3DS = true
		state.Configuration.RequiresHold = true
		var b bytes.Buffer
		if err := gob.NewEncoder(&b).Encode(state); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE simulator_state SET payload=?", b.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := s.loadState(); err != nil {
			t.Fatal(err)
		}
		if provider == "barion" {
			key := s.configuration.BarionCredential
			if key == "" || s.loadState() != nil || s.configuration.BarionCredential != key {
				t.Fatal("connection not migrated durably")
			}
		} else if s.configuration.Provider != "none" || s.configuration.RequiresHold || s.configuration.Requires3DS {
			t.Fatal("cash-only state lost")
		}
	}
	if _, err := db.Exec("UPDATE simulator_state SET payload=x'12'"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.loadState(); err == nil {
		t.Fatal("closed database loaded")
	}
	if other, err := New(s.config); err == nil {
		other.Close()
		t.Fatal("unreadable state overwritten")
	}
}

func TestSimulatorAdminAccessAndConnectionStorage(t *testing.T) {
	s := newBoundaryServer(t)
	const path = "/configuration-session"
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/", 404}, {"GET", "/unknown", 404}, {"GET", "/myscoutee/v1/configuration", 401}, {"POST", "/myscoutee/v1/configuration-access", 401},
		{"GET", path, 401}, {"PUT", path, 401}, {"POST", path + "/providers/barion/connection", 401},
		{"POST", "/myscoutee/v1/authorization-access", 401}, {"GET", "/simulator-ui/authorizations.html", 404},
	} {
		simulatorRequest(t, s, tc.method, tc.path, "", false, tc.code)
	}
	simulatorRequest(t, s, "POST", "/myscoutee/v1/authorization-access", "{", true, 400)
	s.configurationAccessTickets["restricted"] = adminAccessGrant{AuthorizationOnly: true, ExpiresAt: s.now().Add(time.Minute)}
	simulatorRequest(t, s, "GET", "/configuration-access/restricted", "", false, 404)
	s.configurationAccessTickets["expired"] = adminAccessGrant{ExpiresAt: s.now()}
	s.configurationSessions["expired"] = adminAccessGrant{ExpiresAt: s.now()}
	cookie := configurationSessionCookie(t, s)
	if _, ok := s.configurationSessions["expired"]; ok {
		t.Fatal("expired session retained")
	}
	if _, ok := s.configurationAccessTickets["expired"]; ok {
		t.Fatal("expired ticket retained")
	}
	call := func(c *http.Cookie, method, suffix, input string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path+suffix, strings.NewReader(input))
		r.AddCookie(c)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %v", method, suffix, w.Code, w.Body)
		}
		return w.Body.String()
	}
	call(&http.Cookie{Name: cookie.Name}, "GET", "", "", 401)
	call(cookie, "PUT", "", "{", 400)
	call(cookie, "PUT", "", `{"provider":"unknown"}`, 400)
	connection := "/providers/barion/connection"
	call(cookie, "POST", "/providers/none/connection", "", 400)
	if s.ensureProviderConnectionLocked("unknown") || s.providerConnectedLocked("unknown") {
		t.Fatal("unsupported provider")
	}
	if !strings.HasSuffix(connectionView("abc").CredentialMask, "abc") {
		t.Fatal("bad mask")
	}
	for _, p := range []string{connection, connection, "/providers/stripe/connection"} {
		output := call(cookie, "POST", p, "", 200)
		if s.configuration.BarionCredential == "" || strings.Contains(output, s.configuration.BarionCredential) || strings.Contains(output, s.configuration.StripeCredential) {
			t.Fatal("raw credential in response")
		}
	}
	var view simulatorConfigurationView
	raw := call(cookie, "GET", "", "", 200)
	decodeJSON(t, []byte(raw), &view)
	if view.Provider != "stripe" || !view.Connections["stripe"].Connected || !view.Connections["barion"].Connected || strings.Contains(raw, s.configuration.BarionCredential) {
		t.Fatal("wrong connection state or unmasked credentials")
	}
	s.configuration.BarionCredential = ""
	before := s.configuration
	s.Close()
	call(cookie, "POST", connection, "", 500)
	call(cookie, "PUT", "", `{"provider":"barion","requiresHold":true,"requires3ds":true}`, 500)
	if s.configuration != before {
		t.Fatal("uncommitted connection published")
	}
}

func TestUnavailableAdminDocumentsReportServiceError(t *testing.T) {
	s := newBoundaryServer(t)
	config := configurationSessionCookie(t, s)
	approvals := authorizationSessionCookie(t, s)
	saved := paymentMethodUI
	t.Cleanup(func() { paymentMethodUI = saved })
	paymentMethodUI = embed.FS{}
	for path, cookie := range map[string]*http.Cookie{
		"/simulator-ui/config.html":         config,
		"/simulator-ui/authorizations.html": approvals,
	} {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 500 || !strings.Contains(w.Body.String(), "unavailable") {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body)
		}
	}
}
