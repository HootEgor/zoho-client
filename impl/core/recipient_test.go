package core

import (
	"testing"
	"zohoclient/entity"
)

// The recipient fields go onto the waybill, so they must name whoever the OpenCart order ships to
// — never the Contact the upsert matched by email or phone (order 18334: shipped to Zuzanna Zimon,
// Zoho printed DAMIAN BELLON, the name on a contact found by phone).
func TestProcessOrder_RecipientFromOpenCartOrder(t *testing.T) {
	tests := []struct {
		name           string
		client         entity.ClientDetails
		existingZohoId string
		contactID      string
		wantName       string
		wantPhone      string
		wantEmail      string
	}{
		{
			name: "shipping name present",
			client: entity.ClientDetails{
				FirstName: "Anna", LastName: "Nowak",
				ShippingFirstName: "Zuzanna", ShippingLastName: "Zimon",
				Email: "zuzibeauty@wp.pl", Phone: "662914888",
			},
			wantName: "Zuzanna Zimon", wantPhone: "662914888", wantEmail: "zuzibeauty@wp.pl",
		},
		{
			name: "shipping name empty falls back to the customer",
			client: entity.ClientDetails{
				FirstName: "Anna", LastName: "Nowak",
				Email: "anna@example.com", Phone: "+48123456789",
			},
			wantName: "Anna Nowak", wantPhone: "+48123456789", wantEmail: "anna@example.com",
		},
		{
			name: "only a shipping first name",
			client: entity.ClientDetails{
				FirstName: "Anna", LastName: "Nowak", ShippingFirstName: "Zuzanna",
				Email: "anna@example.com", Phone: "+48123456789",
			},
			wantName: "Zuzanna", wantPhone: "+48123456789", wantEmail: "anna@example.com",
		},
		{
			name: "contact found under another name keeps the order's recipient",
			client: entity.ClientDetails{
				FirstName: "Zuzanna", LastName: "Zimon",
				ShippingFirstName: "Zuzanna", ShippingLastName: "Zimon",
				Email: "zuzibeauty@wp.pl", Phone: "662914888",
			},
			// The contact upsert matched DAMIAN BELLON's record by phone.
			contactID: "739178000000796601",
			wantName:  "Zuzanna Zimon", wantPhone: "662914888", wantEmail: "zuzibeauty@wp.pl",
		},
		{
			name: "checkout mask is not a phone",
			client: entity.ClientDetails{
				FirstName: "Anna", LastName: "Nowak",
				Email: "anna@example.com", Phone: "+48 ___ ___ ___",
			},
			wantName: "Anna Nowak", wantPhone: "", wantEmail: "anna@example.com",
		},
		{
			name: "re-push of a synced order sends the recipient too",
			client: entity.ClientDetails{
				FirstName: "Anna", LastName: "Nowak",
				ShippingFirstName: "Zuzanna", ShippingLastName: "Zimon",
				Email: "zuzibeauty@wp.pl", Phone: "662914888",
			},
			existingZohoId: "739178000059413569",
			contactID:      "739178000000796601",
			wantName:       "Zuzanna Zimon", wantPhone: "662914888", wantEmail: "zuzibeauty@wp.pl",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order := pushableOrder()
			client := tt.client
			client.Country, client.ZipCode = "Poland", "00-001"
			order.ClientDetails = &client

			repo := &fakeRepo{zohoId: tt.existingZohoId, order: order}
			zoho := &fakeZoho{contactID: tt.contactID}
			if _, err := pushTestCore(repo, zoho).PushOrderToZoho(order.OrderId); err != nil {
				t.Fatalf("PushOrderToZoho() error = %v", err)
			}

			sent := zoho.createdOrder
			if tt.existingZohoId != "" {
				sent = zoho.updatedOrder
			}
			if sent.RecipientName != tt.wantName {
				t.Errorf("RecipientName = %q, want %q", sent.RecipientName, tt.wantName)
			}
			if sent.RecipientPhone != tt.wantPhone {
				t.Errorf("RecipientPhone = %q, want %q", sent.RecipientPhone, tt.wantPhone)
			}
			if sent.RecipientEmail != tt.wantEmail {
				t.Errorf("RecipientEmail = %q, want %q", sent.RecipientEmail, tt.wantEmail)
			}

			// The Contact binding is unchanged: whatever the upsert resolved, under the
			// customer's own name, not the recipient's.
			wantContact := tt.contactID
			if wantContact == "" {
				wantContact = "contact-1"
			}
			if sent.ContactName.ID != wantContact {
				t.Errorf("Contact_Name = %q, want %q", sent.ContactName.ID, wantContact)
			}
			if zoho.contactSent.FirstName != tt.client.FirstName || zoho.contactSent.LastName != tt.client.LastName {
				t.Errorf("contact upserted as %q %q, want the customer %q %q",
					zoho.contactSent.FirstName, zoho.contactSent.LastName, tt.client.FirstName, tt.client.LastName)
			}
		})
	}
}

func TestClientDetails_RecipientName(t *testing.T) {
	tests := []struct {
		name   string
		client entity.ClientDetails
		want   string
	}{
		{"shipping", entity.ClientDetails{FirstName: "A", LastName: "B", ShippingFirstName: "C", ShippingLastName: "D"}, "C D"},
		{"shipping last name only", entity.ClientDetails{FirstName: "A", LastName: "B", ShippingLastName: "D"}, "D"},
		{"no shipping", entity.ClientDetails{FirstName: "A", LastName: "B"}, "A B"},
		{"whitespace shipping", entity.ClientDetails{FirstName: "A", LastName: "B", ShippingFirstName: " ", ShippingLastName: " "}, "A B"},
		{"nothing", entity.ClientDetails{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.client.RecipientName(); got != tt.want {
				t.Errorf("RecipientName() = %q, want %q", got, tt.want)
			}
		})
	}
}
