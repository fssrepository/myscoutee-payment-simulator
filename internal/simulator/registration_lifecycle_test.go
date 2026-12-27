package simulator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const registrationsPath = "/myscoutee/v1/payment-method-registrations"

func simulatorRequest(t *testing.T, s *Server, method, target, body string, private bool, status int) []byte {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if private {
		r.Header.Set("Authorization", "Bearer "+s.config.APIKey)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d", method, r.URL.Path, w.Code, status)
	}
	return w.Body.Bytes()
}

func TestRegistrationTokenOnlyForPrivateAPI(t *testing.T) {
	for _, provider := range []string{"stripe", "barion"} {
		for _, hold := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s hold %t", provider, hold), func(t *testing.T) {
				s := newBoundaryServer(t)
				s.configuration.Provider = provider
				s.ensureProviderConnectionLocked(provider)
				s.configuration.RequiresHold = hold
				s.configuration.Requires3DS = false
				callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var msg map[string]string
					if r.Header.Get("Authorization") != "Bearer "+s.config.APIKey || r.Header.Get("X-App-Session-Kind") != "demo" || json.NewDecoder(r.Body).Decode(&msg) != nil || msg["registrationId"] != "r" || msg["status"] != "completed" || len(msg) != 2 {
						t.Error("wrong callback payload")
					}
					w.WriteHeader(204)
				}))
				defer callback.Close()
				req := createPaymentMethodRegistrationRequest{RegistrationID: "r", Provider: provider, UserReference: "private-user", ExpiresAt: s.now().Add(5 * time.Minute).Format(time.RFC3339), CallbackURL: callback.URL}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				var first, again PaymentMethodRegistration
				decodeJSON(t, simulatorRequest(t, s, "POST", registrationsPath, string(data), true, 201), &first)
				decodeJSON(t, simulatorRequest(t, s, "POST", registrationsPath, string(data), true, 200), &again)
				if first.URL == "" || first.URL != again.URL || (first.VerificationHold != nil) != hold {
					t.Fatal("registration retry changed URL or hold")
				}
				simulatorRequest(t, s, "POST", registrationsPath, strings.Replace(string(data), "private-user", "other", 1), true, 409)
				u, err := url.Parse(first.URL)
				if err != nil {
					t.Fatal(err)
				}
				suffix := "?" + u.RawQuery
				path := "/public/payment-method-registrations/r"
				page := string(simulatorRequest(t, s, "GET", u.RequestURI(), "", false, 200))
				if !strings.Contains(page, `class="provider-`+provider+`"`) ||
					!strings.Contains(page, `src="/simulator-ui/`+provider+`.svg"`) ||
					strings.Count(page, ".svg") != 1 || strings.Contains(page, "private-user") {
					t.Fatal("initial registration document has the wrong provider or exposes the user")
				}
				simulatorRequest(t, s, "GET", path+suffix, "", false, 200)
				simulatorRequest(t, s, "POST", "/test/payment-method-registrations/r/approve"+suffix, "", false, 409)
				card := simulatorRequest(t, s, "POST", path+"/generate-test-card"+suffix, "", false, 200)
				var generated generatedPaymentMethodTestCard
				decodeJSON(t, card, &generated)
				for _, field := range []string{"cardNumber", "securityCode", "cardholderName", "expiryYear"} {
					var form map[string]any
					decodeJSON(t, card, &form)
					if field == "expiryYear" {
						form[field] = 2000
					} else {
						form[field] = ""
					}
					raw, _ := json.Marshal(form)
					simulatorRequest(t, s, "POST", path+"/complete"+suffix, string(raw), false, 422)
				}
				complete := simulatorRequest(t, s, "POST", path+"/complete"+suffix, string(card), false, 200)
				repeated := simulatorRequest(t, s, "POST", path+"/complete"+suffix, string(card), false, 409)
				simulatorRequest(t, s, "POST", path+"/generate-test-card"+suffix, "", false, 409)
				var saved PaymentMethodRegistration
				decodeJSON(t, simulatorRequest(t, s, "GET", registrationsPath+"/r", "", true, 200), &saved)
				if saved.Status != "completed" || saved.ProviderToken == "" || saved.Last4 != generated.CardNumber[12:] || saved.URL != "" || (saved.VerificationHold != nil) != hold || hold && !saved.VerificationHold.Released {
					t.Fatal("incorrect saved card or release")
				}
				for _, payload := range [][]byte{complete, repeated, simulatorRequest(t, s, "GET", path+suffix, "", false, 200)} {
					for _, private := range []string{"private-user", saved.ProviderToken, generated.CardNumber, "securityCode", u.Query().Get("token"), callback.URL} {
						if strings.Contains(string(payload), private) {
							t.Fatal("private value in public response")
						}
					}
				}
				revoke := "/myscoutee/v1/payment-methods/" + provider + "/" + saved.ProviderToken
				simulatorRequest(t, s, "DELETE", revoke, "", false, 401)
				for range 2 {
					simulatorRequest(t, s, "DELETE", revoke, "", true, 204)
				}
				if s.reusablePaymentMethodLocked(provider, saved.ProviderToken) != nil {
					t.Fatal("reused revoked token")
				}
			})
		}
	}
}

func TestRegistrationValidationAndCancellation(t *testing.T) {
	s := newBoundaryServer(t)
	var callbacks atomic.Int32
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { callbacks.Add(1); w.WriteHeader(204) }))
	defer callback.Close()
	req := createPaymentMethodRegistrationRequest{RegistrationID: "pending", Provider: "stripe", UserReference: "alice", ExpiresAt: s.now().Add(10 * time.Minute).Format(time.RFC3339), CallbackURL: callback.URL}
	marshal := func(in createPaymentMethodRegistrationRequest) string {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, item := range []struct {
		name   string
		status int
		edit   func(*createPaymentMethodRegistrationRequest)
	}{
		{"empty reference", 400, func(q *createPaymentMethodRegistrationRequest) { q.UserReference = "" }},
		{"expired", 400, func(q *createPaymentMethodRegistrationRequest) { q.ExpiresAt = s.now().Format(time.RFC3339) }},
		{"too long", 400, func(q *createPaymentMethodRegistrationRequest) {
			q.ExpiresAt = s.now().Add(11 * time.Minute).Format(time.RFC3339)
		}},
		{"relative callback", 400, func(q *createPaymentMethodRegistrationRequest) { q.CallbackURL = "/callback" }},
		{"cash", 400, func(q *createPaymentMethodRegistrationRequest) { q.Provider = "none" }},
		{"stale provider", 409, func(q *createPaymentMethodRegistrationRequest) { q.Provider = "barion" }},
	} {
		t.Run(item.name, func(t *testing.T) {
			q := req
			item.edit(&q)
			simulatorRequest(t, s, "POST", registrationsPath, marshal(q), true, item.status)
		})
	}
	simulatorRequest(t, s, "POST", registrationsPath, marshal(req), false, 401)
	simulatorRequest(t, s, "POST", registrationsPath, "{}", true, 400)
	simulatorRequest(t, s, "POST", registrationsPath, "[]", true, 400)
	simulatorRequest(t, s, "GET", registrationsPath+"/pending", "", false, 401)
	simulatorRequest(t, s, "GET", registrationsPath+"/pending", "", true, 404)
	var row PaymentMethodRegistration
	decodeJSON(t, simulatorRequest(t, s, "POST", registrationsPath, marshal(req), true, 201), &row)
	u, err := url.Parse(row.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/register/pending", "/public/payment-method-registrations/pending"} {
		simulatorRequest(t, s, "GET", path+"?token=other", "", false, 404)
	}
	for _, action := range []string{"generate-test-card", "cancel", "complete"} {
		simulatorRequest(t, s, "POST", "/public/payment-method-registrations/pending/"+action+"?token=other", "{}", false, 404)
	}
	for range 2 {
		simulatorRequest(t, s, "POST", "/public/payment-method-registrations/pending/cancel?"+u.RawQuery, "", false, 200)
	}
	if n := callbacks.Load(); n != 1 {
		t.Errorf("cancelling one pending card sent %d callbacks", n)
	}
	decodeJSON(t, simulatorRequest(t, s, "GET", registrationsPath+"/pending", "", true, 200), &row)
	if row.Status != "cancelled" || row.ProviderToken != "" {
		t.Fatal("cancelled card saved")
	}
}

func TestTestOnlyConfiguration(t *testing.T) {
	t.Setenv("PAYMENT_SIMULATOR_ALLOW_NON_LOOPBACK", "false")
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"missing port", func(c *Config) { c.ListenAddress = "localhost" }},
		{"exposed listener", func(c *Config) { c.ListenAddress = "0.0.0.0:1234" }},
		{"relative URL", func(c *Config) { c.PublicBaseURL = "/session" }},
		{"bad API key", func(c *Config) { c.APIKey = "wrong" }},
		{"bad webhook key", func(c *Config) { c.WebhookSecret = "wrong" }},
		{"bad POS key", func(c *Config) { c.BarionPOSKey = "wrong" }},
		{"bad webhook", func(c *Config) { c.WebhookURL = "/hook" }},
		{"bad callback", func(c *Config) { c.BarionCallbackURL = "/hook" }},
		{"missing database", func(c *Config) { c.DatabasePath = " " }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig("test.db")
			c.BarionPOSKey = defaultBarionPOSKey
			if err := validateConfig(c); err != nil {
				t.Fatal(err)
			}
			tc.change(&c)
			if validateConfig(c) == nil {
				t.Fatal("bad simulator configuration accepted")
			}
		})
	}
}
