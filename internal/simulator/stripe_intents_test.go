package simulator

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const intentPath = "/v1/payment_intents"
const checkoutPath = "/v1/checkout/sessions"

func savedCardForm() url.Values {
	return url.Values{"amount": {"1500"}, "currency": {"EUR"}, "payment_method": {"pm_sim_seed_alex_4242"}, "confirm": {"true"}, "return_url": {"https://shop.example/return"}, "metadata[checkout_session_id]": {"checkout"}}
}

func stripePost(t *testing.T, s *Server, path, key string, form url.Values, status int) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, authenticatedFormRequest("POST", path, form, key))
	if w.Code != status {
		t.Fatalf("%s returned %d, want %d: %.100s", path, w.Code, status, w.Body.String())
	}
	return w.Body.Bytes()
}

func TestConcurrentCreationUsesOneIdempotencyRecord(t *testing.T) {
	for _, path := range []string{checkoutPath, intentPath} {
		for _, conflict := range []bool{false, true} {
			name := path + "/repeat"
			if conflict {
				name = path + "/conflict"
			}
			t.Run(name, func(t *testing.T) {
				s := newBoundaryServer(t)
				s.configuration.Requires3DS = false
				now := s.now()
				// Both requests must pass the initial lookup before either can write.
				var entered atomic.Int32
				ready := make(chan struct{})
				s.now = func() time.Time {
					switch entered.Add(1) {
					case 1:
						select {
						case <-ready:
						case <-time.After(5 * time.Second):
							t.Error("requests failed to overlap")
						}
					case 2:
						close(ready)
					}
					return now
				}
				replies := make(chan *httptest.ResponseRecorder, 2)
				for i := 0; i < 2; i++ {
					form := savedCardForm()
					field := "amount"
					if path == checkoutPath {
						form = validSessionForm("1500")
						field = "line_items[0][price_data][unit_amount]"
					}
					if conflict && i == 1 {
						form.Set(field, "1600")
					}
					go func() {
						w := httptest.NewRecorder()
						s.ServeHTTP(w, authenticatedFormRequest("POST", path, form, "same"))
						replies <- w
					}()
				}
				first, second := <-replies, <-replies
				if first.Code > second.Code {
					first, second = second, first
				}
				if first.Code != 200 || conflict && second.Code != 409 || !conflict && (second.Code != 200 || first.Body.String() != second.Body.String()) {
					t.Errorf("concurrent responses %d and %d, same payload=%v", first.Code, second.Code, first.Body.String() == second.Body.String())
				}
				if len(s.intents) != 1 || len(s.sessions) != 1 || len(s.idempotency) != 1 || path == intentPath && len(s.events) != 1 {
					t.Fatalf("persisted %d intents, %d sessions, %d keys and %d events", len(s.intents), len(s.sessions), len(s.idempotency), len(s.events))
				}
			})
		}
	}
}

func TestOptionalKeysDoNotMergeDistinctPayments(t *testing.T) {
	s := newBoundaryServer(t)
	s.config.RequireIdempotency = false
	s.configuration.Requires3DS = false
	for i := 0; i < 2; i++ {
		form := savedCardForm()
		form.Set("capture_method", "manual")
		var intent PaymentIntent
		decodeJSON(t, stripePost(t, s, intentPath, "", form, 200), &intent)
		stripePost(t, s, intentPath+"/"+intent.ID+"/capture", "", nil, 200)
		stripePost(t, s, "/v1/refunds", "", url.Values{"payment_intent": {intent.ID}}, http.StatusOK)
	}
	if len(s.idempotency) != 0 || len(s.intents) != 2 || len(s.refunds) != 2 {
		t.Fatalf("unexpected reuse: %v", s.idempotency)
	}
}
func TestStripeCreationInputAndReplay(t *testing.T) {
	s := newBoundaryServer(t)
	for _, p := range []string{checkoutPath, intentPath, intentPath + "/missing/capture", "/v1/refunds"} {
		simulatorRequest(t, s, "POST", p, "", false, 401)
		stripePost(t, s, p, "", nil, 400)
		r := authenticatedFormRequest("POST", p, nil, "invalid")
		r.Body = io.NopCloser(strings.NewReader("%"))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "Invalid form body") {
			t.Errorf("%s: %d %v", p, w.Code, w.Body)
		}
	}
	for _, p := range []string{checkoutPath + "/missing", intentPath + "/missing", "/v1/refunds/missing"} {
		simulatorRequest(t, s, "GET", p, "", false, 401)
		simulatorRequest(t, s, "GET", p, "", true, 404)
	}
	for _, item := range [][2]string{{"amount", "text"}, {"amount", "0"}, {"currency", " "}, {"payment_method", ""}, {"payment_method", "unknown"}, {"capture_method", "now"}, {"confirm", "false"}, {"return_url", "/relative"}} {
		form := savedCardForm()
		form.Set(item[0], item[1])
		stripePost(t, s, intentPath, "invalid", form, 400)
	}
	if len(s.sessions)+len(s.events)+len(s.intents)+len(s.idempotency) != 0 {
		t.Fatal("rejected request was persisted")
	}
	s.configuration.Requires3DS = false
	for i, method := range []string{"", "automatic_async", "manual"} {
		key := "saved-" + method
		f := savedCardForm()
		f.Set("capture_method", method)
		b := stripePost(t, s, intentPath, key, f, 200)
		var intent PaymentIntent
		decodeJSON(t, b, &intent)
		if intent.Amount != 1500 || intent.Currency != "eur" || intent.ClientReferenceID != "checkout" || intent.Livemode || intent.NextAction != nil {
			t.Fatal("invalid intent", intent)
		}
		if method == "manual" {
			if intent.Status != "requires_capture" || intent.AmountCapturable != 1500 || intent.AmountReceived != 0 {
				t.Fatal(intent)
			}
		} else if intent.Status != "succeeded" || intent.AmountReceived != 1500 || intent.AmountCapturable != 0 {
			t.Fatal(intent)
		}
		if replay := stripePost(t, s, intentPath, key, f, 200); string(replay) != string(b) {
			t.Fatal("different replay")
		}
		f.Set("amount", "2000")
		stripePost(t, s, intentPath, key, f, 409)
		if len(s.events) != i+1 {
			t.Fatal("duplicate event")
		}
		if method != "manual" {
			stripePost(t, s, intentPath+"/"+intent.ID+"/cancel", "invalid", nil, 409)
			stripePost(t, s, intentPath+"/"+intent.ID+"/capture", "invalid", nil, 409)
		}
	}
	for _, method := range []string{"", "automatic_async"} {
		f := validSessionForm("100")
		f.Set("payment_intent_data[capture_method]", method)
		var session CheckoutSession
		decodeJSON(t, stripePost(t, s, checkoutPath, "checkout-"+method, f, 200), &session)
		current := s.sessions[session.ID]
		simulatorRequest(t, s, "POST", "/test/sessions/"+session.ID+"/complete?format=json&token="+current.ControlToken, "", false, 200)
		if s.intents[current.PaymentIntent].Status != "succeeded" || current.PaymentStatus != "paid" {
			t.Fatal("automatic checkout not captured")
		}
	}
	f := savedCardForm()
	key := "orphaned"
	s.idempotency[key] = idempotencyRecord{RequestHash: sha256Hex([]byte(f.Encode())), SessionID: "unavailable"}
	stripePost(t, s, intentPath, key, f, 409)
	s.sessions["unavailable"] = &CheckoutSession{PaymentIntent: "missing"}
	stripePost(t, s, intentPath, key, f, 409)
}

func TestCaptureExpirationRefundsAndRecovery(t *testing.T) {
	s := newBoundaryServer(t)
	s.configuration.Requires3DS = false
	saved := func(key string) *PaymentIntent {
		f := savedCardForm()
		f.Set("capture_method", "manual")
		var intent PaymentIntent
		decodeJSON(t, stripePost(t, s, intentPath, key, f, 200), &intent)
		return s.intents[intent.ID]
	}
	legacy := saved("legacy")
	legacy.CaptureBefore = 0
	stripePost(t, s, intentPath+"/"+legacy.ID+"/capture", "legacy-capture", nil, 200)
	if legacy.AmountReceived != 1500 {
		t.Fatal("capture without a deadline was treated as expired")
	}
	first := saved("first")
	second := saved("second")
	capture := func(id string) string { return intentPath + "/" + id + "/capture" }
	refund := url.Values{"payment_intent": {first.ID}}
	stripePost(t, s, "/v1/refunds", "refund", nil, 404)
	stripePost(t, s, "/v1/refunds", "refund", refund, 409)
	stripePost(t, s, capture("missing"), "capture", nil, 404)
	for _, amount := range []string{"x", "0", "1501"} {
		stripePost(t, s, capture(first.ID), "capture", url.Values{"amount_to_capture": {amount}}, 400)
	}
	stripePost(t, s, capture(first.ID), "capture", nil, 200)
	stripePost(t, s, capture(second.ID), "capture", nil, 409)
	stripePost(t, s, capture(first.ID), "capture", url.Values{"amount_to_capture": {"10"}}, 409)
	if first.AmountReceived != 1500 || first.AmountCapturable != 0 {
		t.Fatal("wrong capture")
	}
	for _, amount := range []string{"x", "0", "1501"} {
		refund.Set("amount", amount)
		stripePost(t, s, "/v1/refunds", "refund", refund, 400)
	}
	refund.Del("amount")
	var result StripeRefund
	data := stripePost(t, s, "/v1/refunds", "refund", refund, 200)
	decodeJSON(t, data, &result)
	if result.Amount != 1500 || first.AmountRefunded != 1500 || string(data) != string(stripePost(t, s, "/v1/refunds", "refund", refund, 200)) {
		t.Fatal("full refund not idempotent")
	}
	simulatorRequest(t, s, "GET", "/v1/refunds/"+result.ID, "", true, 200)
	stripePost(t, s, "/v1/refunds", "refund", nil, 409)
	stripePost(t, s, "/v1/refunds", "more", refund, 400)
	delete(s.refunds, result.ID)
	stripePost(t, s, "/v1/refunds", "refund", refund, 409)
	result.PaymentIntent = "unrelated"
	s.refunds[result.ID] = &result
	stripePost(t, s, "/v1/refunds", "refund", refund, 409)
	second.CaptureBefore = s.now().Unix()
	stripePost(t, s, capture(second.ID), "expire", nil, 200)
	if second.Status != "canceled" || second.AmountCapturable != 0 || second.CancellationReason != "abandoned" {
		t.Fatal("expired hold captured")
	}
	r := authenticatedFormRequest("POST", "/", nil, "bad")
	r.SetPathValue("intentID", second.ID)
	w := httptest.NewRecorder()
	s.mutatePaymentIntent(w, r, "unknown")
	if w.Code != 400 {
		t.Fatal("unknown operation accepted")
	}
	pending := createTestSession(t, s, "pending", "100")
	stripePost(t, s, intentPath+"/"+pending.PaymentIntent+"/cancel", "cancel", nil, 200)
}

func TestBankChallengeOutcomesAndWaitPages(t *testing.T) {
	for _, tc := range []struct{ outcome, result string }{{"decline", "Declined"}, {"cancel", "Canceled"}, {"timeout", "Timed out"}, {"approve", "Approved"}} {
		t.Run(tc.outcome, func(t *testing.T) {
			s := newBoundaryServer(t)
			s.configuration.Requires3DS = true
			var intent PaymentIntent
			decodeJSON(t, stripePost(t, s, intentPath, "bank", savedCardForm(), 200), &intent)
			if intent.Status != "requires_action" || intent.NextAction == nil || len(s.events) != 0 {
				t.Fatal("payment settled before 3DS")
			}
			session := s.sessions[s.idempotency["bank"].SessionID]
			page := "/bank-auth/" + session.ID
			query := "?token=" + session.ControlToken
			api := "/test/bank-auth/" + session.ID + "/"
			simulatorRequest(t, s, "GET", page+"?token=wrong", "", false, 404)
			simulatorRequest(t, s, "POST", api+"approve?token=wrong", "", false, 404)
			simulatorRequest(t, s, "POST", api+"bad"+query, "", false, 400)
			simulatorRequest(t, s, "POST", api+tc.outcome+query+"&format=json", "", false, 200)
			body := simulatorRequest(t, s, "GET", page+query, "", false, 200)
			if !strings.Contains(string(body), tc.result) {
				t.Fatal("missing bank outcome", tc.result)
			}
			simulatorRequest(t, s, "POST", api+tc.outcome+query, "", false, 409)
			if tc.outcome == "approve" && s.intents[intent.ID].AmountReceived != 1500 {
				t.Fatal("approved payment not captured")
			}
		})
	}
}

func TestCheckoutOutcomesAndFailureRollback(t *testing.T) {
	for _, step := range []string{"unkeyed capture", "unkeyed refund", "checkout", "authorization", "fail", "bank", "bank timeout", "capture", "refund", "intent", "pending intent"} {
		t.Run(step, func(t *testing.T) {
			s := newBoundaryServer(t)
			s.configuration.Requires3DS = step == "pending intent"
			if step == "checkout" || step == "intent" || step == "pending intent" {
				s.Close()
				if step == "checkout" {
					stripePost(t, s, checkoutPath, "new", validSessionForm("100"), 500)
				} else {
					stripePost(t, s, intentPath, "new", savedCardForm(), 500)
				}
				if len(s.sessions)+len(s.intents)+len(s.idempotency)+len(s.events)+len(s.eventOrder) != 0 {
					t.Fatal("failed creation leaked state")
				}
				return
			}
			session := createTestSession(t, s, "key", "1500")
			query := "?token=" + session.ControlToken
			path := "/test/sessions/" + session.ID + "/"
			bank := "/test/bank-auth/" + session.ID + "/approve" + query
			intent := s.intents[session.PaymentIntent]
			switch step {
			case "bank", "bank timeout":
				requireBankAction(t, s, session)
				if step == "bank timeout" {
					intent.Created -= 1000
				}
			case "capture", "unkeyed capture", "refund", "unkeyed refund":
				authorizeSession(t, s, session)
				if step == "refund" || step == "unkeyed refund" {
					stripePost(t, s, intentPath+"/"+intent.ID+"/capture", "capture", nil, 200)
				}
			}
			events, keys, before := len(s.events), len(s.idempotency), intent.Status
			s.Close()
			switch step {
			case "bank", "bank timeout":
				simulatorRequest(t, s, "POST", bank, "", false, 500)
			case "capture", "unkeyed capture", "refund", "unkeyed refund":
				operation, unkeyed := strings.CutPrefix(step, "unkeyed ")
				key := operation
				if unkeyed {
					s.config.RequireIdempotency = false
					key = ""
				}
				if operation == "capture" {
					stripePost(t, s, intentPath+"/"+intent.ID+"/capture", key, nil, 500)
					break
				}
				stripePost(t, s, "/v1/refunds", key, url.Values{"payment_intent": {intent.ID}}, 500)
			case "authorization":
				simulatorRequest(t, s, "POST", path+"authorize"+query, "", false, 500)
			case "fail":
				simulatorRequest(t, s, "POST", path+"fail"+query, "", false, 500)
			}
			if len(s.events) != events || len(s.eventOrder) != events || len(s.idempotency) != keys || intent.Status != before || len(s.refunds) != 0 || intent.AmountRefunded != 0 {
				t.Fatalf("rollback failed: %s to %s", before, intent.Status)
			}
		})
	}
}

func TestUnavailableCheckoutActions(t *testing.T) {
	s := newBoundaryServer(t)
	session := createTestSession(t, s, "key", "500")
	query := "?token=" + session.ControlToken
	action := "/test/sessions/" + session.ID + "/"
	bank := "/test/bank-auth/" + session.ID + "/approve" + query
	for _, path := range []string{"/test/sessions/missing/fail", action + "fail", "/test/bank-auth/missing/approve"} {
		simulatorRequest(t, s, "POST", path, "", false, 404)
	}
	simulatorRequest(t, s, "GET", "/checkout/"+session.ID, "", false, 404)
	simulatorRequest(t, s, "POST", action+"bad"+query, "", false, 400)
	simulatorRequest(t, s, "POST", action+"cancel"+query, "", false, 303)
	simulatorRequest(t, s, "POST", bank, "", false, 409)
	intent := s.intents[session.PaymentIntent]
	delete(s.intents, session.PaymentIntent)
	simulatorRequest(t, s, "POST", action+"fail"+query, "", false, 500)
	simulatorRequest(t, s, "POST", bank, "", false, 409)
	simulatorRequest(t, s, "GET", "/bank-auth/"+session.ID+query, "", false, 404)
	s.intents[session.PaymentIntent] = intent
	requireBankAction(t, s, session)
	s.sessions[session.ID].Status = "expired"
	simulatorRequest(t, s, "POST", bank, "", false, 409)
	simulatorRequest(t, s, "GET", "/bank-auth/"+session.ID+query, "", false, 200)
	s.sessions[session.ID].Status = "open"
	intent.Created -= 1000
	simulatorRequest(t, s, "POST", bank, "", false, 303)
	simulatorRequest(t, s, "GET", "/bank-auth/"+session.ID+query, "", false, 200)
	simulatorRequest(t, s, "POST", action+"complete"+query, "", false, 409)
}
