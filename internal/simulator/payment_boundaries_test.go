package simulator

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func newBoundaryServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(testConfig(filepath.Join(t.TempDir(), "simulator.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func delayedPayment(callback string) barionStartRequest {
	return barionStartRequest{POSKey: defaultBarionPOSKey, PaymentType: "DelayedCapture", PaymentRequestID: "held", DelayedCapturePeriod: "0.00:01:00",
		CallbackURL: callback, RedirectURL: "https://shop.example/return", Currency: "EUR",
		Transactions: []barionStartTransaction{{POSTransactionID: "one", Total: 5}, {POSTransactionID: "two", Total: 6}}}
}

func TestBarionCaptureIsAtomicAndUsesRequestedDeadline(t *testing.T) {
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer callback.Close()
	s := newBoundaryServer(t)
	req := delayedPayment(callback.URL)
	w := barionJSONRequest(t, s, "/v2/Payment/Start", req)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var start barionStartResponse
	decodeJSON(t, w.Body.Bytes(), &start)
	payment := cloneBarionPayment(s.barionPayments[start.PaymentID])
	authorized := applyTestBarionOutcome(t, s, *payment, "authorize", false)
	if got, want := authorized.DelayedCaptureUntil, s.now().UTC().Add(time.Minute).Format(time.RFC3339); got != want {
		t.Errorf("release deadline %s, expected %s", got, want)
	}
	before := cloneBarionPayment(s.barionPayments[start.PaymentID])
	first := barionTransactionToFinish{TransactionID: authorized.Transactions[0].TransactionID, Total: 2, Comment: "partial"}
	second := barionTransactionToFinish{TransactionID: authorized.Transactions[1].TransactionID, Total: 3}
	for _, tc := range []struct {
		name string
		tx   []barionTransactionToFinish
	}{
		{"negative second amount", []barionTransactionToFinish{first, {TransactionID: second.TransactionID, Total: -1}}},
		{"second amount too large", []barionTransactionToFinish{first, {TransactionID: second.TransactionID, Total: 7}}},
		{"unknown second transaction", []barionTransactionToFinish{first, {TransactionID: "missing", Total: 1}}},
		{"missing transaction", []barionTransactionToFinish{first}},
		{"duplicate transaction", []barionTransactionToFinish{first, second, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := barionJSONRequest(t, s, "/v2/Payment/Capture", barionFinishRequest{POSKey: defaultBarionPOSKey, PaymentID: start.PaymentID, Transactions: tc.tx})
			if w.Code != 400 {
				t.Errorf("capture status %d", w.Code)
			}
			if !reflect.DeepEqual(before, cloneBarionPayment(s.barionPayments[start.PaymentID])) {
				t.Error("rejected capture changed the authorization")
			}
		})
	}
	valid := barionFinishRequest{POSKey: defaultBarionPOSKey, PaymentID: start.PaymentID, Transactions: []barionTransactionToFinish{second, first}}
	if w := barionJSONRequest(t, s, "/v2/Payment/Capture", valid); w.Code != 200 || s.barionPayments[start.PaymentID].Total != 5 {
		t.Fatal("valid retry lost original amounts")
	}
}

func TestBarionStartRejectsInvalidPaymentDetails(t *testing.T) {
	s := newBoundaryServer(t)
	for _, tc := range []struct {
		name, reason string
		change       func(*barionStartRequest)
	}{
		{"wrong key", "AuthenticationFailed", func(r *barionStartRequest) { r.POSKey = "" }},
		{"unsupported type", "InvalidPaymentType", func(r *barionStartRequest) { r.PaymentType = "Unknown" }},
		{"missing shop ID", "InvalidPaymentRequestId", func(r *barionStartRequest) { r.PaymentRequestID = " " }},
		{"relative callback", "InvalidUrl", func(r *barionStartRequest) { r.CallbackURL = "/callback" }},
		{"short capture", "InvalidDelayedCapturePeriod", func(r *barionStartRequest) { r.DelayedCapturePeriod = "0.00:00:59" }},
		{"long capture", "InvalidDelayedCapturePeriod", func(r *barionStartRequest) { r.DelayedCapturePeriod = "21.00:00:01" }},
		{"invalid clock", "InvalidPaymentWindow", func(r *barionStartRequest) { r.PaymentWindow = "0.24:00:00" }},
		{"trailing text", "InvalidPaymentWindow", func(r *barionStartRequest) { r.PaymentWindow = "0.01:00:00extra" }},
		{"long window", "InvalidPaymentWindow", func(r *barionStartRequest) { r.PaymentWindow = "7.00:00:01" }},
		{"missing currency", "InvalidTransactions", func(r *barionStartRequest) { r.Currency = "" }},
		{"missing items", "InvalidTransactions", func(r *barionStartRequest) { r.Transactions = nil }},
		{"duplicate transaction", "InvalidTransaction", func(r *barionStartRequest) { r.Transactions[1].POSTransactionID = "one" }},
		{"negative total", "InvalidTransaction", func(r *barionStartRequest) { r.Transactions[0].Total = -1 }},
		{"zero price", "InvalidTotal", func(r *barionStartRequest) { r.Transactions[0].Total = 0; r.Transactions[1].Total = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := delayedPayment("https://example.test/notify")
			tc.change(&req)
			w := barionJSONRequest(t, s, "/v2/Payment/Start", req)
			if w.Code < 400 || !strings.Contains(w.Body.String(), tc.reason) {
				t.Errorf("wrong status %d, expected %s", w.Code, tc.reason)
			}
		})
	}
	if len(s.barionPayments) != 0 || len(s.barionRequestIndex) != 0 {
		t.Error("failed start consumed payment ID")
	}
}

func TestSimulatorJSONRejectsTrailingValuesAndTruncation(t *testing.T) {
	for _, tail := range []string{"[]", "true", "{}", "not-json", "{", strings.Repeat(" ", 16<<10)} {
		req := httptest.NewRequest("POST", "/", strings.NewReader(`{"provider":"stripe"}`+tail))
		if err := decodeStrictJSON(req, &createPaymentMethodRegistrationRequest{}); err == nil {
			t.Errorf("accepted trailing data (%d bytes)", len(tail))
		}
	}
	if got := normalizeCardholderName(strings.Repeat("A", 63) + "ŐM"); !utf8.ValidString(got) || got != strings.Repeat("A", 63)+"Ő" {
		t.Error("truncated a multibyte cardholder name")
	}
}

func TestStripeCheckoutValidatesAllLineItems(t *testing.T) {
	s := newBoundaryServer(t)
	const unit = "line_items[0][price_data][unit_amount]"
	for i, tc := range []struct{ key, value string }{
		{"mode", "setup"}, {"cancel_url", "/cancel"}, {"success_url", " "}, {"payment_intent_data[capture_method]", "unsupported"},
		{unit, "-1"}, {unit, "1.2"}, {unit, ""}, {"line_items[0][quantity]", "0"}, {"line_items[0][price_data][currency]", " "}, {"line_items[0][price_data][product_data][name]", " "},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			form := validSessionForm("100")
			if tc.value == "" {
				form.Del(tc.key)
			} else {
				form.Set(tc.key, tc.value)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, authenticatedFormRequest("POST", "/v1/checkout/sessions", form, fmt.Sprint(i)))
			if w.Code != 400 {
				t.Errorf("bad checkout returned %d", w.Code)
			}
		})
	}
	for _, tc := range []struct {
		name, amount, currency, quantity string
		want                             int64
	}{
		{"valid", "50", "USD", "2", 200}, {"mixed", "50", "EUR", "1", 0}, {"overflow", "9223372036854775807", "usd", "1", 0}, {"multiplication overflow", "9223372036854775807", "usd", "2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := validSessionForm("100")
			form.Set("line_items[1][price_data][unit_amount]", tc.amount)
			form.Set("line_items[1][price_data][currency]", tc.currency)
			form.Set("line_items[1][quantity]", tc.quantity)
			form.Set("line_items[1][price_data][product_data][name]", "Second")
			total, _, items, err := parseLineItems(form)
			if tc.want == 0 && err == nil || tc.want > 0 && (err != nil || total != tc.want || len(items) != 2 || items[1].Name != "Second") {
				t.Fatalf("cart total %d error %v", total, err)
			}
		})
	}
}

func TestCancellationRollsBackOnWriteFailure(t *testing.T) {
	s := newBoundaryServer(t)
	row := &PaymentMethodRegistration{ID: "reg", Status: "pending", ControlToken: "test", URL: "http://localhost/register/reg", Awaiting3DS: true, ThreeDSExpires: s.now().Add(time.Minute).Unix(), ExpiresAt: s.now().Add(5 * time.Minute).Format(time.RFC3339)}
	s.registrations[row.ID] = row
	before := *row
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/public/payment-method-registrations/reg/cancel?token=test", nil))
	if w.Code != 500 || *row != before {
		t.Errorf("failed cancellation left status %s", row.Status)
	}
}
