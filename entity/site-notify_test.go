package entity

import (
	"encoding/json"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// TestNotifyRequestJSON pins the wire types the shop checks strictly (anything else is 422):
// order_id, order_status_id, quantity and term_days are JSON numbers, every amount is a string
// with a decimal point, unused fields are null.
func TestNotifyRequestJSON(t *testing.T) {
	tests := []struct {
		name string
		req  *NotifyRequest
		want []string
		deny []string
	}{
		{
			name: "accepted",
			req:  NewAcceptedRequest("zoho-1-accepted-x", 18486, 5),
			want: []string{
				`"idempotency_key":"zoho-1-accepted-x"`, `"order_id":18486`, `"mail_code":"accepted"`,
				`"order_status_id":5`, `"rejection_reason":null`, `"rejection_note":null`,
				`"refund_amount":null`, `"new_offer":null`,
			},
			deny: []string{`"order_id":"`, `"order_status_id":"`},
		},
		{
			name: "rejected with refund",
			req: func() *NotifyRequest {
				r := NewRejectedRequest("k", 18486, 7, RejectOutOfStock, "")
				r.RefundAmount = ptr(Amount(12990))
				return r
			}(),
			want: []string{`"mail_code":"rejected"`, `"order_status_id":7`, `"rejection_reason":"out_of_stock"`,
				`"rejection_note":null`, `"refund_amount":"129.90"`},
		},
		{
			name: "rejected other with note",
			req:  NewRejectedRequest("k", 1, 7, RejectOther, "Ексклюзив"),
			want: []string{`"rejection_reason":"other"`, `"rejection_note":"Ексклюзив"`},
		},
		{
			name: "new offer",
			req: &NotifyRequest{
				IdempotencyKey: "k", OrderID: 18431, MailCode: MailNewOffer,
				NewOffer: &NewOffer{
					Type: "partial", Currency: "PLN", Shipping: 1500, Total: 14490, TermDays: 5,
					Items: []NewOfferItem{{Name: "Fluid", Model: "F-1", Quantity: 1, Price: 12990}},
				},
			},
			want: []string{`"order_status_id":null`, `"quantity":1`, `"price":"129.90"`, `"shipping":"15.00"`,
				`"total":"144.90"`, `"term_days":5`, `"currency":"PLN"`, `"type":"partial"`},
			deny: []string{`"quantity":"`, `"term_days":"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.req.Validate(); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			raw, err := json.Marshal(tt.req)
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			for _, w := range tt.want {
				if !strings.Contains(body, w) {
					t.Errorf("body lacks %s\n%s", w, body)
				}
			}
			for _, d := range tt.deny {
				if strings.Contains(body, d) {
					t.Errorf("body has %s\n%s", d, body)
				}
			}
		})
	}
}

func TestAmountMarshal(t *testing.T) {
	tests := []struct {
		cents Amount
		want  string
	}{
		{12990, `"129.90"`}, {1500, `"15.00"`}, {5, `"0.05"`}, {0, `"0.00"`}, {100000000, `"1000000.00"`},
	}
	for _, tt := range tests {
		got, err := json.Marshal(tt.cents)
		if err != nil || string(got) != tt.want {
			t.Errorf("Amount(%d) = %s, %v; want %s", tt.cents, got, err, tt.want)
		}
	}
	if _, err := json.Marshal(Amount(-1)); err == nil {
		t.Error("negative amount marshalled, want error")
	}
}

func TestNotifyRequestValidate(t *testing.T) {
	offer := func() *NewOffer {
		return &NewOffer{Type: "after_restock", Currency: "PLN", TermDays: 3,
			Items: []NewOfferItem{{Name: "X", Quantity: 1, Price: 100}}}
	}
	tests := []struct {
		name    string
		req     *NotifyRequest
		wantErr string
	}{
		{"accepted ok", NewAcceptedRequest("k", 1, 5), ""},
		{"empty key", NewAcceptedRequest(" ", 1, 5), "idempotency_key"},
		{"key too long", NewAcceptedRequest(strings.Repeat("k", 192), 1, 5), "idempotency_key"},
		{"key at limit", NewAcceptedRequest(strings.Repeat("я", 191), 1, 5), ""},
		{"no order", NewAcceptedRequest("k", 0, 5), "order_id"},
		{"accepted without status", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailAccepted}, "order_status_id"},
		{"expired without status", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailExpiredUnpaid}, "order_status_id"},
		{"unknown mail code", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: "shipped", OrderStatusID: ptr(3)}, "mail_code"},
		{"rejected without reason", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailRejected, OrderStatusID: ptr(7)}, "rejection_reason"},
		{"rejected unknown reason", NewRejectedRequest("k", 1, 7, "немає товару", ""), "rejection_reason"},
		{"rejected other without note", NewRejectedRequest("k", 1, 7, RejectOther, ""), "rejection_note"},
		{"rejected other with note", NewRejectedRequest("k", 1, 7, RejectOther, "x"), ""},
		{"new offer ok without status", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailNewOffer, NewOffer: offer()}, ""},
		{"new offer missing", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailNewOffer}, "new_offer"},
		{"new offer bad type", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailNewOffer,
			NewOffer: func() *NewOffer { o := offer(); o.Type = "full"; return o }()}, "new_offer.type"},
		{"new offer no term", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailNewOffer,
			NewOffer: func() *NewOffer { o := offer(); o.TermDays = 0; return o }()}, "term_days"},
		{"new offer empty items", &NotifyRequest{IdempotencyKey: "k", OrderID: 1, MailCode: MailNewOffer,
			NewOffer: func() *NewOffer { o := offer(); o.Items = nil; return o }()}, "new_offer.items"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate() = %v, want error about %s", err, tt.wantErr)
			}
		})
	}
}

// Every value of the Zoho DeclineReason picklist (checked via getFields 2026-12-02) has a code.
func TestRejectionReasonCode(t *testing.T) {
	tests := []struct {
		picklist string
		want     string
		ok       bool
	}{
		{"немає товару", RejectOutOfStock, true},
		{"очевидна помилка в ціні", RejectPriceError, true},
		{"відмова платіжного оператора", RejectPaymentDeclined, true},
		{"прострочена заборгованість покупця", RejectDebt, true},
		{"санкційні обмеження", RejectSanctions, true},
		{"неможливість доставки", RejectDeliveryImpossible, true},
		{"інше", RejectOther, true},
		{" Немає товару ", RejectOutOfStock, true},
		{"-None-", "", false},
		{"щось нове", "", false},
	}
	for _, tt := range tests {
		got, ok := RejectionReasonCode(tt.picklist)
		if got != tt.want || ok != tt.ok {
			t.Errorf("RejectionReasonCode(%q) = %q, %v; want %q, %v", tt.picklist, got, ok, tt.want, tt.ok)
		}
	}
}
