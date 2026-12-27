package simulator

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func capturedFixture(s *Server) *BarionPayment {
	p := &BarionPayment{PaymentID: randomGUID(), Status: "Succeeded", LastOperation: "capture", Total: 10, Currency: "EUR", Transactions: []BarionPaymentTransaction{{TransactionID: "line", Total: 10, OriginalTotal: 14, Status: "Succeeded"}, {TransactionID: "fee", Total: 0}}}
	s.barionPayments[p.PaymentID] = p
	return p
}

func TestBarionRefundBatchSharesRemainingAmount(t *testing.T) {
	s := newBoundaryServer(t)
	p := capturedFixture(s)
	p.Refunds = []BarionRefundTransaction{{TransactionID: "line", Amount: 1, POSTransactionID: "before"}}
	key := randomGUID()
	q := barionRefundRequest{POSKey: defaultBarionPOSKey, PaymentID: p.PaymentID, TransactionsToRefund: []barionTransactionToRefund{
		{TransactionID: "line", POSTransactionID: "first", AmountToRefund: 6},
		{TransactionID: "line", POSTransactionID: "second", AmountToRefund: 4},
	}}
	if w := barionRefundRequestForTest(t, s, q, key); w.Code != 400 || len(p.Refunds) != 1 || len(s.idempotency) != 0 {
		t.Fatalf("combined refund exceeds remaining 9: HTTP %d, stored %d rows", w.Code, len(p.Refunds))
	}
	q.TransactionsToRefund[1].AmountToRefund = 3
	for i := 0; i < 2; i++ {
		w := barionRefundRequestForTest(t, s, q, key)
		var result barionRefundResponse
		decodeJSON(t, w.Body.Bytes(), &result)
		if w.Code != 200 || len(result.RefundedTransactions) != 2 || len(p.Refunds) != 3 {
			t.Fatal("exact remaining refund rejected or duplicated", w.Code, len(p.Refunds))
		}
	}
	r := httptest.NewRequest("GET", "/v4/payment/"+p.PaymentID+"/paymentstate", nil)
	r.Header.Set("x-pos-key", defaultBarionPOSKey)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var view BarionPayment
	decodeJSON(t, w.Body.Bytes(), &view)
	if w.Code != 200 || len(view.Transactions) != 5 || len(p.Transactions) != 2 {
		t.Fatal("refunds lost or added to stored transactions", w.Code, len(view.Transactions))
	}
	for i, refund := range p.Refunds {
		tx := view.Transactions[i+len(p.Transactions)]
		if tx.TransactionType != "Refund" || tx.Total != refund.Amount || tx.POSTransactionID != refund.POSTransactionID {
			t.Fatal(tx)
		}
	}
	q.TransactionsToRefund = q.TransactionsToRefund[:1]
	if w := barionRefundRequestForTest(t, s, q, key); w.Code != 409 {
		t.Fatal("different refund replay", w.Code)
	}
	if w := barionRefundRequestForTest(t, s, q, randomGUID()); w.Code != 400 {
		t.Fatal("refunded past captured amount")
	}
}

func TestBarionRefundGuardsAndRollback(t *testing.T) {
	s := newBoundaryServer(t)
	p := capturedFixture(s)
	tx := barionTransactionToRefund{TransactionID: "line", AmountToRefund: 2, POSTransactionID: "one"}
	key := randomGUID()
	refund := func(key string, status int, lines ...barionTransactionToRefund) {
		t.Helper()
		q := barionRefundRequest{PaymentID: p.PaymentID, POSKey: defaultBarionPOSKey, TransactionsToRefund: lines}
		if w := barionRefundRequestForTest(t, s, q, key); w.Code != status {
			t.Fatalf("refund %d, want %d", w.Code, status)
		}
	}
	refund("", 400, tx)
	refund("invalid", 400, tx)
	refund(key, 400)
	for _, other := range []barionTransactionToRefund{
		tx, {TransactionID: "line", AmountToRefund: 1}, {TransactionID: "bad", POSTransactionID: "two", AmountToRefund: 1},
		{TransactionID: "line", POSTransactionID: "two", AmountToRefund: -1}, {TransactionID: "line", POSTransactionID: "two"},
	} {
		refund(key, 400, tx, other)
	}
	p.Status = "Authorized"
	refund(key, 409, tx)
	p.Status, p.LastOperation = "Succeeded", "cancel_authorization"
	refund(key, 409, tx)
	p.LastOperation = "capture"
	delete(s.barionPayments, p.PaymentID)
	refund(key, 404, tx)
	s.barionPayments[p.PaymentID] = p
	s.config.RequireIdempotency = false
	refund("", 200, tx)
	tx.POSTransactionID = "two"
	refund(key, 200, tx)
	delete(s.barionPayments, p.PaymentID)
	refund(key, 409, tx)
	s.barionPayments[p.PaymentID] = &BarionPayment{PaymentID: "other"}
	refund(key, 409, tx)
	s.barionPayments[p.PaymentID] = p
	previous := cloneBarionPayment(p)
	s.Close()
	tx.POSTransactionID = "three"
	refund(randomGUID(), 500, tx)
	if !reflect.DeepEqual(p, previous) || len(s.idempotency) != 1 {
		t.Fatal("partial refund persisted")
	}
}

func TestBarionFixtureRestorationScopesRefundRecords(t *testing.T) {
	for _, fail := range []bool{false, true} {
		s := newBoundaryServer(t)
		p := capturedFixture(s)
		p.Refunds = []BarionRefundTransaction{{Amount: 2, TransactionID: "line"}}
		s.idempotency["barion-refund:one"] = idempotencyRecord{SessionID: p.PaymentID}
		s.idempotency["barion-refund:two"] = idempotencyRecord{SessionID: "other"}
		s.idempotency["refund:three"] = idempotencyRecord{SessionID: p.PaymentID}
		want := 200
		if fail {
			s.Close()
			want = 500
		}
		simulatorRequest(t, s, "PUT", "/myscoutee/v1/test-fixtures/barion-payments/"+p.PaymentID+"/captured", "", true, want)
		_, present := s.idempotency["barion-refund:one"]
		if present != fail || s.idempotency["barion-refund:two"].SessionID != "other" || s.idempotency["refund:three"].SessionID != p.PaymentID {
			t.Fatal("unrelated retries lost")
		}
		if fail && (p.Total != 10 || len(p.Refunds) != 1) || !fail && (p.Total != 14 || len(p.Refunds) != 0) {
			t.Fatal("inconsistent restoration", p)
		}
	}
}

func TestBarionInvalidControlAndPaymentRequests(t *testing.T) {
	s := newBoundaryServer(t)
	for _, op := range []string{"Refund", "Capture", "CancelAuthorization", "Start"} {
		simulatorRequest(t, s, "POST", "/v2/Payment/"+op, "{", false, 400)
		simulatorRequest(t, s, "POST", "/v2/Payment/"+op, "{}", false, 401)
	}
	simulatorRequest(t, s, "GET", "/v4/Payment/missing/PaymentState", "", false, 401)
	r := httptest.NewRequest("GET", "/v4/Payment/missing/PaymentState", nil)
	r.Header.Set("x-pos-key", defaultBarionPOSKey)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
	for _, op := range []string{"Capture", "CancelAuthorization"} {
		q := barionFinishRequest{POSKey: defaultBarionPOSKey, PaymentID: "missing"}
		path := "/v2/Payment/" + op
		if w := barionJSONRequest(t, s, path, q); w.Code != 404 {
			t.Fatal(op, w.Code)
		}
		p := capturedFixture(s)
		q.PaymentID = p.PaymentID
		if w := barionJSONRequest(t, s, path, q); w.Code != map[string]int{"Capture": 200, "CancelAuthorization": 409}[op] {
			t.Fatal(op, w.Code)
		}
		p.LastOperation = "refund"
		if w := barionJSONRequest(t, s, path, q); w.Code != 409 {
			t.Fatal(op, w.Code)
		}
	}
}
