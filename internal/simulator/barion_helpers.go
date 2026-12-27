package simulator

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultCapturePeriod = 7 * 24 * time.Hour

func authorizeBarionPayment(payment *BarionPayment, now time.Time) {
	payment.Status = "Authorized"
	payment.FundingSource = "BankCard"
	payment.PaymentMethod = "BankCard"
	period := payment.DelayedCapturePeriod
	if period == 0 { // Existing simulator databases predate per-payment capture periods.
		period = defaultCapturePeriod
	}
	payment.DelayedCaptureUntil = now.Add(period).Format(time.RFC3339)
	payment.LastOperation = "authorize"
	for index := range payment.Transactions {
		payment.Transactions[index].Status = "Authorized"
	}
}

func completeBarionPayment(payment *BarionPayment, now time.Time) {
	payment.Status = "Succeeded"
	payment.FundingSource = "BankCard"
	payment.PaymentMethod = "BankCard"
	payment.DelayedCaptureUntil = ""
	payment.CompletedAt = now.Format(time.RFC3339)
	payment.LastOperation = "capture"
	for index := range payment.Transactions {
		payment.Transactions[index].Status = "Succeeded"
	}
}

func approveBarionPayment(payment *BarionPayment, now time.Time) {
	if payment.PaymentType == "Immediate" {
		completeBarionPayment(payment, now)
		return
	}
	authorizeBarionPayment(payment, now)
}

func (s *Server) authorizeBarion(bodyKey string, headerKey string) bool {
	key := firstNonBlank(headerKey, bodyKey)
	s.mu.RLock()
	credential := s.configuration.BarionCredential
	s.mu.RUnlock()
	return constantTimeEqual(key, s.config.BarionPOSKey) ||
		(strings.TrimSpace(credential) != "" && constantTimeEqual(key, credential))
}

func (s *Server) authorizedBarionBrowserPayment(r *http.Request, requiredStatus string) *BarionPayment {
	s.mu.RLock()
	payment := cloneBarionPayment(s.barionPayments[r.PathValue("paymentID")])
	s.mu.RUnlock()
	if payment == nil || !constantTimeEqual(r.URL.Query().Get("token"), payment.ControlToken) {
		return nil
	}
	if requiredStatus != "" && payment.Status != requiredStatus {
		return nil
	}
	return payment
}

func (s *Server) barionPaymentAuditsLocked() []BarionPaymentAudit {
	ids := make([]string, 0, len(s.barionPayments))
	for id := range s.barionPayments {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	result := make([]BarionPaymentAudit, 0, len(ids))
	for _, id := range ids {
		payment := s.barionPayments[id]
		result = append(result, BarionPaymentAudit{
			PaymentID: payment.PaymentID, PaymentRequestID: payment.PaymentRequestID,
			Status: payment.Status, Total: payment.Total, Currency: payment.Currency,
			DelayedCaptureUntil: payment.DelayedCaptureUntil,
			Transactions:        slices.Clone(payment.Transactions), Refunds: slices.Clone(payment.Refunds),
			LastOperation:    payment.LastOperation,
			CallbackDelivery: payment.CallbackDelivery,
		})
	}
	return result
}

func cloneBarionPayment(payment *BarionPayment) *BarionPayment {
	if payment == nil {
		return nil
	}
	clone := *payment
	clone.AllowedFundingSources = slices.Clone(payment.AllowedFundingSources)
	clone.Transactions = slices.Clone(payment.Transactions)
	clone.Refunds = slices.Clone(payment.Refunds)
	for index := range clone.Transactions {
		clone.Transactions[index].Items = slices.Clone(payment.Transactions[index].Items)
	}
	return &clone
}

func barionPaymentStateFor(payment *BarionPayment) *BarionPayment {
	clone := cloneBarionPayment(payment)
	if clone == nil {
		return nil
	}
	for _, refund := range clone.Refunds {
		clone.Transactions = append(clone.Transactions, BarionPaymentTransaction{
			TransactionID: refund.TransactionID, POSTransactionID: refund.POSTransactionID,
			Total: refund.Amount, Currency: clone.Currency, Comment: refund.Comment,
			Status: refund.Status, TransactionType: "Refund",
		})
	}
	return clone
}

func barionStartResponseFor(payment *BarionPayment) barionStartResponse {
	return barionStartResponse{
		PaymentID: payment.PaymentID, PaymentRequestID: payment.PaymentRequestID,
		Status: payment.Status, GatewayURL: payment.GatewayURL,
		CallbackURL: payment.CallbackURL, RedirectURL: payment.RedirectURL,
		Transactions: slices.Clone(payment.Transactions), Errors: []barionAPIError{},
	}
}

func barionFinishResponseFor(payment *BarionPayment) barionFinishResponse {
	return barionFinishResponse{
		IsSuccessful: true, PaymentID: payment.PaymentID,
		PaymentRequestID: payment.PaymentRequestID, Status: payment.Status,
		Transactions: slices.Clone(payment.Transactions), Errors: []barionAPIError{},
	}
}

func decodeLimitedJSON(r *http.Request, target any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return decoder.Decode(target)
}

func writeBarionError(w http.ResponseWriter, status int, code string, description string) {
	writeJSON(w, status, map[string]any{
		"Errors": []barionAPIError{{ErrorCode: code, Title: code, Description: description}},
	})
}

var barionDuration = regexp.MustCompile(`^([0-9]+)\.([0-9]{1,2}):([0-9]{1,2}):([0-9]{1,2})$`)

func parseBarionDuration(raw string, fallback time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	parts := barionDuration.FindStringSubmatch(raw)
	if parts == nil {
		return 0, fmt.Errorf("invalid Barion duration")
	}
	days, err := strconv.ParseUint(parts[1], 10, 32)
	h, _ := strconv.Atoi(parts[2])
	m, _ := strconv.Atoi(parts[3])
	sec, _ := strconv.Atoi(parts[4])
	if err != nil || h > 23 || m > 59 || sec > 59 {
		return 0, fmt.Errorf("invalid Barion duration")
	}
	return time.ParseDuration(fmt.Sprintf("%dh%dm%ds", days*24+uint64(h), m, sec))
}

func validMoney(value float64) bool {
	return value >= 0 && !math.IsInf(value, 0) && !math.IsNaN(value)
}

func validGUID(value string) bool {
	return guidPattern.MatchString(strings.TrimSpace(value))
}

func randomGUID() string {
	raw := randomHex(16)
	return fmt.Sprintf("%s-%s-4%s-8%s-%s", raw[0:8], raw[8:12], raw[13:16], raw[17:20], raw[20:32])
}

func appendURLQuery(rawURL string, key string, value string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	query := parsed.Query()
	query.Set(key, value)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
