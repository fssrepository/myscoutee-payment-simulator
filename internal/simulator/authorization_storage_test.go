package simulator

import (
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProviderAuthorizationTimeoutRollback(t *testing.T) {
	for _, provider := range []string{"stripe", "barion"} {
		t.Run(provider, func(t *testing.T) {
			s := newBoundaryServer(t)
			created := s.now().Add(-4 * time.Minute)
			session := &CheckoutSession{ID: "test", Status: "open", PaymentIntent: "payment", ControlToken: "test"}
			intent := &PaymentIntent{ID: "payment", Created: created.Unix(), Status: "requires_action"}
			p := &BarionPayment{PaymentID: "test", Status: "InProgress", LastOperation: "customer_action_required", CreatedAt: created.Format(time.RFC3339), ControlToken: "test", Transactions: []BarionPaymentTransaction{{Status: "Started"}}}
			s.sessions["test"], s.intents["payment"], s.barionPayments["test"] = session, intent, p
			a, b, c := cloneSession(session), clonePaymentIntent(intent), cloneBarionPayment(p)
			s.Close()
			simulatorRequest(t, s, "GET", "/public/payment-authorizations/"+provider+"/test?token=test", "", false, 500)
			if !reflect.DeepEqual(a, session) || !reflect.DeepEqual(b, intent) || !reflect.DeepEqual(c, p) || len(s.events)+len(s.eventOrder) != 0 {
				t.Fatal("failed authorization expiry leaked")
			}
		})
	}
}

func TestAuthorizationListAndMissingReferences(t *testing.T) {
	s := newBoundaryServer(t)
	if stripeAuthorizationStatus(nil) != "failed" || barionAuthorizationStatus(nil) != "failed" || barionAuthorizationTimedOut(nil, s.now()) || barionPaymentStateFor(nil) != nil {
		t.Fatal("missing authorization")
	}
	for status, want := range map[string]string{"requires_capture": "authorized", "succeeded": "captured", "canceled": "cancelled"} {
		if stripeAuthorizationStatus(&PaymentIntent{Status: status}) != want {
			t.Fatal(status)
		}
	}
	if barionAuthorizationStatus(&BarionPayment{Status: "unknown"}) != "failed" {
		t.Fatal("invalid Barion status")
	}
	s.sessions["missing"] = &CheckoutSession{ID: "missing", Status: "open", PaymentIntent: "missing", ControlToken: "test"}
	s.sessions["new"] = &CheckoutSession{ID: "new", Status: "open", PaymentIntent: "new", ControlToken: "test"}
	s.intents["new"] = &PaymentIntent{ID: "new", Status: "requires_payment_method"}
	s.sessions["closed"] = &CheckoutSession{Status: "complete"}
	s.barionPayments["abandoned"] = &BarionPayment{Status: "InProgress", PaymentID: "abandoned", ControlToken: "test"}
	for _, path := range []string{"/payment-wait/stripe/absent", "/payment-wait/stripe/missing", "/payment-wait/stripe/new", "/payment-wait/barion/abandoned", "/public/payment-authorizations/stripe/missing", "/public/payment-authorizations/stripe/absent", "/public/payment-authorizations/barion/absent"} {
		simulatorRequest(t, s, "GET", path, "", false, 404)
	}
	simulatorRequest(t, s, "GET", "/public/payment-authorizations/barion/abandoned?token=test", "", false, 200)
	s.barionPayments["absent"] = nil
	s.sessions["absent"] = nil
	s.registrations["absent"] = nil
	s.barionPayments["closed"] = &BarionPayment{Status: "Succeeded"}
	s.registrations["expired"] = &PaymentMethodRegistration{Status: "pending", Awaiting3DS: true, ThreeDSExpires: s.now().Unix() - 10}
	s.registrations["finished"] = &PaymentMethodRegistration{Status: "completed"}
	s.registrations["unconfirmed"] = &PaymentMethodRegistration{Status: "pending"}
	s.registrations["waiting"] = &PaymentMethodRegistration{ID: "waiting", Status: "pending", Awaiting3DS: true, CreatedAt: 30}
	s.registrations["recent"] = &PaymentMethodRegistration{ID: "recent", Status: "pending", Awaiting3DS: true, CreatedAt: 40}
	s.registrations["first"] = &PaymentMethodRegistration{ID: "first", Status: "pending", Awaiting3DS: true, CreatedAt: 10}
	items := s.pendingAuthorizationsLocked()
	if len(items) != 3 || items[0].ID != "recent" || items[1].ID != "waiting" || items[2].ID != "first" {
		t.Fatalf("incorrect pending items %v", items)
	}
}

func TestBarionOneClickApprovalAndTiming(t *testing.T) {
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer callback.Close()
	s := newBoundaryServer(t)
	s.registrations["saved"] = &PaymentMethodRegistration{Provider: "barion", ProviderToken: "saved", Status: "completed"}
	for _, kind := range []string{"Immediate", "DelayedCapture"} {
		for _, auth := range []bool{false, true} {
			s.configuration.Requires3DS = auth
			q := delayedPayment(callback.URL)
			q.PaymentRequestID = randomGUID()
			q.PaymentType = kind
			q.RecurrenceType, q.RecurrenceID = "OneClickPayment", "saved"
			w := barionJSONRequest(t, s, "/v2/Payment/Start", q)
			if w.Code != 200 {
				t.Fatal(kind, w.Body)
			}
			var result barionStartResponse
			decodeJSON(t, w.Body.Bytes(), &result)
			p := s.barionPayments[result.PaymentID]
			if auth {
				if p.Status != "InProgress" || !strings.Contains(p.GatewayURL, "payment-wait/barion/") {
					t.Fatal("missing challenge")
				}
				simulatorRequest(t, s, "POST", "/test/barion/bank-auth/"+p.PaymentID+"/approve?token="+p.ControlToken, "", false, 303)
			}
			if kind == "Immediate" && p.Status != "Succeeded" || kind == "DelayedCapture" && p.Status != "Authorized" {
				t.Fatal(kind, p.Status)
			}
			q.Transactions[0].Total++
			if conflict := barionJSONRequest(t, s, "/v2/Payment/Start", q); conflict.Code != 409 {
				t.Fatal("mismatched Barion payment replay")
			}
		}
	}
	for _, change := range []func(*barionStartRequest){
		func(q *barionStartRequest) { q.PaymentRequestID = strings.Repeat("x", 101) }, func(q *barionStartRequest) { q.RedirectURL = "/relative" },
		func(q *barionStartRequest) { q.DelayedCapturePeriod = "not a period" }, func(q *barionStartRequest) { q.PaymentWindow = "0.00:00:30" },
		func(q *barionStartRequest) { q.Transactions[0].POSTransactionID = " " }, func(q *barionStartRequest) {
			q.Transactions[0].Total = math.MaxFloat64
			q.Transactions[1].Total = math.MaxFloat64
		},
		func(q *barionStartRequest) { q.TraceID = "trace" }, func(q *barionStartRequest) { q.InitiateRecurrence = true },
		func(q *barionStartRequest) { q.RecurrenceType = "OneClickPayment" }, func(q *barionStartRequest) {
			q.RecurrenceType = "OneClickPayment"
			q.RecurrenceID = "saved"
			q.InitiateRecurrence = true
		},
	} {
		q := delayedPayment(callback.URL)
		change(&q)
		if w := barionJSONRequest(t, s, "/v2/Payment/Start", q); w.Code != 400 {
			t.Fatalf("unexpected start: %d", w.Code)
		}
	}
	for _, raw := range []string{"0.00:60:00", "0.00:00:60", "99999999999999999999999999999999.00:00:00"} {
		if _, err := parseBarionDuration(raw, time.Minute); err == nil {
			t.Fatal(raw)
		}
	}
	p := &BarionPayment{}
	authorizeBarionPayment(p, s.now())
	if p.DelayedCaptureUntil != s.now().Add(defaultCapturePeriod).Format(time.RFC3339) {
		t.Fatal("missing legacy deadline")
	}
	if appendURLQuery("%", "key", "value") != "%" {
		t.Fatal("unexpected URL rewrite")
	}
	s.Close()
	if w := barionJSONRequest(t, s, "/v2/Payment/Start", delayedPayment(callback.URL)); w.Code != 500 || s.barionRequestIndex["held"].PaymentID != "" || len(s.barionPayments) != 4 {
		t.Fatal("failed start not rolled back", w.Code)
	}
}

func TestBarionTransitionFailures(t *testing.T) {
	s := newBoundaryServer(t)
	p := capturedFixture(s)
	p.Status = "Started"
	p.ControlToken = "test"
	p.CreatedAt = s.now().Format(time.RFC3339)
	const query = "?token=test"
	gateway := "/test/barion/payments/" + p.PaymentID + "/"
	bank := "/test/barion/bank-auth/" + p.PaymentID + "/"
	simulatorRequest(t, s, "POST", gateway+"approve", "", false, 404)
	simulatorRequest(t, s, "POST", gateway+"bad"+query, "", false, 400)
	simulatorRequest(t, s, "POST", gateway+"approve"+query, "", false, 400)
	p.Status = "InProgress"
	p.LastOperation = "customer_action_required"
	simulatorRequest(t, s, "POST", gateway+"approve"+query, "", false, 409)
	for _, op := range []string{"authorize", "3ds"} {
		simulatorRequest(t, s, "POST", bank+op+query, "", false, 400)
	}
	req := httptest.NewRequest("GET", "/"+query, nil)
	req.SetPathValue("paymentID", p.PaymentID)
	if s.authorizedBarionBrowserPayment(req, "Started") != nil || s.authorizedBarionBrowserPayment(req, "InProgress") == nil {
		t.Fatal("payment status ignored")
	}
	p.CreatedAt = s.now().Add(-5 * time.Minute).Format(time.RFC3339)
	s.Close()
	before := cloneBarionPayment(p)
	simulatorRequest(t, s, "POST", bank+"approve"+query, "", false, 500)
	if !reflect.DeepEqual(before, p) {
		t.Fatal("timeout not restored")
	}
	p.Status = "Prepared"
	before = cloneBarionPayment(p)
	simulatorRequest(t, s, "POST", gateway+"cancel"+query, "", false, 500)
	if !reflect.DeepEqual(before, p) {
		t.Fatal("cancel not restored")
	}
	p.Status = "Authorized"
	before = cloneBarionPayment(p)
	q := barionFinishRequest{POSKey: defaultBarionPOSKey, PaymentID: p.PaymentID, Transactions: []barionTransactionToFinish{{TransactionID: "line", Total: 2}, {TransactionID: "fee", Total: 0}}}
	for _, op := range []string{"Capture", "CancelAuthorization"} {
		w := barionJSONRequest(t, s, "/v2/Payment/"+op, q)
		if w.Code != 500 || !reflect.DeepEqual(before, p) {
			t.Fatalf("failure on %s not restored: %d %v", op, w.Code, w.Body)
		}
	}
}
