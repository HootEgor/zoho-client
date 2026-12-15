package core

import (
	"io"
	"log/slog"
	"testing"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

func TestRecipientFields(t *testing.T) {
	uaSite := uaRecipientSite(t)
	const comment = "Тест , Чи потрібно телефонувати?: Так, Отримувач — інша особа: Так, Ім'я отримувача: Пархоменко Ольга"
	// Order 200102: on .ua the branch is the delivery address, field29 (PostTerminal) stays NULL.
	const npBranch = "Відділення №49 (до 30 кг на одне місце): вул. Вінграновського, 56а/1"
	const npTerminal = "Поштомат №5521: вул. Хрещатик, 22 (під'їзд 1)"
	const street = "вул. Миру, 10/3"

	tests := []struct {
		name   string
		site   *config.SiteSettings
		method string
		code   string
		street string
		other  *entity.OtherRecipient
		want   recipientFields
	}{
		{
			name:   "customer is the recipient, Nova Poshta branch",
			site:   uaSite,
			method: "Нова Пошта",
			code:   "novaposhta.novaposhta",
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Branch: npBranch, Description: comment,
			},
		},
		{
			name:   "another person with name and phone",
			site:   uaSite,
			method: "Нова Пошта",
			other:  &entity.OtherRecipient{Name: "Пархоменко Ольга", Phone: "+380 67 111 2233"},
			want: recipientFields{
				Name: "Пархоменко Ольга", Phone: "+380 67 111 2233", Email: "",
				Country: "Україна", Branch: npBranch,
				Description: "Отримувач — інша особа: Пархоменко Ольга, +380 67 111 2233\n" + comment,
			},
		},
		{
			name:   "another person, shop gave no phone: nothing borrowed from the customer",
			site:   uaSite,
			method: "Нова Пошта",
			other:  &entity.OtherRecipient{Name: "Пархоменко Ольга"},
			want: recipientFields{
				Name: "Пархоменко Ольга", Phone: "", Email: "",
				Country: "Україна", Branch: npBranch,
				Description: "Отримувач — інша особа: Пархоменко Ольга\n" + comment,
			},
		},
		{
			name:   "another person, phone is an input mask",
			site:   uaSite,
			method: "Нова Пошта",
			other:  &entity.OtherRecipient{Name: "Пархоменко Ольга", Phone: "+380 __ ___ ____"},
			want: recipientFields{
				Name: "Пархоменко Ольга", Phone: "", Email: "",
				Country: "Україна", Branch: npBranch,
				Description: "Отримувач — інша особа: Пархоменко Ольга, +380 __ ___ ____\n" + comment,
			},
		},
		{
			name:   "block off on the site: other recipient ignored",
			site:   config.DefaultSiteSettings(),
			method: "Нова Пошта",
			other:  &entity.OtherRecipient{Name: "Пархоменко Ольга"},
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Branch: npBranch, Description: comment,
			},
		},
		{
			name:   "not Nova Poshta: no branch",
			site:   uaSite,
			method: "InPost Paczkomat",
			code:   "filterit1.filterit1",
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Description: comment,
			},
		},
		{
			name:   "Filterit branch (200102)",
			site:   uaSite,
			method: "Відділення",
			code:   "filterit0.filterit0",
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Branch: npBranch, Description: comment,
			},
		},
		{
			name:   "Filterit parcel terminal",
			site:   uaSite,
			method: "Поштомат",
			code:   "filterit0.filterit1",
			street: npTerminal,
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Branch: npTerminal, Description: comment,
			},
		},
		{
			name:   "Filterit courier: the address is a street, no branch",
			site:   uaSite,
			method: "Кур'єр",
			code:   "filterit0.filterit2",
			street: street,
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Description: comment,
			},
		},
		{
			name:   "Nova Post Europe: no branch",
			site:   uaSite,
			method: "Nova Post",
			code:   "filterit3.filterit0",
			street: street,
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Description: comment,
			},
		},
		{
			name:   "Nova Poshta resolved by shipping code",
			site:   uaSite,
			method: "",
			code:   "novaposhta.novaposhta",
			want: recipientFields{
				Name: "Софія тест Пархоменко тест", Phone: "+380 98 102 1897", Email: "sofia@example.com",
				Country: "Україна", Branch: npBranch, Description: comment,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Core{log: slog.New(slog.NewTextHandler(io.Discard, nil)), site: tt.site}
			street := tt.street
			if street == "" {
				street = npBranch
			}
			oc := &entity.CheckoutParams{
				Comment:        comment,
				ShippingCode:   tt.code,
				ShippingMethod: tt.method,
				OtherRecipient: tt.other,
				ClientDetails: &entity.ClientDetails{
					FirstName: "Софія тест", LastName: "Пархоменко тест",
					Phone: "+380 98 102 1897", Email: "sofia@example.com", Country: "Україна",
					Street: street,
				},
			}
			if got := c.recipientFields(oc); got != tt.want {
				t.Errorf("recipientFields() =\n %+v\nwant\n %+v", got, tt.want)
			}
		})
	}
}

// TestBuildZohoOrder_OtherRecipient checks the resolved recipient reaches the Sales Order fields.
func TestBuildZohoOrder_OtherRecipient(t *testing.T) {
	c := &Core{log: slog.New(slog.NewTextHandler(io.Discard, nil)), site: uaRecipientSite(t), shippingItemZohoId: testShippingZohoID}
	oc := goldenOrder()
	oc.ShippingMethod = "Нова Пошта"
	oc.ShippingCode = "novaposhta.novaposhta"
	oc.PostTerminal = "5a39e542-e1c2-11e3-8c4a-0050568002cf"
	oc.ClientDetails.Street = "Відділення №49 (до 30 кг на одне місце): вул. Вінграновського, 56а/1"
	oc.OtherRecipient = &entity.OtherRecipient{Name: "Пархоменко Ольга"}

	order, _ := c.buildZohoOrder(oc, "CONTACT1")
	if order.RecipientBranch != oc.ClientDetails.Street {
		t.Errorf("RecipientBranch = %q, want the delivery address %q", order.RecipientBranch, oc.ClientDetails.Street)
	}
	if order.PostTerminal != oc.PostTerminal {
		t.Errorf("PostTerminal = %q, want %q", order.PostTerminal, oc.PostTerminal)
	}
	if order.RecipientName != "Пархоменко Ольга" || order.RecipientPhone != "" || order.RecipientEmail != "" {
		t.Errorf("recipient = %q/%q/%q", order.RecipientName, order.RecipientPhone, order.RecipientEmail)
	}
	if order.RecipientCountry != "Poland" {
		t.Errorf("RecipientCountry = %q, want the delivery country", order.RecipientCountry)
	}
	if want := "Отримувач — інша особа: Пархоменко Ольга\nleave at reception"; order.Description != want {
		t.Errorf("Description = %q, want %q", order.Description, want)
	}
}

// uaRecipientSite resolves the UA shop's other-recipient block and its Nova Poshta module code
// through Config, as the service does at startup.
func uaRecipientSite(t *testing.T) *config.SiteSettings {
	t.Helper()
	conf := &config.Config{}
	conf.Site.ShippingCodeMap = map[string]string{
		"novaposhta.novaposhta": config.PostKeyNovaPoshtaBranch,
		"filterit0.filterit0":   config.PostKeyNovaPoshtaBranch,
		"filterit0.filterit1":   config.PostKeyNovaPoshtaTerminal,
		"filterit0.filterit2":   config.PostKeyNovaPoshtaCourier,
		"filterit3.filterit0":   config.PostKeyNovaPoshtaEU,
	}
	conf.Site.OtherRecipient.FlagField = "field30"
	conf.Site.OtherRecipient.NameField = "field31"
	conf.Site.OtherRecipient.PhoneField = "field36"
	conf.Site.OtherRecipient.YesValues = []string{"Так", "Yes"}
	site, err := conf.SiteSettings()
	if err != nil {
		t.Fatalf("SiteSettings() error = %v", err)
	}
	return site
}
