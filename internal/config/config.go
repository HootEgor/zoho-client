package config

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ilyakaznacheev/cleanenv"
)

type Config struct {
	Env string `yaml:"env" env-default:"local" env-required:"true"`
	// DryRun stops the service writing anything to Zoho or to OpenCart. Orders are still polled,
	// validated and built, and inbound webhooks are still received, validated and diffed, so both
	// sides can be exercised against a live shop without changing a record. Missing product Zoho
	// ids are the one exception: they are still resolved and stored. Nothing is marked synced, so
	// once it is switched off the queued orders sync normally.
	DryRun bool `yaml:"dry_run" env-default:"false"`
	SQL    struct {
		Enabled  bool   `yaml:"enabled" env-default:"false"`
		Driver   string `yaml:"driver" env-default:"mysql"`
		HostName string `yaml:"hostname" env-default:"localhost"`
		UserName string `yaml:"username" env-default:"root"`
		Password string `yaml:"password" env-default:""`
		Database string `yaml:"database" env-default:""`
		Port     string `yaml:"port" env-default:"8080"`
		Prefix   string `yaml:"prefix" env-default:""`
	} `yaml:"sql"`
	Mongo struct {
		Enabled     bool   `yaml:"enabled" env-default:"false"`
		Host        string `yaml:"host" env-default:"127.0.0.1"`
		Port        string `yaml:"port" env-default:"27017"`
		User        string `yaml:"user" env-default:"admin"`
		Password    string `yaml:"password" env-default:"pass"`
		Database    string `yaml:"database" env-default:""`
		ExpiredDays int    `yaml:"expired_days" env-default:"7"`
	} `yaml:"mongo"`
	Telegram struct {
		Enabled     bool   `yaml:"enabled" env-default:"false"`
		ApiKey      string `yaml:"api_key" env-default:""`
		AdminId     string `yaml:"admin_id" env-default:""`
		BotName     string `yaml:"bot_name" env-default:"ZohoBot"`
		MinLogLevel string `yaml:"min_log_level" env-default:"debug"`
	} `yaml:"telegram"`
	// Site describes everything that differs between the OpenCart shops this binary can serve.
	// One process serves one site; a second shop runs a second process with its own config file.
	// Every field is optional — an omitted key falls back to the value the first shop used when
	// these were Go constants, so an existing config file keeps working unchanged.
	// Resolved and validated by SiteSettings().
	Site struct {
		Name string `yaml:"name" env-default:""`
		// LogFile names this instance's log file inside the -log directory. Read directly rather
		// than through SiteSettings, because the logger is built before the settings are resolved.
		LogFile  string `yaml:"log_file" env-default:""`
		TimeZone string `yaml:"timezone" env-default:""`
		// LanguageID selects the oc_product_description / oc_order_product language rows.
		LanguageID int `yaml:"language_id" env-default:"0"`
		// LookbackDays bounds how far back the order poller looks at date_modified.
		LookbackDays int `yaml:"lookback_days" env-default:"0"`
		// BatchLimit caps how many orders one poll of a single status returns.
		BatchLimit int `yaml:"batch_limit" env-default:"0"`
		// PollInterval / CustomerPollInterval are in seconds.
		PollInterval         int `yaml:"poll_interval" env-default:"0"`
		CustomerPollInterval int `yaml:"customer_poll_interval" env-default:"0"`
		// NipCustomFieldID is the oc_custom_field id holding the buyer's tax number.
		NipCustomFieldID string `yaml:"nip_custom_field_id" env-default:""`
		// PostTerminalField is the oc_order_simple_fields column holding the parcel-locker code.
		PostTerminalField string `yaml:"post_terminal_field" env-default:""`
		// OtherRecipient names the oc_order_simple_fields columns of the checkout's «Отримувач —
		// інша особа» block. FlagField empty switches the block off.
		OtherRecipient struct {
			FlagField  string `yaml:"flag_field" env-default:""`
			NameField  string `yaml:"name_field" env-default:""`
			PhoneField string `yaml:"phone_field" env-default:""`
			// YesValues are the flag column's values meaning "another person" (one per language).
			YesValues []string `yaml:"yes_values"`
			// Note heads the Sales Order Description of such an order.
			Note string `yaml:"note" env-default:""`
		} `yaml:"other_recipient"`
		// ShippingItemUID is the oc_product.product_uid of the pseudo-product carriage is billed as.
		ShippingItemUID string   `yaml:"shipping_item_uid" env-default:""`
		Currencies      []string `yaml:"currencies"`
		OrderStatuses   struct {
			// Poll lists the oc_order.order_status_id values that trigger a Zoho sync.
			Poll     []int `yaml:"poll"`
			New      int   `yaml:"new" env-default:"0"`
			Canceled int   `yaml:"canceled" env-default:"0"`
		} `yaml:"order_statuses"`
		B2BGroupIDs []int64 `yaml:"b2b_group_ids"`
		// CustomerCategories maps oc_customer.customer_group_id to the Zoho customer_category value.
		CustomerCategories map[int64]string `yaml:"customer_categories"`
		// TotalCodes maps a logical total to its oc_order_total.code on this shop.
		TotalCodes map[string]string `yaml:"total_codes"`
		Features   struct {
			// Payments covers the payment sync into the Zoho Payments module. Where the payment
			// facts are read from is a separate choice — see Site.Payments.Source.
			Payments *bool `yaml:"payments"`
			// CustomerSync covers the oc_customer -> Zoho Contacts upsert loop.
			CustomerSync *bool `yaml:"customer_sync"`
			// B2B covers customer_group_id routing and the Zoho Deals/Goods modules.
			B2B *bool `yaml:"b2b"`
			// CashRegister sends the Tranzzo checkout id of the register the ruleta service
			// assigned to an order (oc_order.register_id) to Zoho as posId, with its FOP.
			CashRegister *bool `yaml:"cash_register"`
		} `yaml:"features"`
		// CashRegister locates the ruleta service's tables in the shop database.
		CashRegister struct {
			// Prefix of ruleta's own tables (cr_register, cr_history); ruleta's mysql.cr_prefix.
			Prefix string `yaml:"prefix" env-default:""`
			// URL is ruleta's API root (…/v1 is appended by the client). Empty leaves registers to
			// be assigned only by the shop's payment module.
			URL string `yaml:"url" env-default:""`
			// Token is a ruleta token with the sync role (scope order:assign); it sees no secrets.
			Token string `yaml:"token" env-default:""`
		} `yaml:"cash_register"`
		// Payments configures where the payment facts this shop syncs to Zoho come from. It is
		// read only when Features.Payments is on; the feature flag decides *whether* payments
		// are synced, this decides *from where*.
		Payments struct {
			// Source is "wfsync" (the wf_payment_* columns on oc_order, written by the wfsync
			// service) or "tranzzo" (a table of the shop's own database, for a shop whose
			// payments are processed inside OpenCart by Tranzzo). Empty means "wfsync", so an
			// existing config file keeps its behaviour.
			Source string `yaml:"source" env-default:""`
		} `yaml:"payments"`
		// ShippingCodeMap maps an OpenCart shipping module code to a logical post-type key,
		// which Zoho.PostTypes then resolves to a picklist value.
		ShippingCodeMap map[string]string `yaml:"shipping_code_map"`
	} `yaml:"site"`
	Zoho struct {
		ClientId     string `yaml:"client_id" env-default:""`
		ClientSecret string `yaml:"client_secret" env-default:""`
		RefreshToken string `yaml:"refresh_token" env-default:""`
		RefreshUrl   string `yaml:"refresh_url" env-default:""`
		CrmUrl       string `yaml:"crm_url" env-default:""`
		Scope        string `yaml:"scope" env-default:""`
		ApiVersion   string `yaml:"api_version" env-default:""`
		// Picklist values and literals written onto Zoho records. Same Zoho org for every site,
		// so field API names are fixed in entity/ — only these values vary.
		Location    string `yaml:"location" env-default:""`
		OrderSource string `yaml:"order_source" env-default:""`
		Terms       string `yaml:"terms" env-default:""`
		// ChunkSize caps how many subform rows go into one Sales Order API call.
		ChunkSize   int    `yaml:"chunk_size" env-default:"0"`
		B2BPipeline string `yaml:"b2b_pipeline" env-default:""`
		// OrderStatusMap maps an OpenCart order_status_id to the Zoho Sales Order Status picklist.
		// Also used in reverse to translate an inbound webhook status back to an OpenCart id.
		OrderStatusMap    map[int]string `yaml:"order_status_map"`
		OrderStatusB2BMap map[int]string `yaml:"order_status_b2b_map"`
		// OrderStatusAliases are extra Zoho Status names resolved to an OpenCart order_status_id on
		// inbound webhooks only, for when Zoho has more statuses than the shop and several of them
		// have to land on one id (order_status_map holds one name per id).
		OrderStatusAliases map[string]int `yaml:"order_status_aliases"`
		// PostTypes maps a logical post-type key to the Zoho Post_type picklist value.
		PostTypes map[string]string `yaml:"post_types"`
		// PaymentStatuses maps a logical payment state to the Zoho Payments status picklist.
		PaymentStatuses map[string]string `yaml:"payment_statuses"`
		// PaymentForms maps oc_order.payment_code to the Sales Order «Форма оплати» picklist.
		PaymentForms map[string]string `yaml:"payment_forms"`
	} `yaml:"zoho"`
	ProdRepo struct {
		Login    string `yaml:"login" env-default:""`
		Password string `yaml:"password" env-default:""`
		ProdUrl  string `yaml:"prod_url" env-default:""`
		// SiteCode scopes product lookups to this shop, sent as ?site=<code>. The repository holds
		// one Zoho product id per site, so without it the default site's ids come back. It is an
		// opaque code, not a number: keep it quoted in YAML so leading zeros read as intentional.
		SiteCode string `yaml:"site_code" env-default:""`
		// FillInterval is how often products with a uid but no Zoho id are looked up again; the
		// first pass runs at startup. 0 disables the fill.
		FillInterval time.Duration `yaml:"fill_interval" env-default:"6h"`
		// FillRate caps the fill's requests to the repository, per second.
		FillRate float64 `yaml:"fill_rate" env-default:"5"`
	} `yaml:"prod_repo"`
	Listen struct {
		BindIP string `yaml:"bind_ip" env-default:"127.0.0.1"`
		Port   string `yaml:"port" env:"PORT" env-default:"8080"`
		ApiKey string `yaml:"key" env-default:""`
		// BasePath is the single path namespace every endpoint lives under, health check
		// included. Two instances published on one domain need different values here so a
		// reverse proxy can tell them apart by path alone.
		BasePath string `yaml:"base_path" env:"BASE_PATH" env-default:"zoho"`
	} `yaml:"listen"`
	// Notify is the shop's api/notify endpoint (com-opencart PR #107): it changes an order's status
	// and sends the customer letter 2–5 in one request. Off, every status is written straight to
	// MySQL as before and no letter goes out.
	Notify struct {
		Enabled bool   `yaml:"enabled" env-default:"false"`
		URL     string `yaml:"url" env-default:""`
		// APIKey: NOTIFY_API_KEY in the environment overrides the file's value.
		APIKey string `yaml:"key" env:"NOTIFY_API_KEY" env-default:""`
		// Since (YYYY-MM-DD, site timezone): orders placed earlier get no letter.
		Since string `yaml:"since" env-default:""`
		// AcceptedStatus is the oc_order_status entry that sends letter 2 «Прийнято до виконання».
		AcceptedStatus int `yaml:"accepted_status" env-default:"5"`
		// MaxAttempts bounds the retries of one call before it is given up and logged as an error.
		MaxAttempts int `yaml:"max_attempts" env-default:"30"`
		// Timeout of one call, in seconds; the shop sends the mail (with a PDF) inside it.
		Timeout int `yaml:"timeout" env-default:"30"`
		// ExpiredUnpaid is the 7-day timer of letter 5 (Ta8e7a818). Resolved by ExpiredUnpaidSettings().
		ExpiredUnpaid struct {
			// Mode: off | dry-run (log the candidates, queue nothing) | on.
			Mode string `yaml:"mode" env-default:"off"`
			// PaymentCodes are the oc_order.payment_code values of a bank transfer.
			PaymentCodes []string `yaml:"payment_codes"`
			// Days after oc_order.proforma_mail_sent_at.
			Days int `yaml:"days" env-default:"7"`
			// AwaitingStatuses: an order is unpaid only while it sits in one of them.
			AwaitingStatuses []int `yaml:"awaiting_statuses"`
			// PaidStatuses: an order that has ever been in one of them (oc_order_history) is paid,
			// whatever its status now. Empty turns the history check off.
			PaidStatuses []int `yaml:"paid_statuses"`
			// Interval of the tick, in seconds.
			Interval int `yaml:"interval" env-default:"3600"`
		} `yaml:"expired_unpaid"`
	} `yaml:"notify"`
	// Certificates syncs the professional certificates customers upload on the shop
	// (oc_customer_certificate) to their Zoho contact, and a manager's verdict back. Off by default.
	// Resolved and validated by CertificateSettings().
	Certificates struct {
		Enabled bool `yaml:"enabled" env-default:"false"`
		// FilesDir is the shop's DIR_UPLOAD + "certificates": a file lives at
		// <files_dir>/<customer_id>/<token>.
		FilesDir string `yaml:"files_dir" env-default:""`
		// PollInterval is in seconds.
		PollInterval int `yaml:"poll_interval" env-default:"120"`
		BatchLimit   int `yaml:"batch_limit" env-default:"50"`
		// SiteURL is the shop's index.php?route=api/notify/certificate; the key is notify.key (the
		// same API user, zohoclient).
		SiteURL string `yaml:"site_url" env-default:""`
		// Fields are API names of the Zoho Contacts fields written; an empty name is not written.
		// Status is required.
		Fields struct {
			SiteCustomerID string `yaml:"site_customer_id" env-default:""`
			Status         string `yaml:"status" env-default:""`
			Reason         string `yaml:"reason" env-default:""`
			Date           string `yaml:"date" env-default:""`
			CertificateID  string `yaml:"certificate_id" env-default:""`
		} `yaml:"fields"`
		// Statuses are the Zoho picklist values of the status field, per site status.
		Statuses struct {
			Pending  string `yaml:"pending" env-default:"Очікує перевірки"`
			Approved string `yaml:"approved" env-default:"Підтверджений"`
			Rejected string `yaml:"rejected" env-default:"Відхилений / Потрібне уточнення"`
		} `yaml:"statuses"`
	} `yaml:"certificates"`
	SmartSender struct {
		Enabled      bool   `yaml:"enabled" env-default:"false"`
		ApiKey       string `yaml:"api_key" env-default:""`
		BaseURL      string `yaml:"base_url" env-default:"https://api.smartsender.com/v1"`
		ZohoApiKey   string `yaml:"zoho_api_key" env-default:""`
		ZohoMsgURL   string `yaml:"zoho_msg_url" env-default:""`
		PollInterval int    `yaml:"poll_interval" env-default:"60"`
	} `yaml:"smartsender"`
}

var instance *Config
var once sync.Once

func MustLoad(path string) *Config {
	var err error
	once.Do(func() {
		instance = &Config{}
		if err = cleanenv.ReadConfig(path, instance); err != nil {
			desc, _ := cleanenv.GetDescription(instance, nil)
			err = fmt.Errorf("%s; %s", err, desc)
			instance = nil
			log.Fatal(err)
		}
	})
	return instance
}
