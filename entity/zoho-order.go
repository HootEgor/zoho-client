package entity

// ZohoOrder represents a Sales Order record in Zoho CRM (Sales_Orders module).
// JSON field names map to Zoho CRM Sales_Orders module API names.
// Ref: https://www.zoho.com/crm/developer/docs/api/v8/modules/sales-orders.html
type ZohoOrder struct {
	ContactName    ContactName   `json:"Contact_Name"`
	OrderedItems   []OrderedItem `json:"Ordered_Items"`
	Discount       float64       `json:"GetDiscount"`
	DiscountP      float64       `json:"DiscountP"`
	CouponTitle    string        `json:"Promocode"`
	CouponValue    float64       `json:"Promocode_discount"`
	Description    string        `json:"Description"`
	CustomerNo     string        `json:"Customer_No"`
	ShippingState  string        `json:"Shipping_State"`
	Tax            float64       `json:"Tax"`
	VAT            float64       `json:"VAT"`
	GrandTotal     float64       `json:"Grand_Total"`
	SubTotal       float64       `json:"Sub_Total"`
	Currency       string        `json:"Currency"`
	BillingCountry string        `json:"Billing_Country"`
	Carrier        string        `json:"Carrier"`
	// Status is left empty on an update: Zoho owns the status once the order exists there.
	Status             string          `json:"Status,omitempty"`
	SalesCommission    float64         `json:"Sales_Commission"`
	DueDate            string          `json:"Due_Date"`
	BillingStreet      string          `json:"Billing_Street"`
	Adjustment         float64         `json:"Adjustment"`
	TermsAndConditions string          `json:"Terms_and_Conditions"`
	BillingCode        string          `json:"Billing_Code"`
	ProductDetails     []ProductDetail `json:"Product_Details,omitempty"`
	Subject            string          `json:"Subject"`
	IDsite             string          `json:"ID_site"`
	NIP                string          `json:"NIP,omitempty"`
	Location           string          `json:"Location_DR"`
	OrderSource        string          `json:"Order_Source"`
	Postcode           string          `json:"postcode,omitempty"`
	RecipientCountry   string          `json:"A68fdec5b7ce138314daea92f2d691979,omitempty"`
	RecipientRegion    string          `json:"A937d270ccec10931cb2e573c485513f8,omitempty"`
	RecipientCity      string          `json:"Ac41409d106628a2bb742c9ac4214318f,omitempty"`
	RecipientAddress   string          `json:"A0d3aa57fb7d0fc67725ca891b3965663,omitempty"`
	RecipientCityId    string          `json:"A4ec4d0d585096ba020b4400761a90d5f,omitempty"`
	PostTerminal       string          `json:"A6994cbefd0422b84c177176fa76fd602,omitempty"`
	// RecipientBranch is «Отделение получателя (Номер или строка)», the Nova Poshta branch or
	// parcel terminal the waybill is addressed to. PostTerminal keeps the same value as information.
	RecipientBranch string `json:"A89c4e8d2d936c1caf0738207933fa0e3,omitempty"`
	PostType           string          `json:"Post_type,omitempty"`
	// RecipientName, RecipientPhone and RecipientEmail («ФИО / Телефон / E-mail получателя») come
	// from the OpenCart order, not from the Contact: an upserted Contact matched by email or phone
	// may carry someone else's name, and these fields go onto the waybill. For an order whose
	// recipient is another person they hold that person's details, never the customer's.
	RecipientName  string `json:"A0887ffac4e3b73fb6168af580709fd74,omitempty"`
	RecipientPhone string `json:"A737a105054835f9641fb492dda0c26c3,omitempty"`
	RecipientEmail string `json:"A4fe667f6f70c0892ac7e10ed209260b8,omitempty"`
	// PaymentForm is the «Форма оплати» picklist, resolved from oc_order.payment_code.
	PaymentForm string `json:"A67009337d06a87048a5191c37c024082,omitempty"`
	// PosID is the Tranzzo checkout id of the cash register that takes the payment.
	PosID string `json:"posId,omitempty"`
	// FOP is the FOPs record whose Tranzzo_checkout_id equals PosID.
	FOP *ZohoLookup `json:"FOP,omitempty"`
}

// ZohoLookup is a lookup field value: the id of the referenced record.
type ZohoLookup struct {
	ID string `json:"id"`
}

// ZohoOrderPos updates only the cash-register fields of an existing Sales Order, for an order whose
// register was assigned after it reached Zoho.
type ZohoOrderPos struct {
	PosID string      `json:"posId"`
	FOP   *ZohoLookup `json:"FOP,omitempty"`
}

type ContactName struct {
	ID string `json:"id"`
}

type OrderedItem struct {
	Product   ZohoProduct `json:"Product_Name"`
	Quantity  int64       `json:"Quantity"`
	Discount  float64     `json:"GetDiscount"`
	DiscountP float64     `json:"DiscountP"`
	ListPrice float64     `json:"List_Price"`
	Total     float64     `json:"Total"`
}

type ZohoProduct struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

// ZohoOrderRecord is a Sales Order as Zoho returns it on GET, limited to the fields needed to
// audit and repair an already-synced order.
// Ref: https://www.zoho.com/crm/developer/docs/api/v8/get-records.html
type ZohoOrderRecord struct {
	ID           string               `json:"id"`
	Subject      string               `json:"Subject"`
	IDsite       string               `json:"ID_site"`
	ModifiedTime string               `json:"Modified_Time"`
	GrandTotal   float64              `json:"Grand_Total"`
	OrderedItems []ZohoOrderedItemRow `json:"Ordered_Items"`
}

// ZohoOrderedItemRow is one existing subform row, carrying the row id Zoho assigned it.
type ZohoOrderedItemRow struct {
	ID        string      `json:"id"`
	Product   ZohoProduct `json:"Product_Name"`
	Quantity  float64     `json:"Quantity"`
	ListPrice float64     `json:"List_Price"`
	DiscountP float64     `json:"DiscountP"`
	Total     float64     `json:"Total"`
}

// OrderedItemPatch updates an existing subform row in place. The row id is mandatory: a row sent
// without one is APPENDED as a new line rather than updating anything, and rows left out of the
// payload are kept untouched.
// Ref: https://www.zoho.com/crm/developer/docs/api/v8/update-subforms.html
type OrderedItemPatch struct {
	ID        string      `json:"id"`
	Product   ZohoProduct `json:"Product_Name"`
	Quantity  int64       `json:"Quantity"`
	ListPrice float64     `json:"List_Price"`
	DiscountP float64     `json:"DiscountP"`
	Total     float64     `json:"Total"`
}

type ProductDetail struct {
	Product     ProductID `json:"product"`
	Quantity    int       `json:"quantity"`
	Discount    float64   `json:"GetDiscount"`
	ProductDesc string    `json:"product_description"`
	UnitPrice   float64   `json:"Unit Price"`
	LineTax     []LineTax `json:"line_tax"`
}

type ProductID struct {
	ID string `json:"id"`
}

type LineTax struct {
	Percentage float64 `json:"percentage"`
	Name       string  `json:"name"`
}
