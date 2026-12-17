package core

import (
	"fmt"
	"log/slog"
	"sync"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/database/sql"
	"zohoclient/internal/lib/sl"
)

type Repository interface {
	GetNewOrders() ([]*entity.CheckoutParams, error)
	OrderSearchId(orderId int64) (string, *entity.CheckoutParams, error)
	OrderSearchByZohoId(zohoId string) (int64, *entity.CheckoutParams, error)
	OrdersSyncedBetween(from, to time.Time) ([]sql.SyncedOrder, error)
	ChangeOrderStatus(orderId, orderStatusId int64, comment string) error
	ChangeOrderZohoId(orderId int64, zohoId string) error
	CountUnsyncedOrders() (int64, error)
	MarkUnsyncedOrders(zohoId string) (int64, error)
	OrderTotal(orderId int64, code string) (string, float64, error)

	// UpdateOrderWithTransaction Transaction-based order update
	UpdateOrderWithTransaction(data sql.OrderUpdateTransaction) error
	// EnqueueTranzzoOrderEvent queues one zoho_order task for the UA shop's OpenCart module.
	// Only ever called on a shop with site.payments.source = tranzzo.
	EnqueueTranzzoOrderEvent(orderId int64, event entity.TranzzoOrderEvent) error
	// SetOrderPaymentState writes the wf_payment_* columns. Only ever called on a tranzzo shop
	// after a takeover, where the shop's module has stopped writing them.
	SetOrderPaymentState(orderId int64, status, paymentId string, amountMinor int64) error

	GetOrderProductsSummary(orderId int64) ([]sql.OrderProductSummary, error)

	UpdateProductZohoId(productUID string, zohoId string) error
	GetProductZohoIdByUid(productUID string) (string, error)
	GetProductByUid(productUID string) (name string, zohoId string, err error)
	ProductsWithoutZohoID() ([]sql.ProductWithoutZohoID, error)

	GetOrderZohoModifiedTime(orderId int64) (time.Time, error)
	SetOrderZohoModifiedTime(orderId int64, t time.Time) error

	UpdateOrderZohoPaymentId(orderId int64, zohoPaymentId string) error
	UpdateOrderZohoPayment(orderId int64, zohoPaymentId, syncedStatus string) error
	SetOrderZohoPaymentStatus(orderId int64, syncedStatus string) error
	GetOrderZohoPaymentId(orderId int64) (string, error)
	GetOrdersPendingPayment() ([]*entity.CheckoutParams, error)
	GetOrdersPendingPaymentUpdate() ([]*entity.CheckoutParams, error)
	GetOrderZohoId(orderId int64) (string, error)

	// Cash register (site.features.cash_register only).
	GetOrdersPendingPos() ([]sql.PendingPosOrder, error)
	GetOrdersPendingRegister() ([]sql.PendingPosOrder, error)
	SetOrderZohoPosId(orderId int64, posId string) error

	// Ping reports whether the OpenCart database is reachable, for the status report.
	Ping() error
	PoolStats() string

	GetNewCustomers() ([]*sql.CustomerRow, error)
	ChangeCustomerZohoId(customerId int64, zohoId string) error
	CountCustomers() (total int64, synced int64, err error)
}

type ProductRepository interface {
	GetProductZohoID(productUID string) (string, error)
}

type Zoho interface {
	RefreshToken() error
	CreateContact(contactData *entity.ClientDetails) (string, error)
	UpsertContact(contactData *entity.ClientDetails) (string, error)
	CreateOrder(orderData entity.ZohoOrder) (id string, modifiedTime string, err error)
	CreateB2BOrder(orderData entity.ZohoOrderB2B) (string, error)
	AddItemsToOrderB2B(orderID string, items []*entity.Good) (string, error)
	// UpdateOrder overwrites a Sales Order. staleRowIDs are the subform rows it already holds; they
	// are deleted in the same request, since rows sent without an id are appended, not replaced.
	UpdateOrder(orderData entity.ZohoOrder, id string, staleRowIDs []string) (modifiedTime string, err error)
	GetOrder(orderID string) (*entity.ZohoOrderRecord, error)
	UpdateOrderItemRows(orderID string, rows []entity.OrderedItemPatch) (modifiedTime string, err error)
	CreatePayment(payment entity.ZohoPayment) (string, error)
	UpdatePaymentStatus(id, status string) error
	// GetOrderPayments lists the Payments records of a Sales Order, oldest first.
	GetOrderPayments(orderID string) ([]entity.ApiPayment, error)
	FindFOPByCheckoutID(checkoutID string) (string, error)
	UpdateOrderPos(orderID string, pos entity.ZohoOrderPos) (modifiedTime string, err error)

	// TokenStatus reports the cached OAuth token's expiry without forcing a refresh, so a status
	// report never spends a Zoho API call.
	TokenStatus() (expiry time.Time, valid bool)
}

// RegisterAssigner pins a ruleta cash register to an order (contract v2, sync role).
type RegisterAssigner interface {
	AssignRegister(orderID int64) (*entity.RegisterAssignment, error)
}

type MessageService interface {
	SendEventMessage(msg *entity.EventMessage) error
}

type MongoRepository interface {
	// Ping reports whether MongoDB is reachable, for the status report.
	Ping() error

	SaveOrderVersion(orderID int64, payload string) error
	SavePaymentUpdate(orderID int64, payload string) error
	DeleteExpired() (int64, error)
	GetSSLastProcessedTime(chatID string) (time.Time, error)
	SetSSLastProcessedTime(chatID string, t time.Time) error
	GetAllSSLastProcessedTimes() (map[string]time.Time, error)
}

type SmartSenderService interface {
	GetAllChats() ([]entity.SSChat, error)
	GetMessagesAfterTime(chatID string, afterTime time.Time) ([]entity.SSMessage, error)
}

type ZohoFunctionsService interface {
	SendMessages(contactID string, messages []entity.ZohoMessageItem) error
}

type Core struct {
	repo               Repository
	prodRepo           ProductRepository
	mongoRepo          MongoRepository
	zoho               Zoho
	ms                 MessageService
	site               *config.SiteSettings
	env                string
	startedAt          time.Time
	dryRun             bool
	shippingItemZohoId string
	authKey            string
	keys               map[string]string
	keysMu             sync.RWMutex
	log                *slog.Logger
	stopCh             chan struct{}

	// Product Zoho id fill (prod_repo.fill_*). fillSem lets one pass run at a time; fillMisses,
	// touched only by the pass holding it, records when a uid was last not in the repository.
	fillInterval time.Duration
	fillRate     float64
	fillSem      chan struct{}
	fillMisses   map[string]time.Time

	// fops caches FOPs record ids by Tranzzo checkout id; only hits are cached.
	fops   map[string]string
	fopsMu sync.Mutex

	// registers pins a ruleta register to an order before it goes to Zoho; nil leaves that to the
	// shop's payment module. assignFailed holds the last failure per order, so a repeat of the same
	// failure on every pass is not reported again.
	registers      RegisterAssigner
	assignFailed   map[int64]string
	assignFailedMu sync.Mutex

	// notifier sends status changes that carry a customer letter through the shop's api/notify;
	// nil keeps every status a direct MySQL write. notifyKick wakes the queue worker.
	notifier       SiteNotifier
	notifyQueue    NotifyQueue
	notifySettings NotifySettings
	notifyKick     chan struct{}

	// paymentRechecks carries orders whose Payments list is to be read back from Zoho; see
	// payment-recheck.go.
	paymentRechecks chan paymentRecheck

	// Certificate sync (certificates.enabled): shop certificates to Zoho contacts, and the
	// manager's verdict back through the notify queue.
	certRepo     CertificateRepository
	certZoho     CertificateZoho
	certQueue    CertificateQueue
	certNotifier SiteNotifier
	certs        *config.CertificateSettings
	readFile     func(name string) ([]byte, error)

	// Letter 5 timer (notify.expired_unpaid). expirySeen is touched only by its own goroutine.
	expiryRepo ExpiryRepository
	expiry     *config.ExpiredUnpaidSettings
	expirySeen map[int64]bool

	// orderSync records what the last completed pass of the poller did. Written by the poll
	// goroutine, read by the status report from an HTTP or Telegram goroutine.
	orderSync   orderSyncStats
	orderSyncMu sync.RWMutex

	// SmartSender integration
	smartSender       SmartSenderService
	zohoFunctions     ZohoFunctionsService
	ssLastProcessed   map[string]time.Time
	ssLastProcessedMu sync.RWMutex
	ssPollInterval    time.Duration
	// When SmartSender API signals rate limiting, pause processing until this time
	ssRateLimitUntil time.Time
	ssRateLimitMu    sync.RWMutex
	// If processing was interrupted by rate limit, resume from this chat ID on next run
	ssResumeFromChatID string
	ssResumeMu         sync.RWMutex
}

func New(log *slog.Logger, conf config.Config, site *config.SiteSettings) *Core {
	return &Core{
		log:             log.With(sl.Module("core")),
		site:            site,
		env:             conf.Env,
		startedAt:       time.Now(),
		dryRun:          conf.DryRun,
		authKey:         conf.Listen.ApiKey,
		keys:            make(map[string]string),
		stopCh:          make(chan struct{}),
		ssLastProcessed: make(map[string]time.Time),
		fillInterval:    conf.ProdRepo.FillInterval,
		fillRate:        conf.ProdRepo.FillRate,
		fillSem:         make(chan struct{}, 1),
		fillMisses:      make(map[string]time.Time),
		paymentRechecks: make(chan paymentRecheck, paymentRecheckBacklog),
	}
}

func (c *Core) Stop() {
	close(c.stopCh)
}

func (c *Core) SetRepository(repo Repository) {
	c.repo = repo

	// Load shipping item zoho_id from database
	zohoId, err := repo.GetProductZohoIdByUid(c.site.ShippingItemUID)
	if err != nil {
		c.log.Warn("failed to load shipping item zoho_id", sl.Err(err))
	} else if zohoId != "" {
		c.shippingItemZohoId = zohoId
		c.log.Debug("shipping item zoho_id loaded", slog.String("zoho_id", zohoId))
	}
}

func (c *Core) SetProductRepository(prodRepo ProductRepository) {
	c.prodRepo = prodRepo
}

func (c *Core) SetMongoRepository(mongoRepo MongoRepository) {
	c.mongoRepo = mongoRepo
}

func (c *Core) SetZoho(zoho Zoho) {
	c.zoho = zoho
}

// SetRegisterAssigner enables pinning a ruleta register to each order before it reaches Zoho.
func (c *Core) SetRegisterAssigner(ra RegisterAssigner) {
	c.registers = ra
}

func (c *Core) SetMessageService(ms MessageService) {
	c.ms = ms
}

func (c *Core) SetSmartSenderService(ss SmartSenderService) {
	c.smartSender = ss
}

func (c *Core) SetZohoFunctionsService(zf ZohoFunctionsService) {
	c.zohoFunctions = zf
}

func (c *Core) SetSmartSenderPollInterval(interval time.Duration) {
	c.ssPollInterval = interval
}

func (c *Core) SetAuthKey(key string) {
	c.authKey = key
}

func (c *Core) SendEvent(message *entity.EventMessage) (interface{}, error) {
	if c.ms == nil {
		return nil, fmt.Errorf("not set MessageService")
	}
	return nil, c.ms.SendEventMessage(message)
}

// GetStatusIdByName performs reverse lookup of an OpenCart status ID by the Zoho status name an
// inbound webhook carries. Returns -1 if the name is not in this site's status map.
func (c *Core) GetStatusIdByName(statusName string) int {
	return c.site.OrderStatusIdByName(statusName)
}

func (c *Core) Start() {
	if c.dryRun {
		c.log.Warn("DRY RUN: no records will be created or updated in Zoho, no inbound webhook " +
			"will be applied to OpenCart, and no order will be marked synced; product Zoho ids " +
			"are still resolved and stored")
	}

	if c.zoho == nil {
		c.log.Error("zoho service not set")
		return
	}

	if c.repo == nil {
		c.log.Error("repository service not set")
		return
	}

	if c.prodRepo == nil {
		c.log.Error("product repository service not set")
		return
	}

	go func() {
		ticker := time.NewTicker(c.site.PollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-c.stopCh:
				c.log.Info("order processing stopped")
				return
			default:
				c.ProcessOrders()
				// The payment pollers read the wf_payment_* columns, which a site that syncs
				// no payments does not have at all. They are source-agnostic: the status
				// vocabulary differs per source but SiteSettings.PaymentStatus resolves that.
				// Both create or update Zoho Payments records, so dry-run skips them.
				if c.site.Payments && !c.dryRun {
					c.ProcessPendingPayments()
					c.ProcessPaymentUpdates()
				}
				if c.site.CashRegister && !c.dryRun {
					c.ProcessRegisterAssignments()
					c.ProcessPosUpdates()
				}
			}

			select {
			case <-c.stopCh:
				c.log.Info("order processing stopped")
				return
			case <-ticker.C:
			}
		}
	}()

	// The customer sync upserts Contacts into Zoho, so dry-run leaves it stopped.
	if c.site.CustomerSync && !c.dryRun {
		go func() {
			ticker := time.NewTicker(c.site.CustomerPollInterval)
			defer ticker.Stop()

			for {
				select {
				case <-c.stopCh:
					c.log.Info("customer processing stopped")
					return
				default:
					c.ProcessCustomers()
				}

				select {
				case <-c.stopCh:
					c.log.Info("customer processing stopped")
					return
				case <-ticker.C:
				}
			}
		}()
	}

	// The certificate poller writes to Zoho contacts, so dry-run leaves it stopped too.
	if c.certificatesEnabled() && !c.dryRun {
		go func() {
			ticker := time.NewTicker(c.certs.PollInterval)
			defer ticker.Stop()
			for {
				c.ProcessCertificates()
				select {
				case <-c.stopCh:
					c.log.Info("certificate processing stopped")
					return
				case <-ticker.C:
				}
			}
		}()
	}

	c.startNotifyWorker()
	c.startPaymentRecheck()
	c.startExpiredUnpaid()
	c.startProductFill()

	// Separate goroutine for MongoDB cleanup (runs every 12 hours)
	go func() {
		ticker := time.NewTicker(12 * time.Hour)
		defer ticker.Stop()

		// Run cleanup once at startup
		c.cleanupExpiredMongoOrders()

		for {
			select {
			case <-c.stopCh:
				return
			case <-ticker.C:
				c.cleanupExpiredMongoOrders()
			}
		}
	}()

	// SmartSender processing goroutine
	//c.startSmartSenderProcessing()
}

// cleanupExpiredMongoOrders removes old order records from MongoDB.
func (c *Core) cleanupExpiredMongoOrders() {
	if c.mongoRepo == nil {
		return
	}

	_, err := c.mongoRepo.DeleteExpired()
	if err != nil {
		c.log.With(sl.Err(err)).Warn("failed to cleanup expired mongo orders")
	}
}
