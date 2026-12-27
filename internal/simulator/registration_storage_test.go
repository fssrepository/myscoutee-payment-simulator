package simulator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const publicCard = "/public/payment-method-registrations/card"
const confirmation = "/test/payment-method-registrations/card/approve"
const cardDetails = `{"cardNumber":"4242 4242 4242 4242","cardholderName":"Test User","securityCode":"123","expiryMonth":12,"expiryYear":2030}`

func pendingCard(s *Server) *PaymentMethodRegistration {
	r := &PaymentMethodRegistration{ID: "card", Provider: "stripe", ControlToken: "test", Status: "pending", URL: "/register/card?token=test", ExpiresAt: s.now().Add(5 * time.Minute).Format(time.RFC3339)}
	s.registrations[r.ID] = r
	return r
}

func TestRegistrationExpiryMustBeDurableBeforeCallback(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", registrationsPath + "/card", 200}, {"GET", "/register/card", 200}, {"GET", publicCard, 200},
		{"GET", "/payment-method-registration-auth/card", 200}, {"POST", publicCard + "/complete", 409},
		{"POST", publicCard + "/generate-test-card", 409}, {"POST", confirmation, 303},
	} {
		t.Run(tc.path, func(t *testing.T) {
			s := newBoundaryServer(t)
			callbacks := make(chan string, 4)
			callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg map[string]string
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
					t.Error(err)
				}
				callbacks <- msg["status"]
				w.WriteHeader(204)
			}))
			defer callback.Close()
			r := pendingCard(s)
			r.CallbackURL = callback.URL
			r.Awaiting3DS = true
			r.ThreeDSExpires = s.now().Unix()
			before := *r
			private := tc.path == registrationsPath+"/card"
			if !private {
				simulatorRequest(t, s, tc.method, tc.path+"?token=wrong", cardDetails, false, 404)
				if *r != before {
					t.Fatal("invalid control token changed registration")
				}
			}
			if _, err := s.db.Exec("PRAGMA query_only=ON"); err != nil {
				t.Fatal(err)
			}
			target := tc.path + "?token=test"
			simulatorRequest(t, s, tc.method, target, cardDetails, private, 500)
			if *r != before {
				t.Fatal("failed expiry changed in-memory state")
			}
			if _, err := s.db.Exec("PRAGMA query_only=OFF"); err != nil {
				t.Fatal(err)
			}
			simulatorRequest(t, s, tc.method, target, cardDetails, private, tc.status)
			if r.Status != "expired" || r.Awaiting3DS || r.URL != "" || r.ThreeDSExpires != 0 {
				t.Fatal("incomplete expiry", r)
			}
			select {
			case msg := <-callbacks:
				if msg != "expired" {
					t.Fatalf("callback %s", msg)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing expiry notification")
			}
			simulatorRequest(t, s, "GET", publicCard+"?token=test", "", false, 200)
			callback.Close()
			if len(callbacks) != 0 {
				t.Fatal("duplicate callback")
			}
		})
	}
}

func TestRegistrationStateBoundaries(t *testing.T) {
	s := newBoundaryServer(t)
	r := pendingCard(s)
	const query = "?token=test"
	simulatorRequest(t, s, "POST", publicCard+"/complete"+query, "{", false, 400)
	simulatorRequest(t, s, "POST", publicCard+"/complete"+query, strings.ReplaceAll(cardDetails, "4242 4242 4242 4242", "5555555555554444"), false, 422)
	simulatorRequest(t, s, "POST", confirmation+query, "", false, 409)
	simulatorRequest(t, s, "POST", "/test/payment-method-registrations/card/maybe"+query, "", false, 400)
	simulatorRequest(t, s, "POST", "/test/payment-method-registrations/unknown/approve"+query, "", false, 404)
	simulatorRequest(t, s, "POST", publicCard+"/cancel?token=wrong", "", false, 404)
	for _, p := range []string{"generate-test-card", "cancel", "complete"} {
		simulatorRequest(t, s, "POST", "/public/payment-method-registrations/missing/"+p+query, cardDetails, false, 404)
	}
	for _, p := range []string{"config.css", "config.js", "register.css", "register.js", "authorizations.css", "authorizations.js", "confirmation.js", "payment-wait.js", "stripe.svg", "barion.svg"} {
		if b := simulatorRequest(t, s, "GET", "/simulator-ui/"+p, "", false, 200); len(b) == 0 {
			t.Fatal("empty asset", p)
		}
	}
	s.configuration.Requires3DS = true
	simulatorRequest(t, s, "POST", publicCard+"/complete"+query, cardDetails, false, 200)
	if !r.Awaiting3DS {
		t.Fatal("missing bank confirmation")
	}
	for _, p := range []string{"generate-test-card", "complete"} {
		simulatorRequest(t, s, "POST", publicCard+"/"+p+query, cardDetails, false, 409)
	}
	simulatorRequest(t, s, "POST", publicCard+"/cancel"+query, "", false, 200)
	simulatorRequest(t, s, "POST", confirmation+query, "", false, 303)
	if r.Status != "cancelled" || r.Awaiting3DS {
		t.Fatal("cancelled registration reactivated")
	}
	for _, expiry := range []string{"bad", s.now().Format(time.RFC3339)} {
		s := newBoundaryServer(t)
		r := pendingCard(s)
		r.ExpiresAt = expiry
		r.Awaiting3DS = true
		simulatorRequest(t, s, "GET", publicCard+query, "", false, 200)
		if r.Status != "expired" {
			t.Fatal("invalid expiry accepted", expiry)
		}
	}
	for _, m := range [][2]int{{0, 2030}, {13, 2030}, {1, 2000}, {1, 2099}} {
		if validFutureExpiry(m[0], m[1], s.now()) {
			t.Fatal("invalid expiry", m)
		}
	}
	if digitsOnly("1-2:3A") != "123" {
		t.Fatal("digit normalization")
	}
}

func TestRegistrationConflictsAndStorageFailures(t *testing.T) {
	s := newBoundaryServer(t)
	req := createPaymentMethodRegistrationRequest{RegistrationID: "card", Provider: "stripe", UserReference: "user", ExpiresAt: s.now().Add(time.Minute).Format(time.RFC3339), CallbackURL: "https://shop.example/callback"}
	send := func(q createPaymentMethodRegistrationRequest, status int) {
		b, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		simulatorRequest(t, s, "POST", registrationsPath, string(b), true, status)
	}
	bad := req
	bad.ExpiresAt = "bad"
	send(bad, 400)
	s.configuration.StripeCredential = ""
	send(req, 409)
	s.ensureProviderConnectionLocked("stripe")
	send(req, 201)
	for _, field := range []string{"provider", "expiry", "callback"} {
		other := req
		switch field {
		case "provider":
			s.configuration.Provider = "barion"
			s.ensureProviderConnectionLocked("barion")
			other.Provider = "barion"
		case "expiry":
			other.ExpiresAt = s.now().Add(2 * time.Minute).Format(time.RFC3339)
		case "callback":
			other.CallbackURL += "/other"
		}
		send(other, 409)
		s.configuration.Provider = "stripe"
	}
	r := s.registrations["card"]
	r.CallbackURL = ""
	token := "?token=" + r.ControlToken
	s.Close()
	req.RegistrationID = "another"
	send(req, 500)
	if s.registrations["another"] != nil {
		t.Fatal("new registration survived write error")
	}
	for _, p := range []string{"generate-test-card", "complete", "cancel", "approve"} {
		path := publicCard + "/" + p
		if p == "approve" {
			path = confirmation
			r.Awaiting3DS = true
			r.ThreeDSExpires = s.now().Add(time.Minute).Unix()
		}
		before := *r
		simulatorRequest(t, s, "POST", path+token, cardDetails, false, 500)
		if !reflect.DeepEqual(before, *r) || s.generatedCardSequences["stripe"] != 0 {
			t.Fatal("failed update leaked state", p)
		}
	}
	s.deliverPaymentMethodRegistrationCallback("missing", "expired")
	r.CallbackURL = "http://["
	s.deliverPaymentMethodRegistrationCallback(r.ID, "expired")
	local := httptest.NewServer(http.NotFoundHandler())
	local.Close()
	r.CallbackURL = local.URL
	s.deliverPaymentMethodRegistrationCallback(r.ID, "expired")
}

func TestPaymentMethodFixturesAndRevocation(t *testing.T) {
	const path = "/myscoutee/v1/test-fixtures/payment-methods"
	const revoke = "/myscoutee/v1/payment-methods/"
	s := newBoundaryServer(t)
	submit := func(want int, items ...paymentMethodFixtureRequest) {
		b, err := json.Marshal(replacePaymentMethodFixturesRequest{PaymentMethods: items})
		if err != nil {
			t.Fatal(err)
		}
		simulatorRequest(t, s, "PUT", path, string(b), true, want)
	}
	simulatorRequest(t, s, "PUT", path, "{}", false, 401)
	simulatorRequest(t, s, "PUT", path, "{", true, 400)
	submit(400)
	seed := paymentMethodFixtureRequest{Provider: "stripe", ProviderToken: "fixture", Last4: "1234", ExpiryMonth: 1, ExpiryYear: 2030}
	for _, change := range []func(*paymentMethodFixtureRequest){
		func(q *paymentMethodFixtureRequest) { q.Provider = "other" }, func(q *paymentMethodFixtureRequest) { q.ProviderToken = "" }, func(q *paymentMethodFixtureRequest) { q.Last4 = "1" },
		func(q *paymentMethodFixtureRequest) { q.ExpiryMonth = 0 }, func(q *paymentMethodFixtureRequest) { q.ExpiryMonth = 13 }, func(q *paymentMethodFixtureRequest) { q.ExpiryYear = 1999 },
	} {
		bad := seed
		change(&bad)
		submit(400, bad)
	}
	submit(409, seed, seed)
	pendingCard(s)
	submit(200, seed)
	b := seed
	b.Provider = "barion"
	b.ProviderToken = "other"
	submit(200, b)
	if s.registrations["seed_fixture"] != nil || s.registrations["card"] == nil {
		t.Fatal("fixture replacement touched the wrong records")
	}
	simulatorRequest(t, s, "DELETE", revoke+"barion/other", "", true, 204)
	for _, tc := range []struct {
		tail   string
		status int
	}{{"other/key", 400}, {"stripe/%20", 400}, {"stripe/unknown", 404}, {"stripe/pm_sim_seed_alex_expired_0008", 204}, {"stripe/pm_sim_seed_alex_expired_0008", 204}} {
		simulatorRequest(t, s, "DELETE", revoke+tc.tail, "", true, tc.status)
	}
	r := s.registrations["card"]
	r.ProviderToken = "waiting"
	simulatorRequest(t, s, "DELETE", revoke+"stripe/waiting", "", true, 409)
	s.registrations["empty"] = nil
	simulatorRequest(t, s, "DELETE", revoke+"stripe/missing", "", true, 404)
	if got := clonePaymentMethodRegistration(s.registrations["empty"], false); got != nil {
		t.Fatal(got)
	}
	if err := s.persistLocked(); err == nil {
		t.Fatal("invalid empty registration saved")
	}
	if s.reusablePaymentMethodLocked("stripe", "unknown") != nil {
		t.Fatal("unknown method")
	}
	delete(s.registrations, "empty")
	s.Close()
	submit(500, seed)
	if s.registrations["seed_other"] == nil || s.registrations["seed_fixture"] != nil {
		t.Fatal("failed fixture replacement was not rolled back")
	}
	r.Status = "completed"
	for _, token := range []string{"waiting", "pm_sim_seed_alex_4242"} {
		simulatorRequest(t, s, "DELETE", revoke+"stripe/"+token, "", true, 500)
		if s.reusablePaymentMethodLocked("stripe", token) == nil || s.registrations["seed_pm_sim_seed_alex_4242"] != nil {
			t.Fatal("revocation not rolled back", token)
		}
	}
}
