package simulator

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func expectAuthorization(t *testing.T, s *Server, provider, id, token, want string) {
	t.Helper()
	path := "/public/payment-authorizations/" + provider + "/" + id
	simulatorRequest(t, s, "GET", path+"?token=wrong", "", false, 404)
	var result struct {
		ID, Status string
		ExpiresAt  int64
	}
	decodeJSON(t, simulatorRequest(t, s, "GET", path+"?token="+token, "", false, 200), &result)
	if result.ID != id || result.Status != want || result.ExpiresAt == 0 {
		t.Fatalf("%s authorization status %q, want %q", provider, result.Status, want)
	}
}

func TestBarionReleaseAndCapturedFixtureRemainDistinct(t *testing.T) {
	s := newBoundaryServer(t)
	var calls atomic.Int32
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.FormValue("PaymentId") == "" || r.Header.Get("X-App-Session-Kind") != "demo" {
			t.Error("wrong callback")
		}
		calls.Add(1)
		w.WriteHeader(200)
	}))
	defer callback.Close()
	p := startTestBarionPayment(t, s, callback.URL, "release")
	p = applyTestBarionOutcome(t, s, p, "authorize", false)
	token := s.barionPayments[p.PaymentID].ControlToken
	expectAuthorization(t, s, "barion", p.PaymentID, token, "authorized")
	for i := 0; i < 2; i++ {
		w := barionJSONRequest(t, s, "/v2/Payment/CancelAuthorization", barionFinishRequest{POSKey: defaultBarionPOSKey, PaymentID: p.PaymentID})
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		expectAuthorization(t, s, "barion", p.PaymentID, token, "cancelled")
	}
	if calls.Load() != 2 {
		t.Fatal("release retry posted duplicate callback")
	}
	replay := "/test/barion/callbacks/" + p.PaymentID + "/replay"
	simulatorRequest(t, s, "POST", replay, "", false, 401)
	r := httptest.NewRequest("POST", replay, nil)
	r.Header.Set("X-Test-Audit-Token", s.config.AuditToken)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || calls.Load() != 3 {
		t.Fatal("replay did not deliver the callback")
	}
	prefix := "/myscoutee/v1/test-fixtures/barion-payments/"
	simulatorRequest(t, s, "PUT", prefix+p.PaymentID+"/captured", "", false, 401)
	simulatorRequest(t, s, "PUT", prefix+"invalid/captured", "", true, 400)
	simulatorRequest(t, s, "PUT", prefix+randomGUID()+"/captured", "", true, 404)
	simulatorRequest(t, s, "PUT", prefix+p.PaymentID+"/captured", "", true, 200)
	restored := s.barionPayments[p.PaymentID]
	if restored.Total != p.Total || restored.PaymentType != "Immediate" || restored.DelayedCaptureUntil != "" || restored.Transactions[0].Status != "Succeeded" {
		t.Fatal("wrong fixture amount or state")
	}
	expectAuthorization(t, s, "barion", p.PaymentID, token, "captured")
}

func TestBarionAuthorizationOutcomes(t *testing.T) {
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer callback.Close()
	for _, tc := range []struct{ outcome, status string }{
		{"decline", "cancelled"}, {"cancel", "cancelled"}, {"timeout", "expired"}, {"elapsed", "expired"}, {"approve", "authorized"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			s := newBoundaryServer(t)
			p := startTestBarionPayment(t, s, callback.URL, tc.outcome)
			id, token := p.PaymentID, p.ControlToken
			for _, base := range []string{"/barion/gateway/", "/payment-wait/barion/"} {
				simulatorRequest(t, s, "GET", base+id, "", false, 404)
				simulatorRequest(t, s, "GET", base+id+"?token="+token, "", false, 200)
			}
			expectAuthorization(t, s, "barion", id, token, "pending")
			applyTestBarionOutcome(t, s, p, "3ds", false)
			if pending := s.pendingAuthorizationsLocked(); len(pending) != 1 || pending[0].ID != id || pending[0].AmountMinorUnit {
				t.Fatal("missing challenge")
			}
			if tc.outcome == "elapsed" {
				now := s.now().Add(paymentAuthorizationTTL + time.Second)
				s.now = func() time.Time { return now }
			} else {
				applyTestBarionOutcome(t, s, p, tc.outcome, true)
			}
			expectAuthorization(t, s, "barion", id, token, tc.status)
			simulatorRequest(t, s, "POST", "/test/barion/bank-auth/"+id+"/approve?token="+token+"&format=json", "", false, 409)
			if len(s.pendingAuthorizationsLocked()) != 0 {
				t.Fatal("completed challenge visible as pending")
			}
		})
	}
}

func TestStripeAuthorizationOutcomes(t *testing.T) {
	for _, tc := range []struct{ outcome, status, code string }{
		{"decline", "failed", "authentication_failed"}, {"cancel", "failed", "authentication_canceled"}, {"timeout", "failed", "authentication_timeout"},
		{"elapsed", "expired", ""}, {"late approval", "expired", ""}, {"expire", "expired", ""}, {"fail", "failed", "card_declined"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			s := newBoundaryServer(t)
			session := createTestSession(t, s, "key", "1234")
			id := session.ID
			suffix := "?token=" + session.ControlToken + "&format=json"
			simulatorRequest(t, s, "GET", "/checkout/"+id, "", false, 404)
			simulatorRequest(t, s, "GET", "/checkout/"+id+suffix, "", false, 200)
			first := "/test/sessions/" + id + "/"
			if tc.outcome == "expire" || tc.outcome == "fail" {
				simulatorRequest(t, s, "POST", first+tc.outcome+suffix, "", false, 200)
			} else {
				simulatorRequest(t, s, "POST", first+"3ds"+suffix, "", false, 200)
				expectAuthorization(t, s, "stripe", id, session.ControlToken, "pending")
				bank := "/test/bank-auth/" + id + "/"
				if tc.outcome == "elapsed" || tc.outcome == "late approval" {
					now := s.now().Add(paymentAuthorizationTTL + time.Second)
					s.now = func() time.Time { return now }
					if tc.outcome == "late approval" {
						simulatorRequest(t, s, "POST", bank+"approve"+suffix, "", false, 410)
					}
				} else {
					simulatorRequest(t, s, "POST", bank+tc.outcome+suffix, "", false, 200)
				}
			}
			expectAuthorization(t, s, "stripe", id, session.ControlToken, tc.status)
			intentPath := "/v1/payment_intents/" + session.PaymentIntent
			simulatorRequest(t, s, "GET", intentPath, "", false, 401)
			simulatorRequest(t, s, "GET", intentPath+"-missing", "", true, 404)
			var got PaymentIntent
			decodeJSON(t, simulatorRequest(t, s, "GET", intentPath, "", true, 200), &got)
			if got.ID != session.PaymentIntent || got.AmountCapturable != 0 || got.NextAction != nil {
				t.Fatal("failed challenge left pending funds or action")
			}
			if tc.code != "" && (got.LastPaymentError == nil || got.LastPaymentError.Code != tc.code) {
				t.Fatal("wrong failure reason")
			}
		})
	}
}

func TestSimulatorEnvironmentAndHealth(t *testing.T) {
	for _, key := range []string{"LISTEN_ADDR", "PUBLIC_BASE_URL", "DATABASE_PATH", "API_KEY", "WEBHOOK_URL", "WEBHOOK_SECRET", "BARION_POS_KEY", "BARION_CALLBACK_URL", "AUDIT_TOKEN", "REQUIRE_IDEMPOTENCY", "ALLOW_NON_LOOPBACK"} {
		t.Setenv("PAYMENT_SIMULATOR_"+key, "")
	}
	cfg, err := ConfigFromEnvironment()
	if err != nil || !cfg.RequireIdempotency || cfg.PublicBaseURL != "http://"+cfg.ListenAddress {
		t.Fatal("invalid simulator defaults", err)
	}
	t.Setenv("PAYMENT_SIMULATOR_REQUIRE_IDEMPOTENCY", "false")
	t.Setenv("PAYMENT_SIMULATOR_WEBHOOK_URL", " https://shop.example/callback ")
	if cfg, err = ConfigFromEnvironment(); err != nil || cfg.RequireIdempotency || cfg.WebhookURL != "https://shop.example/callback" {
		t.Fatal("overrides ignored", err)
	}
	t.Setenv("PAYMENT_SIMULATOR_API_KEY", "sk_live_invalid")
	if _, err = ConfigFromEnvironment(); err == nil {
		t.Fatal("accepted live configuration")
	}
	s := newBoundaryServer(t)
	srv := httptest.NewServer(s)
	defer srv.Close()
	if err := CheckHealth(srv.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer down.Close()
	if err := CheckHealth(strings.Replace(down.Listener.Addr().String(), "127.0.0.1", "0.0.0.0", 1)); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatal("missed unavailable service", err)
	}
}
