package entity

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Mail codes of the shop's api/notify endpoint (com-opencart catalog/controller/api/notify.php).
// Letter 1 «Замовлення отримано» is sent by the shop itself at checkout and never goes through it.
const (
	MailAccepted      = "accepted"
	MailRejected      = "rejected"
	MailNewOffer      = "new_offer"
	MailExpiredUnpaid = "expired_unpaid"
)

// Rejection reason codes the endpoint accepts (Regulamin p. 3.12).
const (
	RejectOutOfStock          = "out_of_stock"
	RejectPriceError          = "price_error"
	RejectPaymentDeclined     = "payment_declined"
	RejectDebt                = "debt"
	RejectSanctions           = "sanctions"
	RejectDeliveryImpossible  = "delivery_impossible"
	RejectOther               = "other"
	notifyIdempotencyKeyLimit = 191
)

// rejectionReasons maps the Zoho Sales_Orders.DeclineReason picklist onto the endpoint's codes.
// The picklist is shared by the whole Zoho org, so the map is fixed here rather than configured.
var rejectionReasons = map[string]string{
	"немає товару":                       RejectOutOfStock,
	"очевидна помилка в ціні":            RejectPriceError,
	"відмова платіжного оператора":       RejectPaymentDeclined,
	"прострочена заборгованість покупця": RejectDebt,
	"санкційні обмеження":                RejectSanctions,
	"неможливість доставки":              RejectDeliveryImpossible,
	"інше": RejectOther,
}

// RejectionReasonCode resolves a DeclineReason picklist value to the endpoint's rejection_reason.
func RejectionReasonCode(picklist string) (string, bool) {
	code, ok := rejectionReasons[strings.ToLower(strings.TrimSpace(picklist))]
	return code, ok
}

// Amount is a money value in cents, marshalled the way the endpoint demands: a JSON string with a
// decimal point ("129.90"). A JSON number is answered with 422.
type Amount int64

// MarshalJSON writes the amount as a quoted decimal with two places.
func (a Amount) MarshalJSON() ([]byte, error) {
	if a < 0 {
		return nil, fmt.Errorf("negative amount %d", int64(a))
	}
	return fmt.Appendf(nil, `"%d.%02d"`, int64(a)/100, int64(a)%100), nil
}

// NewOfferItem is one line of the changed order in letter 4.
type NewOfferItem struct {
	Name     string `json:"name"`
	Model    string `json:"model"`
	Quantity int    `json:"quantity"`
	Price    Amount `json:"price"`
}

// NewOffer carries the fields of letter 4 «Нова пропозиція». Currency must be the order's own.
type NewOffer struct {
	Type     string         `json:"type"`
	Items    []NewOfferItem `json:"items"`
	Currency string         `json:"currency"`
	Shipping Amount         `json:"shipping"`
	Total    Amount         `json:"total"`
	TermDays int            `json:"term_days"`
}

// NotifyRequest is the body of POST index.php?route=api/notify. Every field is always present;
// an unused one is null, as agreed with the shop (T6ba4e6bf).
type NotifyRequest struct {
	IdempotencyKey  string    `json:"idempotency_key"`
	OrderID         int64     `json:"order_id"`
	MailCode        string    `json:"mail_code"`
	OrderStatusID   *int      `json:"order_status_id"`
	RejectionReason *string   `json:"rejection_reason"`
	RejectionNote   *string   `json:"rejection_note"`
	RefundAmount    *Amount   `json:"refund_amount"`
	NewOffer        *NewOffer `json:"new_offer"`
}

// NewAcceptedRequest builds letter 2 «Прийнято до виконання», moving the order to statusID.
func NewAcceptedRequest(key string, orderID int64, statusID int) *NotifyRequest {
	return &NotifyRequest{
		IdempotencyKey: key,
		OrderID:        orderID,
		MailCode:       MailAccepted,
		OrderStatusID:  &statusID,
	}
}

// NewRejectedRequest builds letter 3 «Не може бути прийняте», moving the order to statusID.
func NewRejectedRequest(key string, orderID int64, statusID int, reason, note string) *NotifyRequest {
	r := &NotifyRequest{
		IdempotencyKey:  key,
		OrderID:         orderID,
		MailCode:        MailRejected,
		OrderStatusID:   &statusID,
		RejectionReason: &reason,
	}
	if note != "" {
		r.RejectionNote = &note
	}
	return r
}

// Validate applies the endpoint's own rules, so a body it would answer with 422 is caught before
// it is queued rather than after.
func (r *NotifyRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" || utf8.RuneCountInString(r.IdempotencyKey) > notifyIdempotencyKeyLimit {
		return fmt.Errorf("idempotency_key: empty or longer than %d", notifyIdempotencyKeyLimit)
	}
	if r.OrderID <= 0 {
		return fmt.Errorf("order_id: must be positive")
	}
	if r.OrderStatusID != nil && *r.OrderStatusID <= 0 {
		return fmt.Errorf("order_status_id: must be positive or null")
	}
	switch r.MailCode {
	case MailAccepted, MailRejected, MailExpiredUnpaid:
		if r.OrderStatusID == nil {
			return fmt.Errorf("order_status_id: required for %s", r.MailCode)
		}
	case MailNewOffer:
	default:
		return fmt.Errorf("mail_code: unknown %q", r.MailCode)
	}
	if r.MailCode == MailRejected {
		if r.RejectionReason == nil {
			return fmt.Errorf("rejection_reason: required for rejected")
		}
		known := false
		for _, code := range rejectionReasons {
			if code == *r.RejectionReason {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf("rejection_reason: unknown %q", *r.RejectionReason)
		}
		if *r.RejectionReason == RejectOther && (r.RejectionNote == nil || strings.TrimSpace(*r.RejectionNote) == "") {
			return fmt.Errorf("rejection_note: required for reason other")
		}
	}
	if r.MailCode == MailNewOffer {
		o := r.NewOffer
		if o == nil {
			return fmt.Errorf("new_offer: required")
		}
		if o.Type != "partial" && o.Type != "after_restock" {
			return fmt.Errorf("new_offer.type: unknown %q", o.Type)
		}
		if len(o.Items) == 0 {
			return fmt.Errorf("new_offer.items: empty")
		}
		for i, it := range o.Items {
			if strings.TrimSpace(it.Name) == "" || it.Quantity <= 0 || it.Price < 0 {
				return fmt.Errorf("new_offer.items[%d]: name, positive quantity and price required", i)
			}
		}
		if o.Currency == "" {
			return fmt.Errorf("new_offer.currency: required")
		}
		if o.TermDays <= 0 {
			return fmt.Errorf("new_offer.term_days: must be positive")
		}
	}
	return nil
}

// NotifyResponse is what the endpoint answers; HTTPCode is filled by the client.
type NotifyResponse struct {
	HTTPCode  int    `json:"-"`
	Status    string `json:"status"`
	LogID     int64  `json:"log_id"`
	Error     string `json:"error"`
	ErrorCode string `json:"error_code"`
	Field     string `json:"field"`
}

// Notify job states in the persistent queue.
const (
	NotifyPending = "pending"
	NotifyDone    = "done"
	NotifyFailed  = "failed"
)

// NotifyJob is one api/notify call held in the Mongo queue until the shop has answered it for good.
// Body is the exact JSON sent on every attempt: the shop answers a reused key with a different
// body by 409 idempotency_key_reused, so it must never be rebuilt.
type NotifyJob struct {
	Key string `bson:"_id"`
	// Kind is empty for an order letter (api/notify) and NotifyKindCertificate for a certificate
	// status (api/notify/certificate, CertificateID set, OrderID 0).
	Kind          string    `bson:"kind,omitempty"`
	CertificateID int64     `bson:"certificate_id,omitempty"`
	OrderID       int64     `bson:"order_id"`
	ZohoID        string    `bson:"zoho_id"`
	MailCode      string    `bson:"mail_code"`
	FromStatus    int       `bson:"from_status"`
	ToStatus      int       `bson:"to_status"`
	Body          string    `bson:"body"`
	State         string    `bson:"state"`
	Attempts      int       `bson:"attempts"`
	NextAt        time.Time `bson:"next_at"`
	CreatedAt     time.Time `bson:"created_at"`
	UpdatedAt     time.Time `bson:"updated_at"`
	LastHTTP      int       `bson:"last_http"`
	LastStatus    string    `bson:"last_status"`
	LastError     string    `bson:"last_error"`
	LogID         int64     `bson:"log_id"`
	// LatestStatus is the status a later webhook resolved for the order while this job waited
	// (0: none). It wins over ToStatus once the job is finished. Written only by the webhook side.
	LatestStatus int `bson:"latest_status"`
	// StatusWritten: ToStatus was written directly while the shop kept failing, so the order did
	// not wait for the letter.
	StatusWritten bool `bson:"status_written"`
}

// NewNotifyJob validates and serialises the request into a pending job.
func NewNotifyJob(req *NotifyRequest, zohoID string, fromStatus int, now time.Time) (*NotifyJob, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal notify request: %w", err)
	}
	to := 0
	if req.OrderStatusID != nil {
		to = *req.OrderStatusID
	}
	return &NotifyJob{
		Key:        req.IdempotencyKey,
		OrderID:    req.OrderID,
		ZohoID:     zohoID,
		MailCode:   req.MailCode,
		FromStatus: fromStatus,
		ToStatus:   to,
		Body:       string(body),
		State:      NotifyPending,
		NextAt:     now,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil
}
