package entity

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Certificate statuses as oc_customer_certificate.status stores them (com-opencart
// catalog/model/account/certificate.php).
const (
	CertificatePending  = 0
	CertificateApproved = 1
	CertificateRejected = 2
)

// NotifyKindCertificate marks a notify_queue job that carries a certificate status to the shop's
// api/notify/certificate rather than an order letter to api/notify.
const NotifyKindCertificate = "certificate"

// ErrUnknownCertificateStatus is returned for a status name the certificate status map does not
// hold: guessing would write a verdict on a document nobody made.
var ErrUnknownCertificateStatus = errors.New("unknown certificate status")

// CertificateFile is one entry of oc_customer_certificate.files: the original file name and the
// token the shop stored it under (DIR_UPLOAD/certificates/<customer_id>/<token>, no extension).
type CertificateFile struct {
	Name string `json:"name"`
	File string `json:"file"`
	Size int64  `json:"size"`
}

// Certificate is one oc_customer_certificate row due for Zoho, with what this service last did
// with it (oc_zoho_certificate).
type Certificate struct {
	CertificateID int64
	CustomerID    int64 // 0 for a guest
	Name          string
	Email         string
	Telephone     string
	Files         []CertificateFile
	// FilesErr: the files column could not be decoded.
	FilesErr     error
	Status       int
	AdminComment string
	DateAdded    time.Time
	DateModified time.Time

	// CustomerZohoID is oc_customer.zoho_id (empty for a guest or when customer sync is off).
	CustomerZohoID string
	// CustomerFirstName etc. come from oc_customer when the row belongs to an account.
	CustomerFirstName string
	CustomerLastName  string
	CustomerEmail     string
	CustomerTelephone string

	// Latest: no newer certificate of the same account (or, for a guest, the same phone) exists,
	// so the contact's fields are this row's to write.
	Latest bool

	// Synced reports whether oc_zoho_certificate has a row for it at all.
	Synced bool
	// ContactID is the Zoho contact this certificate went to.
	ContactID string
	// ZohoStatus / ZohoReason are what the contact holds as far as this service knows: written by
	// the poller after a push and by the webhook when a manager changes them in Zoho.
	ZohoStatus string
	ZohoReason string
}

// ParseCertificateFiles decodes the files column; a NULL or empty value is no files.
func ParseCertificateFiles(raw string) ([]CertificateFile, error) {
	if strings.TrimSpace(raw) == "" || raw == "null" {
		return nil, nil
	}
	var files []CertificateFile
	if err := json.Unmarshal([]byte(raw), &files); err != nil {
		return nil, fmt.Errorf("decode files: %w", err)
	}
	return files, nil
}

// CertificateStatusUpdate is the body of POST <base>/webhook/certificate, sent by a Zoho workflow
// when a manager changes the certificate status of a contact.
type CertificateStatusUpdate struct {
	ContactID     string
	CustomerID    int64
	CertificateID int64
	Status        string
	Reason        string
	// ModifiedTime is the contact's Modified_Time; it makes the queue key of each change unique.
	ModifiedTime string
}

// UnmarshalJSON accepts every id either as a JSON string or as a bare number: Deluge quotes some
// ids and not others, and a Zoho id is 18 digits, which a float64 does not carry.
func (u *CertificateStatusUpdate) UnmarshalJSON(data []byte) error {
	var aux struct {
		ContactID     json.RawMessage `json:"contact_id"`
		CustomerID    json.RawMessage `json:"customer_id"`
		CertificateID json.RawMessage `json:"certificate_id"`
		Status        string          `json:"status"`
		Reason        string          `json:"reason"`
		ModifiedTime  string          `json:"modified_time"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	contact, err := zohoID(aux.ContactID)
	if err != nil {
		return fmt.Errorf("contact_id: %w", err)
	}
	customer, err := intID(aux.CustomerID)
	if err != nil {
		return fmt.Errorf("customer_id: %w", err)
	}
	certificate, err := intID(aux.CertificateID)
	if err != nil {
		return fmt.Errorf("certificate_id: %w", err)
	}
	*u = CertificateStatusUpdate{
		ContactID:     contact,
		CustomerID:    customer,
		CertificateID: certificate,
		Status:        strings.TrimSpace(aux.Status),
		Reason:        strings.TrimSpace(aux.Reason),
		ModifiedTime:  strings.TrimSpace(aux.ModifiedTime),
	}
	return nil
}

// Bind validates the update for the request decoder.
func (u *CertificateStatusUpdate) Bind(_ *http.Request) error {
	if u.CertificateID <= 0 {
		return fmt.Errorf("certificate_id: required")
	}
	if u.Status == "" {
		return fmt.Errorf("status: required")
	}
	return nil
}

// intID reads a positive integer id given as a JSON number or a numeric string; empty is 0.
func intID(raw json.RawMessage) (int64, error) {
	s, err := zohoID(raw)
	if err != nil || s == "" {
		return 0, err
	}
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil || fmt.Sprint(n) != s || n < 0 {
		return 0, fmt.Errorf("not a non-negative integer: %q", s)
	}
	return n, nil
}

// CertificateStatusRequest is the body of POST index.php?route=api/notify/certificate.
type CertificateStatusRequest struct {
	CertificateID int64  `json:"certificate_id"`
	Status        int    `json:"status"`
	AdminComment  string `json:"admin_comment"`
}

// NewCertificateJob serialises the request into a pending notify_queue job.
func NewCertificateJob(key string, req CertificateStatusRequest, contactID string, now time.Time) (*NotifyJob, error) {
	if key == "" || len(key) > notifyIdempotencyKeyLimit {
		return nil, fmt.Errorf("key: empty or longer than %d", notifyIdempotencyKeyLimit)
	}
	if req.CertificateID <= 0 {
		return nil, fmt.Errorf("certificate_id: must be positive")
	}
	switch req.Status {
	case CertificatePending, CertificateApproved, CertificateRejected:
	default:
		return nil, fmt.Errorf("status: unknown %d", req.Status)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal certificate request: %w", err)
	}
	return &NotifyJob{
		Key:           key,
		Kind:          NotifyKindCertificate,
		CertificateID: req.CertificateID,
		ZohoID:        contactID,
		MailCode:      NotifyKindCertificate,
		Body:          string(body),
		State:         NotifyPending,
		NextAt:        now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, nil
}
