package services

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeRuleta answers POST /v1/orders/{order_id}/register as contract v2 (Td19796aa, п. 3) does.
func fakeRuleta(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ruleta/v1/orders/200039/register" {
			t.Errorf("request %s %s, want POST /ruleta/v1/orders/200039/register", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sync-token" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func TestRuleta_AssignRegister(t *testing.T) {
	srv := fakeRuleta(t, http.StatusOK, `{"data":{"order_id":200039,"register_id":"6191e218-aaaa",`+
		`"name":"ФОП Бородін С. М.","merchant":"39032e26-558c-4d06-910f-7f1d42724503",`+
		`"payment_method":"online"},"success":true,"status_message":"Success","timestamp":"x"}`)
	defer srv.Close()

	r, err := NewRuleta(srv.URL+"/ruleta", "sync-token", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.AssignRegister(200039)
	if err != nil {
		t.Fatalf("AssignRegister() = %v", err)
	}
	if a.RegisterID != "6191e218-aaaa" || a.Merchant != "39032e26-558c-4d06-910f-7f1d42724503" ||
		a.PaymentMethod != "online" || a.Name != "ФОП Бородін С. М." {
		t.Errorf("assignment = %+v", a)
	}
}

func TestRuleta_AssignRegisterErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"order not found", 404, `{"success":false,"status_message":"Order not found"}`, ErrRuletaOrderNotFound},
		{"payment code unmapped", 422, `{"success":false,"status_message":"payment_code not mapped"}`, ErrRuletaPaymentCodeUnmapped},
		{"no register for method", 503, `{"success":false,"status_message":"No cash register available"}`, ErrRuletaNoRegister},
		{"not the envelope", 503, `<html>bad gateway</html>`, ErrRuletaNoRegister},
		{"server error", 500, `{"success":false,"status_message":"boom"}`, nil},
		{"success without register", 200, `{"data":{"order_id":200039},"success":true}`, nil},
		{"garbage", 200, `not json`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeRuleta(t, tt.status, tt.body)
			defer srv.Close()
			r, _ := NewRuleta(srv.URL+"/ruleta", "sync-token", slog.New(slog.NewTextHandler(io.Discard, nil)))

			a, err := r.AssignRegister(200039)
			if err == nil {
				t.Fatalf("AssignRegister() = %+v, want error", a)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestNewRuleta_RequiresURLAndToken(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := NewRuleta("", "t", log); err == nil {
		t.Error("empty url accepted")
	}
	if _, err := NewRuleta("http://x", "", log); err == nil {
		t.Error("empty token accepted")
	}
}
