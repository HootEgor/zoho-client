package services

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSiteNotify_Notify(t *testing.T) {
	tests := []struct {
		name       string
		code       int
		body       string
		wantStatus string
		wantLogID  int64
		wantErr    string
	}{
		{"sent", 200, `{"status":"sent","log_id":41}`, "sent", 41, ""},
		{"duplicate", 200, `{"status":"duplicate","log_id":40}`, "duplicate", 40, ""},
		{"key reused", 409, `{"status":"error","log_id":40,"error":"idempotency_key_reused"}`, "error", 40, "idempotency_key_reused"},
		{"html error page", 502, `<html>Bad Gateway</html>`, "", 0, "non-JSON response: <html>Bad Gateway</html>"},
		{"empty body", 500, ``, "", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuth, gotType, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth, gotType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				if r.Method != http.MethodPost {
					w.WriteHeader(405)
					return
				}
				w.WriteHeader(tt.code)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			n, err := NewSiteNotify(srv.URL+"/index.php?route=api/notify", "secret", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := n.Notify([]byte(`{"order_id":1}`))
			if err != nil {
				t.Fatalf("Notify() error = %v", err)
			}
			if gotAuth != "Bearer secret" || gotType != "application/json" || gotBody != `{"order_id":1}` {
				t.Errorf("request auth=%q type=%q body=%q", gotAuth, gotType, gotBody)
			}
			if resp.HTTPCode != tt.code || resp.Status != tt.wantStatus || resp.LogID != tt.wantLogID || resp.Error != tt.wantErr {
				t.Errorf("response = %+v", resp)
			}
		})
	}
}

func TestSiteNotify_Unreachable(t *testing.T) {
	n, _ := NewSiteNotify("http://127.0.0.1:1/notify", "k", time.Second)
	if _, err := n.Notify([]byte(`{}`)); err == nil {
		t.Error("Notify() to a closed port returned no error")
	}
}
