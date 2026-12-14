package services

import (
	"bytes"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestUploadContactAttachment: the file goes as the "file" part under its original name, to
// Contacts/{id}/Attachments, and the attachment id comes back.
func TestUploadContactAttachment(t *testing.T) {
	var gotPath, gotName string
	var gotContent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Errorf("content type: %v", err)
		}
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil {
			t.Fatalf("multipart: %v", err)
		}
		gotName = part.FileName()
		gotContent, _ = io.ReadAll(part)
		_, _ = w.Write([]byte(`{"data":[{"code":"SUCCESS","details":{"id":"5000000123"},"message":"attachment uploaded successfully","status":"success"}]}`))
	}))
	defer srv.Close()

	s := &ZohoService{
		crmUrl: srv.URL, scope: "crm", apiVersion: "v8",
		refreshToken: "t", tokenExpiry: time.Now().Add(time.Hour),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), httpClient: srv.Client(),
	}
	id, err := s.UploadContactAttachment("739178000064455061", `Диплом "2024".pdf`, []byte("%PDF-1.4"))
	if err != nil {
		t.Fatalf("UploadContactAttachment() = %v", err)
	}
	if id != "5000000123" {
		t.Errorf("id = %q", id)
	}
	if gotPath != "/crm/v8/Contacts/739178000064455061/Attachments" {
		t.Errorf("path = %q", gotPath)
	}
	if gotName != "Диплом '2024'.pdf" {
		t.Errorf("file name = %q", gotName)
	}
	if !bytes.Equal(gotContent, []byte("%PDF-1.4")) {
		t.Errorf("content = %q", gotContent)
	}
}
