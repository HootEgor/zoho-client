package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"zohoclient/entity"
)

// UpdateContact writes the given fields onto a contact. Field API names come from configuration.
// Ref: https://www.zoho.com/crm/developer/docs/api/v8/update-specific-record.html
func (s *ZohoService) UpdateContact(id string, fields map[string]any) error {
	if id == "" {
		return fmt.Errorf("contact id is empty")
	}
	item, err := s.writeRecord(http.MethodPut, records(fields), "Contacts", id)
	if err != nil {
		return err
	}
	if item.Status != "success" {
		return formatZohoError("contact not updated", item)
	}
	return nil
}

// UploadContactAttachment attaches a file to a contact under its original name and returns the
// attachment id.
// Ref: https://www.zoho.com/crm/developer/docs/api/v8/upload-attachment.html
func (s *ZohoService) UploadContactAttachment(id, name string, content []byte) (string, error) {
	if id == "" {
		return "", fmt.Errorf("contact id is empty")
	}
	body, contentType, err := multipartFile(name, content)
	if err != nil {
		return "", err
	}
	raw, status, err := s.sendContent(http.MethodPost, body, contentType, nil, "Contacts", id, "Attachments")
	if err != nil {
		return "", err
	}
	var apiResp entity.ZohoAPIResponse
	if err = json.Unmarshal(raw, &apiResp); err != nil || len(apiResp.Data) == 0 {
		return "", fmt.Errorf("upload attachment: %d: %s", status, snippet(raw))
	}
	item := apiResp.Data[0]
	if item.Status != "success" {
		return "", formatZohoError("attachment not uploaded", item)
	}
	return extractRecordID(item)
}

// multipartFile builds a form with one "file" part. The name is quoted by hand: mime/multipart's
// CreateFormFile escapes quotes but a header value must not carry a line break either.
func multipartFile(name string, content []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	clean := strings.NewReplacer("\r", "", "\n", "", `"`, "'", `\`, "_").Replace(name)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, clean))
	h.Set("Content-Type", "application/octet-stream")
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, "", fmt.Errorf("multipart: %w", err)
	}
	if _, err = part.Write(content); err != nil {
		return nil, "", fmt.Errorf("multipart: %w", err)
	}
	if err = w.Close(); err != nil {
		return nil, "", fmt.Errorf("multipart: %w", err)
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}
