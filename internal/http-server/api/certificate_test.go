package api

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

type certRouterHandler struct {
	routerHandler
	got []entity.CertificateStatusUpdate
	err error
}

func (h *certRouterHandler) UpdateCertificateStatus(u *entity.CertificateStatusUpdate) error {
	h.got = append(h.got, *u)
	return h.err
}

func certServer(t *testing.T, enabled bool, h *certRouterHandler) *Server {
	t.Helper()
	conf := &config.Config{}
	conf.Certificates.Enabled = enabled
	server, err := New(conf, config.DefaultSiteSettings(), slog.New(slog.NewTextHandler(io.Discard, nil)), h)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return server
}

// TestRouter_CertificateWebhook pins the body a Zoho workflow sends and how it is read.
func TestRouter_CertificateWebhook(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		coreErr  error
		wantCode int
		want     []entity.CertificateStatusUpdate
	}{
		{
			name:     "ids as strings",
			body:     `{"data":{"contact_id":"739178000064455061","customer_id":"45","certificate_id":"7","status":"Підтверджений","reason":"","modified_time":"2026-12-14T15:00:00+01:00"}}`,
			wantCode: http.StatusOK,
			want:     []entity.CertificateStatusUpdate{{ContactID: "739178000064455061", CustomerID: 45, CertificateID: 7, Status: "Підтверджений", ModifiedTime: "2026-12-14T15:00:00+01:00"}},
		},
		{
			name:     "ids as bare numbers keep all 18 digits",
			body:     `{"data":[{"contact_id":739178000064455061,"customer_id":0,"certificate_id":8,"status":" Відхилений ","reason":" скан нечитабельний "}]}`,
			wantCode: http.StatusOK,
			want:     []entity.CertificateStatusUpdate{{ContactID: "739178000064455061", CertificateID: 8, Status: "Відхилений", Reason: "скан нечитабельний"}},
		},
		{
			name:     "no certificate id",
			body:     `{"data":{"contact_id":"1","status":"Підтверджений"}}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "no status",
			body:     `{"data":{"certificate_id":7,"status":""}}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "certificate id not a number",
			body:     `{"data":{"certificate_id":"7a","status":"Підтверджений"}}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "unknown status",
			body:     `{"data":{"certificate_id":7,"status":"Не завантажений"}}`,
			coreErr:  fmt.Errorf("%w: %q", entity.ErrUnknownCertificateStatus, "Не завантажений"),
			wantCode: http.StatusBadRequest,
			want:     []entity.CertificateStatusUpdate{{CertificateID: 7, Status: "Не завантажений"}},
		},
		{
			name:     "queue down",
			body:     `{"data":{"certificate_id":7,"status":"Підтверджений"}}`,
			coreErr:  errors.New("mongo down"),
			wantCode: http.StatusInternalServerError,
			want:     []entity.CertificateStatusUpdate{{CertificateID: 7, Status: "Підтверджений"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &certRouterHandler{routerHandler: routerHandler{token: "secret"}, err: tt.coreErr}
			server := certServer(t, true, h)

			req := httptest.NewRequest(http.MethodPost, "/zoho/webhook/certificate", strings.NewReader(tt.body))
			req.Header.Set("Authorization", "Bearer secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)

			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d\nbody: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if !reflect.DeepEqual(h.got, tt.want) {
				t.Errorf("core got %+v, want %+v", h.got, tt.want)
			}
		})
	}
}

func TestRouter_CertificateWebhookOnlyWhenEnabled(t *testing.T) {
	server := certServer(t, false, &certRouterHandler{routerHandler: routerHandler{token: "secret"}})
	req := httptest.NewRequest(http.MethodPost, "/zoho/webhook/certificate", strings.NewReader(`{"data":{}}`))
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}
