package config

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"zohoclient/entity"
)

// Logical post-type keys. A shop's OpenCart shipping module codes map onto these
// (site.shipping_code_map), and these map onto the Zoho Post_type picklist (zoho.post_types).
// The indirection exists because both halves differ per shop while the keyword rules that read
// a shipping method name ("InPost Paczkomat", "DHL Kurier", …) are generic.
const (
	PostKeyInPost         = "inpost"
	PostKeyInPostCourier  = "inpost_courier"
	PostKeyInPostTerminal = "inpost_terminal"
	PostKeyDHLCourier     = "dhl_courier"
	PostKeyPickup         = "pickup"

	// The UA shop's carriers. Its OpenCart says only "Нова Пошта" for all of them — one module
	// code (novaposhta.novaposhta), one method name — so only the courier variant can be told
	// apart, and then only when the name says so. Europe is left to shipping_code_map: it needs a
	// module code of its own before anything can resolve to it.
	PostKeyNovaPoshtaBranch   = "nova_poshta_branch"
	PostKeyNovaPoshtaTerminal = "nova_poshta_terminal"
	PostKeyNovaPoshtaCourier  = "nova_poshta_courier"
	PostKeyNovaPoshtaEU       = "nova_poshta_eu"
	PostKeyUkrposhtaIntl      = "ukrposhta_intl"
)

// Payment sources. A shop's payment facts either come from the wfsync service, which writes the
// wf_payment_* columns onto oc_order while it drives Stripe, or from Tranzzo, whose payments are
// processed inside OpenCart and recorded in a table of the shop's own database. The choice is per
// shop and is independent of the Payments feature flag: the flag says whether payments reach Zoho
// at all, the source says where they are read from. Everything downstream of the read — the
// logical status vocabulary, the Zoho Payments picklist, zoho_payment_id / zoho_payment_status —
// is shared, so a source supplies payment facts and nothing else.
const (
	PaymentSourceWfsync  = "wfsync"
	PaymentSourceTranzzo = "tranzzo"
)

// Logical order-total keys, mapped to a shop's oc_order_total.code values.
const (
	TotalKeySubTotal = "sub_total"
	TotalKeyShipping = "shipping"
	TotalKeyCoupon   = "coupon"
	TotalKeyTax      = "tax"
	TotalKeyTotal    = "total"
	TotalKeyDiscount = "discount"
)

// SiteSettings is the resolved, validated description of the one OpenCart shop and Zoho picklist
// vocabulary this process serves. It is built once at startup by Config.SiteSettings() and then
// treated as immutable — read concurrently by the order poller, the customer poller and the HTTP
// handlers without further synchronisation.
type SiteSettings struct {
	Name string

	// Location is TimeZone already parsed; used for OpenCart datetime columns and Zoho timestamps.
	Location             *time.Location
	LanguageID           int
	LookbackDays         int
	BatchLimit           int
	PollInterval         time.Duration
	CustomerPollInterval time.Duration

	NipCustomFieldID  string
	PostTerminalField string
	// OtherRecipient is the checkout's «recipient is another person» block; nil when off.
	OtherRecipient  *OtherRecipientFields
	ShippingItemUID string
	Currencies      []string

	PollStatuses    []int
	StatusNew       int
	StatusCanceled  int
	b2bGroupIDs     map[int64]bool
	customerCats    map[int64]string
	totalCodes      map[string]string
	shippingCodeMap map[string]string

	Payments      bool
	PaymentSource string
	CustomerSync  bool
	B2B           bool
	// CashRegister enables posId / FOP on Sales Orders; CashRegisterPrefix names ruleta's tables.
	CashRegister       bool
	CashRegisterPrefix string

	ZohoLocation    string
	ZohoOrderSource string
	ZohoTerms       string
	ChunkSize       int
	B2BPipeline     string

	orderStatus    map[int]string
	orderStatusB2B map[int]string
	// orderStatusAlias is inbound-only: Zoho Status name → OpenCart id, consulted after orderStatus.
	orderStatusAlias map[string]int
	postTypes        map[string]string
	paymentStatus    map[string]string
	paymentForms     map[string]string
}

// DefaultSiteSettings returns the settings the service behaved by before any of this was
// configurable — the first shop's values. Config.SiteSettings() starts from these and overlays
// whatever the YAML file supplies, so an existing config file keeps its exact behaviour.
func DefaultSiteSettings() *SiteSettings {
	loc, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		// Only reachable on a system with no tzdata at all; UTC keeps the service usable.
		loc = time.UTC
	}
	return &SiteSettings{
		Name:                 "default",
		Location:             loc,
		LanguageID:           2,
		LookbackDays:         30,
		BatchLimit:           10,
		PollInterval:         2 * time.Minute,
		CustomerPollInterval: 5 * time.Minute,

		NipCustomFieldID:  "2",
		PostTerminalField: "field29",
		ShippingItemUID:   "cd3cc23c-6dfb-11ec-b75f-00155d018000",
		Currencies:        []string{"PLN", "EUR"},

		// Statuses 1, 2, 5, 17, 22, 23 — see the payment-link lifecycle note in entity/oc-order.go.
		PollStatuses:   []int{1, 2, 5, 17, 22, 23},
		StatusNew:      1,
		StatusCanceled: 7,
		b2bGroupIDs:    map[int64]bool{6: true, 16: true, 18: true, 19: true},
		customerCats: map[int64]string{
			20: "Інструктори",
			14: "Салони Європа",
			5:  "Салони Польща",
		},
		totalCodes: map[string]string{
			TotalKeySubTotal: "sub_total",
			TotalKeyShipping: "shipping",
			TotalKeyCoupon:   "coupon",
			TotalKeyTax:      "tax",
			TotalKeyTotal:    "total",
			TotalKeyDiscount: "discount",
		},
		shippingCodeMap: map[string]string{
			"filterit1.filterit0":     PostKeyInPostCourier,
			"filterit1.filterit1":     PostKeyInPostTerminal,
			"filterit0.filterit2":     PostKeyInPost,
			"filterit0.filterit0":     PostKeyDHLCourier,
			"filterit2.filterit0":     PostKeyDHLCourier,
			"filterit2.filterit1":     PostKeyDHLCourier,
			"dhl_country.dhl_country": PostKeyDHLCourier,
			"pickup.pickup":           PostKeyPickup,
		},

		Payments:      true,
		PaymentSource: PaymentSourceWfsync,
		CustomerSync:  true,
		B2B:           true,

		CashRegisterPrefix: "cr_",

		ZohoLocation:    "Польша",
		ZohoOrderSource: "OpenCart",
		ZohoTerms:       "Standard terms apply.",
		ChunkSize:       200,
		B2BPipeline:     "B2B",

		orderStatus: map[int]string{
			1:  "Нове",
			17: "Оплачено, формування ТТН",
			5:  "Перевірка та збір",
		},
		orderStatusB2B: map[int]string{
			1:  "Нове замовлення",
			17: "Оплачено формування ТТН",
			5:  "Передано на збір",
		},
		postTypes: map[string]string{
			PostKeyInPost:         "InPost",
			PostKeyInPostCourier:  "InPost (кур'єр)",
			PostKeyInPostTerminal: "InPost (поштомат)",
			PostKeyDHLCourier:     "DHL (кур'єр)",
			PostKeyPickup:         "Самовивіз",

			PostKeyNovaPoshtaBranch:   "Нова Пошта (до відділення)",
			PostKeyNovaPoshtaTerminal: "Нова Пошта (поштомат)",
			PostKeyNovaPoshtaCourier:  "Нова Пошта (кур'єр)",
			PostKeyNovaPoshtaEU:       "Нова Пошта (Європа)",
			PostKeyUkrposhtaIntl:      "Укрпошта (міжнародна)",
		},
		paymentStatus: map[string]string{
			entity.PaymentKeyCreated:    "Створено",
			entity.PaymentKeyInProgress: "В процесі",
			entity.PaymentKeyHeld:       "Кошти зарезервовано",
			entity.PaymentKeyPaid:       "Оплачено",
			entity.PaymentKeyCanceled:   "Скасовано",
			entity.PaymentKeyRefunded:   "Відшкодовано",
			entity.PaymentKeyError:      "Помилка операції",
		},
	}
}

// SiteSettings resolves the site: and zoho: sections into validated settings, falling back to
// DefaultSiteSettings() for every key the file omits. Call once, at startup, and fail the process
// on error: a mistyped picklist key must stop the service, not surface as a silently empty field
// on the first order that reaches Zoho.
func (c *Config) SiteSettings() (*SiteSettings, error) {
	s := DefaultSiteSettings()
	site := c.Site

	if site.Name != "" {
		s.Name = site.Name
	}
	if site.TimeZone != "" {
		loc, err := time.LoadLocation(site.TimeZone)
		if err != nil {
			return nil, fmt.Errorf("site.timezone %q: %w", site.TimeZone, err)
		}
		s.Location = loc
	}
	if site.LanguageID != 0 {
		s.LanguageID = site.LanguageID
	}
	if site.LookbackDays != 0 {
		s.LookbackDays = site.LookbackDays
	}
	if site.BatchLimit != 0 {
		s.BatchLimit = site.BatchLimit
	}
	if site.PollInterval != 0 {
		s.PollInterval = time.Duration(site.PollInterval) * time.Second
	}
	if site.CustomerPollInterval != 0 {
		s.CustomerPollInterval = time.Duration(site.CustomerPollInterval) * time.Second
	}
	if site.NipCustomFieldID != "" {
		s.NipCustomFieldID = site.NipCustomFieldID
	}
	if site.PostTerminalField != "" {
		s.PostTerminalField = site.PostTerminalField
	}
	if or := site.OtherRecipient; or.FlagField != "" {
		s.OtherRecipient = &OtherRecipientFields{
			FlagField:  or.FlagField,
			NameField:  or.NameField,
			PhoneField: or.PhoneField,
			YesValues:  or.YesValues,
			Note:       or.Note,
		}
		if s.OtherRecipient.Note == "" {
			s.OtherRecipient.Note = "Отримувач — інша особа"
		}
	}
	if site.ShippingItemUID != "" {
		s.ShippingItemUID = site.ShippingItemUID
	}
	if len(site.Currencies) > 0 {
		s.Currencies = site.Currencies
	}
	if len(site.OrderStatuses.Poll) > 0 {
		s.PollStatuses = site.OrderStatuses.Poll
	}
	if site.OrderStatuses.New != 0 {
		s.StatusNew = site.OrderStatuses.New
	}
	if site.OrderStatuses.Canceled != 0 {
		s.StatusCanceled = site.OrderStatuses.Canceled
	}
	// An explicitly empty b2b_group_ids list is meaningful (no group is B2B), so the presence of
	// the key is what matters, not its length. cleanenv gives a nil slice for an absent key.
	if site.B2BGroupIDs != nil {
		s.b2bGroupIDs = make(map[int64]bool, len(site.B2BGroupIDs))
		for _, id := range site.B2BGroupIDs {
			s.b2bGroupIDs[id] = true
		}
	}
	if site.CustomerCategories != nil {
		s.customerCats = site.CustomerCategories
	}
	// total_codes is merged, not replaced: a shop that renames one code should not have to
	// restate the other five.
	for k, v := range site.TotalCodes {
		if _, ok := s.totalCodes[k]; !ok {
			return nil, fmt.Errorf("site.total_codes: unknown key %q", k)
		}
		s.totalCodes[k] = v
	}
	if site.ShippingCodeMap != nil {
		s.shippingCodeMap = site.ShippingCodeMap
	}
	if site.Features.Payments != nil {
		s.Payments = *site.Features.Payments
	}
	if src := strings.ToLower(strings.TrimSpace(site.Payments.Source)); src != "" {
		s.PaymentSource = src
	}
	if site.Features.CustomerSync != nil {
		s.CustomerSync = *site.Features.CustomerSync
	}
	if site.Features.B2B != nil {
		s.B2B = *site.Features.B2B
	}
	if site.Features.CashRegister != nil {
		s.CashRegister = *site.Features.CashRegister
	}
	if site.CashRegister.Prefix != "" {
		s.CashRegisterPrefix = site.CashRegister.Prefix
	}

	z := c.Zoho
	if z.Location != "" {
		s.ZohoLocation = z.Location
	}
	if z.OrderSource != "" {
		s.ZohoOrderSource = z.OrderSource
	}
	if z.Terms != "" {
		s.ZohoTerms = z.Terms
	}
	if z.ChunkSize != 0 {
		s.ChunkSize = z.ChunkSize
	}
	if z.B2BPipeline != "" {
		s.B2BPipeline = z.B2BPipeline
	}
	if z.OrderStatusMap != nil {
		s.orderStatus = z.OrderStatusMap
	}
	if z.OrderStatusB2BMap != nil {
		s.orderStatusB2B = z.OrderStatusB2BMap
	}
	if z.OrderStatusAliases != nil {
		s.orderStatusAlias = z.OrderStatusAliases
	}
	if z.PostTypes != nil {
		s.postTypes = z.PostTypes
	}
	if z.PaymentStatuses != nil {
		s.paymentStatus = z.PaymentStatuses
	}
	if z.PaymentForms != nil {
		s.paymentForms = z.PaymentForms
	}

	if err := s.validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// validate rejects a configuration that would fail later, at the first order, in a place where the
// cause is far from the symptom.
func (s *SiteSettings) validate() error {
	if s.LanguageID <= 0 {
		return fmt.Errorf("site.language_id must be positive, got %d", s.LanguageID)
	}
	if s.LookbackDays <= 0 {
		return fmt.Errorf("site.lookback_days must be positive, got %d", s.LookbackDays)
	}
	if s.BatchLimit <= 0 {
		return fmt.Errorf("site.batch_limit must be positive, got %d", s.BatchLimit)
	}
	if s.PollInterval <= 0 {
		return fmt.Errorf("site.poll_interval must be positive")
	}
	if s.CustomerPollInterval <= 0 {
		return fmt.Errorf("site.customer_poll_interval must be positive")
	}
	if s.ChunkSize <= 0 {
		return fmt.Errorf("zoho.chunk_size must be positive, got %d", s.ChunkSize)
	}
	if s.ShippingItemUID == "" {
		return fmt.Errorf("site.shipping_item_uid must not be empty")
	}
	if len(s.Currencies) == 0 {
		return fmt.Errorf("site.currencies must not be empty")
	}
	if len(s.PollStatuses) == 0 {
		return fmt.Errorf("site.order_statuses.poll must not be empty")
	}
	if _, ok := s.orderStatus[s.StatusNew]; !ok {
		return fmt.Errorf("zoho.order_status_map has no entry for site.order_statuses.new (%d)", s.StatusNew)
	}
	// An alias that repeats a name of order_status_map is either redundant or contradicts it; the map
	// would win silently, so the alias's id would never be used.
	for name, id := range s.orderStatusAlias {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("zoho.order_status_aliases has an empty name")
		}
		if id <= 0 {
			return fmt.Errorf("zoho.order_status_aliases[%q] = %d, must be a positive order_status_id", name, id)
		}
		for mapped, mappedName := range s.orderStatus {
			if mappedName == name {
				return fmt.Errorf("zoho.order_status_aliases[%q] repeats zoho.order_status_map[%d]", name, mapped)
			}
		}
	}
	// Every code a shipping module can produce must land on a post type this Zoho org knows,
	// otherwise the Post_type field silently stays empty for those orders.
	for code, key := range s.shippingCodeMap {
		if _, ok := s.postTypes[key]; !ok {
			return fmt.Errorf("site.shipping_code_map[%q] = %q, which is not a key of zoho.post_types", code, key)
		}
	}
	// The keyword rules can produce any of the five keys regardless of the code map, so the
	// picklist must cover all of them.
	for _, key := range []string{
		PostKeyInPost, PostKeyInPostCourier, PostKeyInPostTerminal, PostKeyDHLCourier, PostKeyPickup,
		PostKeyNovaPoshtaBranch, PostKeyNovaPoshtaCourier, PostKeyNovaPoshtaEU, PostKeyUkrposhtaIntl,
	} {
		if _, ok := s.postTypes[key]; !ok {
			return fmt.Errorf("zoho.post_types is missing key %q", key)
		}
	}
	// The prefix is spliced into SQL as an identifier.
	if !isIdentifier(s.CashRegisterPrefix) {
		return fmt.Errorf("site.cash_register.prefix %q: only letters, digits and underscores", s.CashRegisterPrefix)
	}
	if or := s.OtherRecipient; or != nil {
		if or.NameField == "" {
			return fmt.Errorf("site.other_recipient.name_field must be set with flag_field")
		}
		if len(or.YesValues) == 0 {
			return fmt.Errorf("site.other_recipient.yes_values must not be empty")
		}
		for _, col := range []string{or.FlagField, or.NameField, or.PhoneField} {
			if !isIdentifier(col) {
				return fmt.Errorf("site.other_recipient: column %q: only letters, digits and underscores", col)
			}
		}
	}
	if s.Payments {
		switch s.PaymentSource {
		case PaymentSourceWfsync, PaymentSourceTranzzo:
		default:
			return fmt.Errorf("site.payments.source %q: must be %q or %q",
				s.PaymentSource, PaymentSourceWfsync, PaymentSourceTranzzo)
		}
		for _, key := range entity.PaymentStatusKeys() {
			if _, ok := s.paymentStatus[key]; !ok {
				return fmt.Errorf("zoho.payment_statuses is missing key %q", key)
			}
		}
	}
	return nil
}

// WfsyncPayments reports whether this shop's payment facts live in the wf_payment_* columns on
// oc_order. It is the guard for everything that touches those columns — creating them, selecting
// them, and the pollers that read them — so a shop on another source never refers to a column its
// database does not have.
func (s *SiteSettings) WfsyncPayments() bool {
	return s.Payments && s.PaymentSource == PaymentSourceWfsync
}

// TranzzoPayments reports whether this shop's payment facts come from Tranzzo, recorded by
// OpenCart in the shop's own database.
func (s *SiteSettings) TranzzoPayments() bool {
	return s.Payments && s.PaymentSource == PaymentSourceTranzzo
}

// IsB2B reports whether an OpenCart customer group is a B2B group on this shop. Always false when
// the B2B feature is off, so no order is diverted from the Sales_Orders sync.
func (s *SiteSettings) IsB2B(groupId int64) bool {
	if !s.B2B {
		return false
	}
	return s.b2bGroupIDs[groupId]
}

// CustomerCategory maps an OpenCart customer_group_id to the Zoho customer_category value.
// Returns an empty string for an unmapped group, so omitempty drops the field.
func (s *SiteSettings) CustomerCategory(groupId int64) string {
	return s.customerCats[groupId]
}

// TotalCode returns this shop's oc_order_total.code for a logical total (TotalKey* constants).
func (s *SiteSettings) TotalCode(key string) string {
	if code, ok := s.totalCodes[key]; ok {
		return code
	}
	return key
}

// AllowedCurrency reports whether an order's currency is one this shop sells in. Replaces the
// compile-time `oneof=PLN EUR` validation tag, which could not vary per site.
func (s *SiteSettings) AllowedCurrency(code string) bool {
	for _, c := range s.Currencies {
		if c == code {
			return true
		}
	}
	return false
}

// NewOrderStatusName is the Zoho Status stamped on a Sales Order the sync creates or overwrites.
//
// It is deliberately NOT derived from the order's OpenCart status. The two directions are not
// symmetric: OpenCart drives the order forward through statuses the sync does not represent (the
// payment-link states, and anything a manager sets), whereas the Sales Order the sync writes is
// the order as placed. Zoho then owns the record's status from there — which is what the reverse
// path (OrderStatusIdByName) brings back. Deriving it from the OpenCart status would let a
// re-push overwrite a status a Zoho user had moved on.
//
// validate() guarantees order_status_map has an entry for order_statuses.new, so this is never "".
func (s *SiteSettings) NewOrderStatusName() string {
	return s.orderStatus[s.StatusNew]
}

// OrderStatusName maps an OpenCart order_status_id to the Zoho Sales Order Status picklist value,
// falling back to the new-order status for an unmapped id. Used for the B2B pipeline and for
// logging; the Sales Order sync uses NewOrderStatusName.
func (s *SiteSettings) OrderStatusName(statusId int) string {
	if name, ok := s.orderStatus[statusId]; ok {
		return name
	}
	return s.orderStatus[s.StatusNew]
}

// OrderStatusB2BName is OrderStatusName for the B2B Deals pipeline. Unmapped statuses fall back
// the same way; an empty result means the site defines no B2B status map at all.
func (s *SiteSettings) OrderStatusB2BName(statusId int) string {
	if name, ok := s.orderStatusB2B[statusId]; ok {
		return name
	}
	return s.orderStatusB2B[s.StatusNew]
}

// OrderStatusIdByName is the reverse of OrderStatusName, used to translate a status arriving on a
// Zoho webhook back into an OpenCart order_status_id. Names not in the map fall back to
// zoho.order_status_aliases. Returns -1 when the name is unknown.
// Iteration order over the map is random, so ties are broken by taking the lowest id — a
// deterministic answer beats an arbitrary one when a shop maps two ids to one picklist value.
func (s *SiteSettings) OrderStatusIdByName(statusName string) int {
	found := -1
	for id, name := range s.orderStatus {
		if name == statusName && (found == -1 || id < found) {
			found = id
		}
	}
	if found == -1 {
		if id, ok := s.orderStatusAlias[statusName]; ok {
			found = id
		}
	}
	return found
}

// PaymentStatus maps the payment status string found in oc_order.wf_payment_status to this Zoho
// org's Payments status picklist value, in two hops: the writer's vocabulary to a logical state,
// then that state to the picklist.
//
// Which vocabulary applies is decided by site.payments.source, not by the value: the two writers
// share the column, and a value one of them does not know would otherwise fall through to
// PaymentKeyError and be written to Zoho as the error picklist value — a real payment showing up
// as a failed one.
func (s *SiteSettings) PaymentStatus(status string) string {
	if s.PaymentSource == PaymentSourceTranzzo {
		return s.paymentStatus[entity.TranzzoPaymentStatusKey(status)]
	}
	return s.paymentStatus[entity.PaymentStatusKey(status)]
}

// PaymentStatusKeyByName is the reverse of PaymentStatus: a Zoho Payments picklist value back to
// the logical state it stands for. Used when Zoho drives the payment and its status has to be
// written back into the shop.
//
// Returns "" for a value this shop's picklist does not list, which callers must not treat as any
// particular state — a manager adding a picklist value nobody mapped should leave the shop's
// column untouched rather than have it reset to something plausible.
func (s *SiteSettings) PaymentStatusKeyByName(picklistValue string) string {
	for key, name := range s.paymentStatus {
		if name == picklistValue {
			return key
		}
	}
	return ""
}

// PostType maps an OpenCart shipping method to this Zoho org's Post_type picklist value.
//
// The method name is matched first: shipping_method is stored in the customer's language
// (Ukrainian, Polish or English), so matching is done on lowercased keywords across all three.
// shipping_code is only a fallback, because production data holds rows where the code and the
// name disagree (e.g. a "DHL Kurier" order carrying the InPost courier code).
//
// Returns an empty string when nothing matches, so omitempty drops the field and the record stays
// at -None- for a manager to fill in.
func (s *SiteSettings) PostType(shippingCode, shippingMethod string) string {
	if key := s.PostKey(shippingCode, shippingMethod); key != "" {
		return s.postTypes[key]
	}
	return ""
}

// PostKey resolves the logical post-type key PostType looks up, by the same rules.
func (s *SiteSettings) PostKey(shippingCode, shippingMethod string) string {
	if key := postKeyFromMethod(shippingMethod); key != "" {
		return key
	}
	return s.shippingCodeMap[shippingCode]
}

// IsNovaPoshtaBranch reports whether the order ships to a Nova Poshta branch or parcel terminal,
// the deliveries whose shipping address is the branch itself. A courier or Europe delivery is
// addressed to a street, so it is not one of them.
func (s *SiteSettings) IsNovaPoshtaBranch(shippingCode, shippingMethod string) bool {
	switch s.PostKey(shippingCode, shippingMethod) {
	case PostKeyNovaPoshtaBranch, PostKeyNovaPoshtaTerminal:
		return true
	}
	return false
}

// postKeyFromMethod derives a logical post-type key from a shipping method name in any of the
// three languages OpenCart stores it in. Returns "" when the name says nothing recognisable.
func postKeyFromMethod(shippingMethod string) string {
	m := strings.ToLower(shippingMethod)
	switch {
	case strings.Contains(m, "inpost"):
		// Paczkomat (pl) / поштомат (ua) / parcel machine (en)
		if strings.Contains(m, "paczkomat") || strings.Contains(m, "поштомат") || strings.Contains(m, "parcel machine") {
			return PostKeyInPostTerminal
		}
		if isCourier(m) {
			return PostKeyInPostCourier
		}
		return PostKeyInPost
	case strings.Contains(m, "dhl"):
		return PostKeyDHLCourier
	case strings.Contains(m, "нова пошта") || strings.Contains(m, "novaposhta") ||
		strings.Contains(m, "nova poshta"):
		// The shop names the carrier and nothing else, so the branch is the reading that fits
		// every order it has placed so far. A courier delivery is only recognisable if the name
		// ever says so.
		if isCourier(m) {
			return PostKeyNovaPoshtaCourier
		}
		return PostKeyNovaPoshtaBranch
	case strings.Contains(m, "укрпошта") || strings.Contains(m, "ukrposhta"):
		// The picklist has one Укрпошта value and it is the international one.
		return PostKeyUkrposhtaIntl
	case strings.Contains(m, "pickup") || strings.Contains(m, "odbiór") || strings.Contains(m, "самовивіз"):
		return PostKeyPickup
	}
	return ""
}

// isCourier reports whether a lowercased shipping method name says "courier" in any of the three
// languages OpenCart stores it in.
func isCourier(m string) bool {
	return strings.Contains(m, "kurier") || strings.Contains(m, "кур'єр") || strings.Contains(m, "courier")
}

// LogValue renders the resolved settings for the startup log, so a deployment can be checked
// against what the process actually decided rather than against what the file appears to say.
func (s *SiteSettings) LogValue() string {
	sorted := append([]int(nil), s.PollStatuses...)
	sort.Ints(sorted)
	statuses := make([]string, 0, len(sorted))
	for _, st := range sorted {
		statuses = append(statuses, fmt.Sprintf("%d", st))
	}
	return fmt.Sprintf(
		"name=%s tz=%s lang=%d lookback=%dd limit=%d poll=%s statuses=[%s] currencies=[%s] "+
			"payments=%t payment_source=%s customers=%t b2b=%t cash_register=%t payment_forms=%d location=%s source=%s",
		s.Name, s.Location, s.LanguageID, s.LookbackDays, s.BatchLimit, s.PollInterval,
		strings.Join(statuses, ","), strings.Join(s.Currencies, ","),
		s.Payments, s.PaymentSource, s.CustomerSync, s.B2B, s.CashRegister, len(s.paymentForms),
		s.ZohoLocation, s.ZohoOrderSource,
	)
}

// PaymentForm maps an oc_order.payment_code to the Sales Order «Форма оплати» picklist value. ok is
// false for a code zoho.payment_forms does not list, and the field is then left out.
func (s *SiteSettings) PaymentForm(paymentCode string) (form string, ok bool) {
	form, ok = s.paymentForms[paymentCode]
	return form, ok
}

// PaymentFormsConfigured reports whether zoho.payment_forms lists anything at all, so a shop that
// never set it does not warn about every order.
func (s *SiteSettings) PaymentFormsConfigured() bool {
	return len(s.paymentForms) > 0
}

// OtherRecipientFields locates the checkout's «Отримувач — інша особа» block in
// oc_order_simple_fields. PhoneField may be empty: the shop then asks for the name only.
type OtherRecipientFields struct {
	FlagField  string
	NameField  string
	PhoneField string
	YesValues  []string
	// Note heads the Sales Order Description, so a manager sees the recipient is someone else.
	Note string
}

// IsYes reports whether a flag column value means the recipient is another person.
func (f *OtherRecipientFields) IsYes(value string) bool {
	value = strings.TrimSpace(value)
	for _, y := range f.YesValues {
		if strings.EqualFold(value, y) {
			return true
		}
	}
	return false
}

// isIdentifier reports whether s is safe to splice into SQL as an identifier. Empty is allowed.
func isIdentifier(s string) bool {
	for _, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
