package simulator

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckoutResponseUsesCommittedTransitionBeforeWebhook(t *testing.T) {
	s := newBoundaryServer(t)
	session := createTestSession(t, s, "key", "900")
	var callbacks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A webhook consumer can capture a hold immediately.
		if callbacks.Add(1) == 1 {
			req := authenticatedFormRequest("POST", intentPath+"/"+session.PaymentIntent+"/capture", nil, "capture")
			rw := httptest.NewRecorder()
			s.ServeHTTP(rw, req)
			if rw.Code != 200 {
				t.Errorf("capture status %d", rw.Code)
			}
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	s.config.WebhookURL = server.URL
	data := simulatorRequest(t, s, "POST", "/test/sessions/"+session.ID+"/authorize?format=json&token="+session.ControlToken, "", false, 200)
	var result struct {
		Intent PaymentIntent `json:"payment_intent"`
	}
	decodeJSON(t, data, &result)
	if result.Intent.Status != "requires_capture" || s.intents[session.PaymentIntent].Status != "succeeded" || callbacks.Load() != 3 {
		t.Fatal("webhook changed original response", result.Intent.Status, callbacks.Load())
	}
}

func TestCallbackFailureAuditAndRetry(t *testing.T) {
	s := newBoundaryServer(t)
	p := capturedFixture(s)
	event := s.newEventLocked("test", map[string]string{"id": "test"}, "key")
	missing := "/test/events/missing/replay"
	simulatorRequest(t, s, "POST", missing, "", false, 401)
	for _, target := range []string{missing, "/test/barion/callbacks/missing/replay"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", target, nil)
		r.Header.Set("X-Test-Audit-Token", s.config.AuditToken)
		s.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatal(target, w.Code)
		}
	}
	s.recordDelivery("missing", 400, nil)
	s.recordBarionCallback("missing", 400, nil)
	s.deliverBarionCallback("missing")
	if s.deliverySnapshot("missing").Attempts != 0 {
		t.Fatal("missing event")
	}
	var status atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/barion" && (r.URL.Query().Get("paymentId") != p.PaymentID || r.FormValue("PaymentId") != p.PaymentID) {
			t.Error("wrong callback payment")
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer endpoint.Close()
	for i, code := range []int{101, 503, 200} {
		status.Store(int32(code))
		s.config.WebhookURL = endpoint.URL
		s.config.BarionCallbackURL = endpoint.URL + "/barion"
		s.deliver(event)
		s.deliverBarionCallback(p.PaymentID)
		for _, delivery := range []DeliveryAudit{event.Delivery, p.CallbackDelivery} {
			if delivery.Attempts != i+1 || delivery.LastStatusCode != code || (delivery.LastError == "") != (code == 200) {
				t.Fatal(delivery)
			}
		}
	}
	endpoint.Close()
	s.Close()
	for _, target := range []string{endpoint.URL, "%"} {
		s.config.WebhookURL = target
		s.config.BarionCallbackURL = target
		s.deliver(event)
		s.deliverBarionCallback(p.PaymentID)
		if event.PendingWebhooks != 1 || event.Delivery.LastError == "" || p.CallbackDelivery.LastError == "" {
			t.Fatal("failed callback lost")
		}
	}
	event.Data.Object = json.RawMessage("{")
	s.deliver(event)
	if event.Delivery.Attempts != 6 || event.Delivery.LastStatusCode != 0 {
		t.Fatal(event.Delivery)
	}
}

func TestLocalHealthAndCheckoutParsing(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer h.Close()
	addr := h.Listener.Addr().String()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"0.0.0.0", "localhost", "127.0.0.1"} {
		if err := CheckHealth(net.JoinHostPort(host, port)); err != nil {
			t.Error(err)
		}
	}
	h.Close()
	for _, value := range []string{addr, "invalid"} {
		if err := CheckHealth(value); err == nil {
			t.Error(value)
		}
	}
	form := validSessionForm("100")
	form.Set("line_items[0][price_data][product_data][description]", " description ")
	form["line_items[1][price_data][unit_amount]"] = nil
	form["line_items[1][quantity]"] = nil
	form.Set("line_items[x][quantity]", "1")
	form.Set("line_items[0][metadata][quantity]", "12")
	form.Set("metadata[]", "ignored")
	form.Set("metadata[unclosed", "ignored")
	form["metadata[skip]"] = nil
	if total, _, items, err := parseLineItems(form); err != nil || total != 100 || items[0].Description != "description" {
		t.Fatal(total, items, err)
	}
	if got := parseBracketMap(form, "metadata"); len(got) != 1 || got["source_id"] != "event-001" {
		t.Fatal(got)
	}
	huge := strings.Repeat("9", 50)
	for _, f := range []url.Values{nil, {"line_items[" + huge + "][price_data][currency]": {"USD"}}, {"line_items[0][quantity]": {"x"}}, {"line_items[0][quantity]": {"1"}}} {
		if _, _, _, err := parseLineItems(f); err == nil {
			t.Fatal("invalid items parsed")
		}
	}
	f := validSessionForm("9223372036854775807")
	for k, v := range validSessionForm("1") {
		if strings.HasPrefix(k, "line_items[") {
			f[strings.Replace(k, "[0]", "[1]", 1)] = v
		}
	}
	if _, _, _, err := parseLineItems(f); err == nil {
		t.Fatal("overflowing total accepted")
	}
	if constantTimeEqual("", "") {
		t.Fatal("empty token accepted")
	}
}

func TestBarionBankApprovalResponse(t *testing.T) {
	for _, mode := range []string{"redirect", "json", "on time", "checkout"} {
		t.Run(mode, func(t *testing.T) {
			s := newBoundaryServer(t)
			p := capturedFixture(s)
			p.Status, p.LastOperation, p.ControlToken = "InProgress", "customer_action_required", "token"
			p.CreatedAt = s.now().Add(-4 * time.Minute).Format(time.RFC3339)
			callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
			defer callback.Close()
			p.CallbackURL = callback.URL
			path := "/test/barion/bank-auth/" + p.PaymentID + "/approve?token=token"
			code, status := 303, "Expired"
			if mode == "json" {
				path += "&format=json"
				code = 410
			}
			location := "/barion/bank-auth/" + p.PaymentID + "?token=token"
			if mode == "checkout" {
				p.Status = "Prepared"
				p.RedirectURL = "https://shop.example/return"
				path = "/test/barion/payments/" + p.PaymentID + "/authorize?token=token"
				location = p.RedirectURL
				status = "Authorized"
			}
			if mode == "on time" {
				p.CreatedAt = s.now().Format(time.RFC3339)
				status = "Authorized"
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest("POST", path, nil))
			if w.Code != code || p.Status != status || p.CallbackDelivery.Attempts != 1 {
				t.Fatalf("HTTP %d, status %s, callbacks %d", w.Code, p.Status, p.CallbackDelivery.Attempts)
			}
			if code == 303 && w.Header().Get("Location") != location {
				t.Fatal(w.Header())
			}
		})
	}
}

type disconnectedClient struct {
	*httptest.ResponseRecorder
	attempted bool
}

func (w *disconnectedClient) Write([]byte) (int, error) {
	w.attempted = true
	return 0, io.ErrClosedPipe
}
func (w *disconnectedClient) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestDisconnectedBrowserCannotChangePaymentState(t *testing.T) {
	s := newBoundaryServer(t)
	p := capturedFixture(s)
	p.ControlToken = "barion"
	card := pendingCard(s)
	session := createTestSession(t, s, "checkout", "900")
	key := "?token=" + session.ControlToken
	for _, path := range []string{
		"/checkout/" + session.ID + key, "/bank-auth/" + session.ID + key,
		"/barion/gateway/" + p.PaymentID + "?token=barion",
		"/barion/bank-auth/" + p.PaymentID + "?token=barion",
		"/payment-wait/barion/" + p.PaymentID + "?token=barion",
		"/register/card?token=test", "/payment-method-registration-auth/card?token=test",
		publicCard + "?token=test",
	} {
		w := &disconnectedClient{ResponseRecorder: httptest.NewRecorder()}
		s.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if !w.attempted || w.Code == 404 {
			t.Errorf("no response from %s", path)
		}
	}
	if card.Status != "pending" || p.Status != "Succeeded" || s.sessions[session.ID].Status != "open" || len(s.events) != 0 {
		t.Fatal("interrupted read changed stored payment")
	}
	for _, path := range []string{"/checkout/missing", "/payment-wait/barion/missing", "/checkout/" + session.ID + "?token=other"} {
		simulatorRequest(t, s, "GET", path, "", false, 404)
	}
	simulatorRequest(t, s, "GET", "/payment-wait/barion/"+p.PaymentID+"?token=other", "", false, 404)
}

func TestUnkeyedHostedCheckoutRedirectsToMerchant(t *testing.T) {
	s := newBoundaryServer(t)
	s.config.RequireIdempotency = false
	session := createTestSession(t, s, "", "501")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/test/sessions/"+session.ID+"/authorize?token="+session.ControlToken, nil))
	if w.Code != 303 || w.Header().Get("Location") != "http://localhost/game?payment=success&session_id="+session.ID || len(s.idempotency) != 0 {
		t.Fatalf("checkout response: %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestRejectedWebhookObjectDoesNotEnterAudit(t *testing.T) {
	s := newBoundaryServer(t)
	defer func() {
		if recover() == nil || len(s.eventOrder) != 0 || len(s.events) != 0 {
			t.Fatal("invalid event published")
		}
	}()
	s.newEventLocked("test", json.RawMessage("{"), "not-stored")
}
