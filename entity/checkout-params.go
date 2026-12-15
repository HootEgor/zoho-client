package entity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"zohoclient/internal/lib/validate"

	"github.com/biter777/countries"
)

type Source string

const (
	SourceOpenCart Source = "opencart"

	CurrencyUAH = "UAH"
	CurrencyPLN = "PLN"
	CurrencyEUR = "EUR"
	CurrencyUSD = "USD"
)

type CheckoutParams struct {
	ClientDetails *ClientDetails `json:"client_details" bson:"client_details" validate:"required"`
	LineItems     []*LineItem    `json:"line_items" bson:"line_items" validate:"required,min=1,dive"`
	Total         float64        `json:"total" bson:"total" validate:"required,min=1"`
	SubTotal      float64        `json:"sub_total" bson:"sub_total"`
	ShippingTitle string         `json:"shipping_title,omitempty" bson:"shipping_title,omitempty"`
	Shipping      float64        `json:"shipping,omitempty" bson:"shipping,omitempty"`
	CouponTitle   string         `json:"coupon_title,omitempty" bson:"coupon_title,omitempty"`
	Coupon        float64        `json:"coupon,omitempty" bson:"coupon,omitempty"`
	TaxTitle      string         `json:"tax_title" bson:"tax_title"`
	TaxValue      float64        `json:"tax_value" bson:"tax_value"`
	DiscountTitle string         `json:"discount_title,omitempty" bson:"discount_title,omitempty"`
	Discount      float64        `json:"discount,omitempty" bson:"discount,omitempty"`
	// Currency is checked against the shop's configured currency list at Validate() time —
	// which currencies a shop sells in varies per site, so it cannot be an `oneof` tag.
	Currency       string    `json:"currency" bson:"currency" validate:"required"`
	CurrencyValue  float64   `json:"currency_value,omitempty" bson:"currency_value,omitempty"`
	OrderId        int64     `json:"order_id" bson:"order_id" validate:"required"`
	Created        time.Time `json:"created" bson:"created"`
	Status         string    `json:"status" bson:"status"`
	StatusId       int       `json:"status_id,omitempty" bson:"status_id,omitempty"`
	InvoiceId      string    `json:"invoice_id,omitempty" bson:"invoice_id,omitempty"`
	InvoiceFile    string    `json:"invoice_file,omitempty" bson:"invoice_file,omitempty"`
	ProformaId     string    `json:"proforma_id,omitempty" bson:"proforma_id,omitempty"`
	ProformaFile   string    `json:"proforma_file,omitempty" bson:"proforma_file,omitempty"`
	Source         Source    `json:"source,omitempty" bson:"source"`
	Comment        string    `json:"comment,omitempty" bson:"comment,omitempty"`
	ShippingCode   string    `json:"shipping_code,omitempty" bson:"shipping_code,omitempty"`
	ShippingMethod string    `json:"shipping_method,omitempty" bson:"shipping_method,omitempty"`
	// PaymentCode is oc_order.payment_code, the OpenCart payment module the customer chose.
	PaymentCode string `json:"payment_code,omitempty" bson:"payment_code,omitempty"`
	// PosID is the Tranzzo checkout id (cr_register.merchant) of the cash register ruleta stamped on
	// the order as oc_order.register_id. Empty until the payment module asks for a register, and
	// always empty on a shop without site.features.cash_register.
	PosID string `json:"pos_id,omitempty" bson:"pos_id,omitempty"`

	// Payment data populated from wfsync columns in oc_order table.
	// wfsync is an external service that writes Stripe webhook data into OpenCart.
	PostTerminal string `json:"post_terminal,omitempty" bson:"post_terminal,omitempty"` // parcel-locker code from oc_order_simple_fields (column per site.post_terminal_field)
	// OtherRecipient is set when the customer ticked «Отримувач — інша особа» at checkout.
	OtherRecipient *OtherRecipient `json:"other_recipient,omitempty" bson:"other_recipient,omitempty"`

	PaymentStatus    string `json:"payment_status,omitempty" bson:"payment_status,omitempty"`         // wf_payment_status: Stripe status string (e.g. "succeeded", "pending")
	PaymentId        string `json:"payment_id,omitempty" bson:"payment_id,omitempty"`                 // wf_payment_id: Stripe PaymentIntent ID (pi_xxx)
	PaymentAmount    int64  `json:"payment_amount,omitempty" bson:"payment_amount,omitempty"`         // wf_payment_amount: amount in cents
	PaymentSessionId string `json:"payment_session_id,omitempty" bson:"payment_session_id,omitempty"` // wf_payment_session: Stripe Checkout Session ID (cs_xxx)
}

func (c *CheckoutParams) Bind(_ *http.Request) error {
	c.Created = time.Now()
	return validate.Struct(c)
}

// Validate checks the order is complete enough to sync. allowedCurrency reports whether a
// currency code is one the shop sells in; pass nil to skip that check. It is a function rather
// than a config type because internal/config imports this package.
func (c *CheckoutParams) Validate(allowedCurrency func(string) bool) error {
	if len(c.LineItems) == 0 {
		return fmt.Errorf("no line items")
	}
	if c.ClientDetails == nil {
		return fmt.Errorf("no client details")
	}
	if allowedCurrency != nil && !allowedCurrency(c.Currency) {
		return fmt.Errorf("currency %q is not configured for this site", c.Currency)
	}
	return nil
}

// ConversionRate returns oc_order.currency_value: units of the order's currency per unit of the
// shop's base currency, in which OpenCart stores every amount. A missing or non-positive value
// reads as 1, i.e. no conversion.
func (c *CheckoutParams) ConversionRate() float64 {
	if c.CurrencyValue <= 0 {
		return 1
	}
	return c.CurrencyValue
}

// InOrderCurrency returns the order with every amount converted from the base currency into the
// currency the customer was charged in — the figures Zoho has to hold, since the Sales Order is
// labelled with that currency and the payment link is raised from it. An order in the base
// currency is returned unchanged, not copied, so its arithmetic stays exactly as it was.
// PaymentAmount is not converted: the payment side writes it in the charged currency already.
func (c *CheckoutParams) InOrderCurrency() *CheckoutParams {
	r := c.ConversionRate()
	if r == 1 {
		return c
	}
	cp := *c
	cp.Total *= r
	cp.SubTotal *= r
	cp.Shipping *= r
	cp.Coupon *= r
	cp.TaxValue *= r
	cp.Discount *= r
	cp.LineItems = make([]*LineItem, len(c.LineItems))
	for i, li := range c.LineItems {
		if li == nil {
			continue
		}
		item := *li
		item.Price *= r
		item.Tax *= r
		item.Total *= r
		item.MasterPrice *= r
		cp.LineItems[i] = &item
	}
	return &cp
}

// TaxRate returns the order's VAT rate as a percentage (e.g. 23.0). Returns 0 if not applicable.
func (c *CheckoutParams) TaxRate() float64 {
	return c.VatRate() * 100
}

// VatRate returns the order's VAT rate as a decimal (e.g. 0.23). It is taken from the per-unit
// rate carried on a line item (its tax/price is the catalogue rate, unaffected by shipping or
// by any order-level reduction). Only when no line carries a usable rate does it fall back to
// the rate implied by tax_value over sub_total.
//
// An order with no VAT in its totals (tax_value 0) is VAT-free whatever its lines say: the
// admin order editor leaves the catalogue tax on order_product while totalling a non-EU order
// without VAT (orders 17977, 17978). Taking the line rate there would read the whole total as
// gross and turn its "VAT" into a phantom discount in Zoho.
func (c *CheckoutParams) VatRate() float64 {
	if c.TaxValue <= 0 {
		return 0
	}
	if r := c.nominalTaxRate(); r > 0 {
		return r
	}
	if c.TaxValue > 0 && c.SubTotal > 0 {
		return c.TaxValue / c.SubTotal
	}
	return 0
}

// LawfulTax returns the VAT actually contained in the amount the customer was charged,
// (Total - Shipping) x rate / (1 + rate). Shipping is excluded because OpenCart adds it after
// tax and never taxes it — it is not part of the taxable base on either side of the sync.
//
// A discount granted at the moment of sale is excluded from the taxable base (ustawa o VAT,
// art. 29a ust. 7 pkt 2), so on a correctly configured shop order_total.tax must equal this.
// Where it does not, the shop is declaring VAT on money the customer never paid — see
// docs/OPENCART_VAT_BUG_RU.md. Callers use the gap as a health check, not to alter the totals.
func (c *CheckoutParams) LawfulTax() float64 {
	r := c.VatRate()
	if r <= 0 {
		return 0
	}
	return (c.Total - c.Shipping) * r / (1 + r)
}

// nominalTaxRate returns the order's per-unit VAT rate as a decimal (e.g. 0.23), taken from
// the first line item that carries both a price and a tax. OpenCart stores line tax per unit
// at the item's own price, so tax/price is the catalogue VAT rate regardless of order-level
// coupons or discounts. Returns 0 when no line carries usable values.
func (c *CheckoutParams) nominalTaxRate() float64 {
	for _, li := range c.LineItems {
		if li != nil && li.Price > 0 && li.Tax > 0 {
			return li.Tax / li.Price
		}
	}
	return 0
}

// GetDiscount calculates the discount applied to the order.
// Base total = sum of LineItem.Total (without tax).
// Discount = Base total - (Total - TaxValue - Shipping).
// Returns: discount value, discount percentage (e.g., 10.0 for 10%).
func (c *CheckoutParams) GetDiscount() (float64, float64) {
	var baseTotal float64
	for _, item := range c.LineItems {
		baseTotal += item.Total
	}
	if baseTotal == 0 {
		return 0, 0
	}
	actualTotal := c.Total - c.TaxValue - c.Shipping
	discount := baseTotal - actualTotal
	percent := (discount / baseTotal) * 100
	return discount, percent
}

type LineItem struct {
	Name   string  `json:"name" validate:"required"`
	Id     int64   `json:"id,omitempty" bson:"id"`
	Uid    string  `json:"uid,omitempty" bson:"uid"`
	ZohoId string  `json:"zoho_id,omitempty" bson:"zoho_id"`
	Qty    float64 `json:"qty" validate:"required,min=1"`
	Price  float64 `json:"price" validate:"required,min=1"`
	Tax    float64 `json:"tax" validate:"required,min=1"`
	Total  float64 `json:"total" validate:"required,min=1"`
	Sku    string  `json:"sku,omitempty" bson:"sku"`
	// MasterPrice is the product's ordinary catalogue price. When it exceeds Price,
	// the line is treated as carrying a per-line "special price" discount on Zoho sync.
	MasterPrice float64 `json:"master_price,omitempty" bson:"master_price,omitempty"`
}

type ClientDetails struct {
	FirstName string `json:"first_name" bson:"first_name" validate:"required"`
	LastName  string `json:"last_name" bson:"last_name" validate:"required"`
	Email     string `json:"email" bson:"email" validate:"required,email"`
	Phone     string `json:"phone" bson:"phone"`
	Country   string `json:"country" bson:"country"`
	ZipCode   string `json:"zip_code" bson:"zip_code"`
	Region    string `json:"region" bson:"region"`
	City      string `json:"city" bson:"city"`
	CityId    int64  `json:"city_id" bson:"city_id"`
	Street    string `json:"street" bson:"street"`
	TaxId     string `json:"tax_id" bson:"tax_id"`
	GroupId   int64  `json:"group_id" bson:"group_id"`
	// ShippingFirstName and ShippingLastName name the recipient from the order's delivery
	// address, who may differ from the customer placing it.
	ShippingFirstName string `json:"shipping_first_name,omitempty" bson:"shipping_first_name,omitempty"`
	ShippingLastName  string `json:"shipping_last_name,omitempty" bson:"shipping_last_name,omitempty"`
}

// RecipientName returns the delivery-address name, falling back to the customer's own when the
// order carries none.
func (c *ClientDetails) RecipientName() string {
	name := strings.TrimSpace(c.ShippingFirstName + " " + c.ShippingLastName)
	if name == "" {
		name = strings.TrimSpace(c.FirstName + " " + c.LastName)
	}
	return name
}

func (c *ClientDetails) TrimSpaces() {
	c.FirstName = strings.TrimSpace(c.FirstName)
	c.LastName = strings.TrimSpace(c.LastName)
	c.ShippingFirstName = strings.TrimSpace(c.ShippingFirstName)
	c.ShippingLastName = strings.TrimSpace(c.ShippingLastName)
	c.Email = strings.TrimSpace(c.Email)
	c.Phone = strings.TrimSpace(c.Phone)
	c.Country = strings.TrimSpace(c.Country)
	c.ZipCode = strings.TrimSpace(c.ZipCode)
	c.City = strings.TrimSpace(c.City)
	c.Street = strings.TrimSpace(c.Street)
}

func (c *ClientDetails) CountryCode() string {
	if c.Country == "" {
		return ""
	}
	if len(c.Country) == 2 {
		return c.Country
	}
	country := countries.ByName(c.Country)
	code := country.Alpha2()
	if len(code) == 2 {
		return code
	}
	return ""
}

func (c *ClientDetails) NormalizeZipCode() string {
	// Проверка на формат 00-000
	match, _ := regexp.MatchString(`^\d{2}-\d{3}$`, c.ZipCode)
	if match {
		return c.ZipCode
	}

	// Достаем только цифры
	var digits strings.Builder
	for _, r := range c.ZipCode {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}

	code := digits.String()

	// Дополняем/обрезаем до 5 символов
	if len(code) < 5 {
		code = strings.Repeat("0", 5-len(code)) + code
	} else if len(code) > 5 {
		code = code[:5]
	}

	// Преобразуем к виду 00-000
	return code[:2] + "-" + code[2:]
}

// ParseTaxId extracts a tax ID from a JSON-formatted string based on the given field ID and assigns it to the ClientDetails.
// Returns an error if the provided raw data is invalid JSON or the extraction fails.
// Supports both flat form {"2":"DE362155758"} and OpenCart's nested form
// {"account":{"2":"38384854"}} (also "order"/"affiliate" scopes).
func (c *ClientDetails) ParseTaxId(fieldId, raw string) error {
	if fieldId == "" || raw == "" {
		return nil
	}
	var nested map[string]map[string]string
	if err := json.Unmarshal([]byte(raw), &nested); err == nil {
		for _, scope := range nested {
			if v, ok := scope[fieldId]; ok && v != "" {
				c.TaxId = v
				return nil
			}
		}
		return nil
	}
	var flat map[string]string
	if err := json.Unmarshal([]byte(raw), &flat); err != nil {
		return err
	}
	c.TaxId = flat[fieldId]
	return nil
}

// minPhoneDigits is the fewest digits a usable phone number carries. A country code alone ("+48")
// has two or three, which is all a checkout input mask leaves behind when nobody fills it.
const minPhoneDigits = 7

// UsablePhone returns phone unchanged when it looks like a real number, or "" when it is an
// input-mask placeholder ("+48 ___ ___ ___"), a partly filled mask, or too short to dial. Zoho
// types Contacts.Phone as phone and rejects such a value with INVALID_DATA, which fails the whole
// upsert, so it is better sent empty.
func UsablePhone(phone string) string {
	if strings.ContainsRune(phone, '_') {
		return ""
	}
	digits := 0
	for _, r := range phone {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	if digits < minPhoneDigits {
		return ""
	}
	return phone
}

// OtherRecipient is the person a parcel goes to when it is not the customer. The shop asks for a
// name and, depending on its checkout settings, a phone; it never asks for an e-mail.
type OtherRecipient struct {
	Name  string `json:"name,omitempty" bson:"name,omitempty"`
	Phone string `json:"phone,omitempty" bson:"phone,omitempty"`
}
