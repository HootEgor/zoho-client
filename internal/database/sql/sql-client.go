package sql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/lib/sl"

	_ "github.com/go-sql-driver/mysql" // MySQL driver
)

// ErrOrderNotFound is entity.ErrOrderNotFound under the name the query layer's callers already
// use. It is the same value, so errors.Is answers alike for either spelling; the canonical one
// lives in entity so the HTTP handlers can test for it without importing this package.
var ErrOrderNotFound = entity.ErrOrderNotFound

type MySql struct {
	db  *sql.DB
	loc *time.Location
	// site carries everything about this shop that the queries depend on: table prefix aside,
	// the description language, the poll window and batch size, the custom-field ids, and which
	// optional column families exist at all.
	site       *config.SiteSettings
	prefix     string
	structure  map[string]map[string]Column
	statements map[string]*sql.Stmt
	mu         sync.Mutex
	log        *slog.Logger
	// recipientCols are the site.other_recipient columns found in oc_order_simple_fields, resolved
	// once at startup; a column the table lacks is "" and reads as empty. nil when the block is off.
	recipientCols *config.OtherRecipientFields
}

func NewSQLClient(conf *config.Config, site *config.SiteSettings, log *slog.Logger) (*MySql, error) {
	if !conf.SQL.Enabled {
		return nil, fmt.Errorf("SQL client is disabled in configuration")
	}
	connectionURI := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true",
		conf.SQL.UserName, conf.SQL.Password, conf.SQL.HostName, conf.SQL.Port, conf.SQL.Database)
	db, err := sql.Open("mysql", connectionURI)
	if err != nil {
		return nil, fmt.Errorf("sql connect: %w", err)
	}

	// try ping three times with 30 seconds interval; wait for database to start
	for i := 0; i < 3; i++ {
		if err = db.Ping(); err == nil {
			break
		}
		if i == 2 {
			return nil, fmt.Errorf("ping database: %w", err)
		}
		time.Sleep(30 * time.Second)
	}

	db.SetMaxOpenConns(10)           // макс. кол-во открытых соединений
	db.SetMaxIdleConns(5)            // макс. кол-во "неактивных" соединений в пуле
	db.SetConnMaxLifetime(time.Hour) // время жизни соединения

	sdb := &MySql{
		db:         db,
		loc:        site.Location,
		site:       site,
		prefix:     conf.SQL.Prefix,
		structure:  make(map[string]map[string]Column),
		statements: make(map[string]*sql.Stmt),
		log:        log,
	}

	if err = sdb.addColumnIfNotExists("product", "zoho_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "zoho_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// zoho_modified_time mirrors Zoho's Sales_Orders.Modified_Time and is used to
	// suppress echo webhooks: an inbound update whose Modified_Time is older than or
	// equal to the stored value is our own write coming back and is skipped.
	if err = sdb.addColumnIfNotExists("order", "zoho_modified_time", "DATETIME NULL"); err != nil {
		return nil, err
	}
	// The customer sync is the only thing that writes oc_customer.zoho_id (the certificate sync
	// only reads it, and only when it exists), so a site that does not run it leaves the customer
	// table untouched.
	if site.CustomerSync {
		if err = sdb.addColumnIfNotExists("customer", "zoho_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
	}
	if conf.Certificates.Enabled {
		if err = sdb.ensureCertificateTables(); err != nil {
			return nil, err
		}
	}

	// register_id belongs to the ruleta service, which creates it with this exact definition; it is
	// created here too only so a deploy that starts this service first does not break reads.
	// zoho_pos_id records the posId last written to the Sales Order.
	if site.CashRegister {
		if err = sdb.addColumnIfNotExists("order", "register_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
		if err = sdb.addColumnIfNotExists("order", "zoho_pos_id", "VARCHAR(128) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
	}

	// Payment sync columns. A site that does not sync payments never reads or writes any of them,
	// so nothing is created there — see orderColumns(), which also drops the wf_* columns from
	// every SELECT.
	if site.Payments {
		if err = sdb.addColumnIfNotExists("order", "zoho_payment_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
		// zoho_payment_status mirrors the wf_payment_status value that was last reflected
		// into the linked Zoho Payments record. It lets the pending-payment poller detect
		// when wfsync advances the payment (e.g. held -> paid) and push the new status to
		// Zoho, instead of treating the payment as done forever once zoho_payment_id is set.
		if err = sdb.addColumnIfNotExists("order", "zoho_payment_status", "VARCHAR(32) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}

		// The wf_payment_* columns carry the shop's current payment state. Both payment sources
		// use the same four columns, and which one is configured decides only who writes them and
		// in what vocabulary:
		//   wfsync   — the wfsync service writes Stripe state (opencart/database/sql-client.go).
		//   tranzzo  — the shop's own OpenCart module writes Tranzzo state (init/auth/capture/
		//              void), until Zoho takes payment control over, after which this service
		//              writes them and the module only reads them for the order history.
		// We (re)create them defensively so that a fresh database, or a deploy that starts this
		// service before the writer, does not break order reads with an "unknown column" error.
		// addColumnIfNotExists is idempotent, so this is a no-op once the writer has run.
		// Definitions MUST stay identical on both sides.
		if err = sdb.addColumnIfNotExists("order", "wf_payment_status", "VARCHAR(32) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
		if err = sdb.addColumnIfNotExists("order", "wf_payment_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
		if err = sdb.addColumnIfNotExists("order", "wf_payment_amount", "BIGINT NOT NULL DEFAULT 0"); err != nil {
			return nil, err
		}
		if err = sdb.addColumnIfNotExists("order", "wf_payment_session", "VARCHAR(128) NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
	}

	if err = sdb.resolveRecipientColumns(); err != nil {
		return nil, err
	}

	return sdb, nil
}

// resolveRecipientColumns checks the configured other-recipient columns against
// oc_order_simple_fields. Simple adds a column only once its field is saved in the shop's
// settings, so a missing one is a warning, not a failure: without the flag column the block is
// off, without the name or phone column that value reads as empty.
func (s *MySql) resolveRecipientColumns() error {
	or := s.site.OtherRecipient
	if or == nil {
		return nil
	}
	cols, err := s.loadTableStructure("order_simple_fields")
	if err != nil {
		return fmt.Errorf("read order_simple_fields structure: %w", err)
	}
	resolved := *or
	for _, col := range []*string{&resolved.FlagField, &resolved.NameField, &resolved.PhoneField} {
		if *col == "" {
			continue
		}
		if _, ok := cols[*col]; !ok {
			s.log.With(slog.String("column", *col)).Warn("other recipient: column missing in order_simple_fields")
			*col = ""
		}
	}
	if resolved.FlagField == "" {
		return nil
	}
	s.recipientCols = &resolved
	return nil
}

func (s *MySql) Close() {
	s.closeStmt()
	_ = s.db.Close()
}

// pingTimeout bounds a health check so a wedged database cannot hold the /health request open
// until the router's own timeout fires.
const pingTimeout = 2 * time.Second

// Ping reports whether the OpenCart database is reachable. It is a health check, not a retry:
// unlike the startup ping it fails immediately so the caller can report the state.
func (s *MySql) Ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	return s.db.PingContext(ctx)
}

// PoolStats describes the connection pool regardless of whether anything is in flight, which is
// what a status report wants — Stats deliberately says nothing when the pool is idle.
func (s *MySql) PoolStats() string {
	stats := s.db.Stats()
	return fmt.Sprintf("open: %d, inuse: %d, idle: %d",
		stats.OpenConnections, stats.InUse, stats.Idle)
}

// Stats returns database info only if there are connections inUse
func (s *MySql) Stats() string {
	stats := s.db.Stats()
	if stats.InUse > 0 {
		return fmt.Sprintf("open: %d, inuse: %d, idle: %d, stmts: %d, structure: %d",
			stats.OpenConnections,
			stats.InUse,
			stats.Idle,
			len(s.statements),
			len(s.structure))
	}
	return ""
}

// shopNow is the current time as OpenCart's own columns hold it: the shop's wall clock
// (site.timezone), with no zone. OpenCart sets its MySQL session to the store's offset and writes
// NOW() there, while this connection keeps the server's UTC — a time.Time would be written as
// UTC and land hours before the shop's own rows in oc_order_history (T45a0c307). A string is
// stored verbatim, whatever the driver's loc.
func (s *MySql) shopNow() string {
	return shopTime(time.Now(), s.loc)
}

func shopTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format(time.DateTime)
}

func (s *MySql) GetNewOrders() ([]*entity.CheckoutParams, error) {
	from := time.Now().AddDate(0, 0, -s.site.LookbackDays)

	var orders []*entity.CheckoutParams
	for _, status := range s.site.PollStatuses {
		params, err := s.OrderSearchStatus(status, from)
		if err != nil {
			s.log.With(
				sl.Err(err),
			).Debug("order search status")
			continue
		}

		for _, order := range params {
			orders = append(orders, order)
		}
	}

	return orders, nil
}

func (s *MySql) ChangeOrderStatus(orderId, orderStatusId int64, comment string) error {
	stmt, err := s.stmtUpdateOrderStatus()
	if err != nil {
		return err
	}

	dateModified := s.shopNow()
	_, err = stmt.Exec(dateModified, orderStatusId, orderId)
	if err != nil {
		return fmt.Errorf("update: %v", err)
	}

	if comment != "" {
		// add order history record
		rec := map[string]interface{}{
			"order_id":        orderId,
			"order_status_id": orderStatusId,
			"notify":          0,
			"comment":         comment,
			"date_added":      dateModified,
		}
		_, err = s.insert("order_history", rec)
		if err != nil {
			return fmt.Errorf("insert order history: %w", err)
		}
	}

	return nil
}

func (s *MySql) ChangeOrderZohoId(orderId int64, zohoId string) error {
	stmt, err := s.stmtUpdateOrderZohoId()
	if err != nil {
		return err
	}

	dateModified := s.shopNow()
	_, err = stmt.Exec(dateModified, zohoId, orderId)
	if err != nil {
		return fmt.Errorf("update zoho_id: %w", err)
	}
	return nil
}

// GetOrderZohoModifiedTime returns the stored Zoho Modified_Time for the order,
// or the zero time if it has never been set (column is NULL).
func (s *MySql) GetOrderZohoModifiedTime(orderId int64) (time.Time, error) {
	stmt, err := s.stmtSelectOrderZohoModifiedTime()
	if err != nil {
		return time.Time{}, err
	}

	var ts sql.NullTime
	err = stmt.QueryRow(orderId).Scan(&ts)
	if err != nil {
		return time.Time{}, fmt.Errorf("query zoho_modified_time: %w", err)
	}
	if !ts.Valid {
		return time.Time{}, nil
	}
	return ts.Time, nil
}

// SetOrderZohoModifiedTime stores the Zoho Modified_Time for the order. Passing
// the zero value clears the column.
func (s *MySql) SetOrderZohoModifiedTime(orderId int64, t time.Time) error {
	stmt, err := s.stmtUpdateOrderZohoModifiedTime()
	if err != nil {
		return err
	}

	var arg any
	if !t.IsZero() {
		arg = t.UTC()
	}
	_, err = stmt.Exec(arg, orderId)
	if err != nil {
		return fmt.Errorf("update zoho_modified_time: %w", err)
	}
	return nil
}

// CountUnsyncedOrders counts orders that carry no zoho_id yet — the ones the poller would push.
func (s *MySql) CountUnsyncedOrders() (int64, error) {
	query := fmt.Sprintf(
		`SELECT COUNT(*) FROM %sorder WHERE zoho_id = '' OR zoho_id IS NULL`,
		s.prefix,
	)
	var count int64
	if err := s.db.QueryRow(query).Scan(&count); err != nil {
		return 0, fmt.Errorf("count unsynced orders: %w", err)
	}
	return count, nil
}

// MarkUnsyncedOrders stamps every order with no zoho_id with the given sentinel, so a shop seeded
// with historical orders does not push them all to Zoho on first run. Returns the number of rows
// changed.
//
// date_modified is deliberately left alone: the poller filters on it, so touching it would make
// the entire history look freshly modified — the opposite of what this is for.
func (s *MySql) MarkUnsyncedOrders(zohoId string) (int64, error) {
	query := fmt.Sprintf(
		`UPDATE %sorder SET zoho_id = ? WHERE zoho_id = '' OR zoho_id IS NULL`,
		s.prefix,
	)
	res, err := s.db.Exec(query, zohoId)
	if err != nil {
		return 0, fmt.Errorf("mark unsynced orders: %w", err)
	}
	return res.RowsAffected()
}

func (s *MySql) UpdateProductZohoId(productUID, zohoId string) error {
	stmt, err := s.stmtUpdateProductZohoId()
	if err != nil {
		return err
	}

	_, err = stmt.Exec(zohoId, productUID)
	if err != nil {
		return fmt.Errorf("update product zoho_id: %w", err)
	}
	return nil
}

func (s *MySql) GetProductZohoIdByUid(productUID string) (string, error) {
	query := fmt.Sprintf("SELECT zoho_id FROM %sproduct WHERE product_uid = ?", s.prefix)

	var zohoId string
	err := s.db.QueryRow(query, productUID).Scan(&zohoId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("query product zoho_id: %w", err)
	}
	return zohoId, nil
}

// ProductWithoutZohoID is a shop product that has a 1C uid but no Zoho product id yet.
type ProductWithoutZohoID struct {
	ID   int64
	UID  string
	Name string
}

// ProductsWithoutZohoID lists the products whose Zoho id can be looked up by uid but has not been
// stored yet.
func (s *MySql) ProductsWithoutZohoID() ([]ProductWithoutZohoID, error) {
	query := fmt.Sprintf(`
		SELECT p.product_id, p.product_uid, IFNULL(pd.name, '')
		FROM %sproduct p
		LEFT JOIN %sproduct_description pd ON pd.product_id = p.product_id AND pd.language_id = %d
		WHERE IFNULL(p.product_uid, '') <> '' AND IFNULL(p.zoho_id, '') = ''
		ORDER BY p.product_id
	`, s.prefix, s.prefix, s.site.LanguageID)

	rows, err := s.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("query products without zoho_id: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var products []ProductWithoutZohoID
	for rows.Next() {
		var p ProductWithoutZohoID
		if err := rows.Scan(&p.ID, &p.UID, &p.Name); err != nil {
			return nil, fmt.Errorf("scan product without zoho_id: %w", err)
		}
		products = append(products, p)
	}
	return products, rows.Err()
}

// GetProductByUid returns product name and zoho_id by product_uid.
// Returns empty strings if product not found.
func (s *MySql) GetProductByUid(productUID string) (name string, zohoId string, err error) {
	query := fmt.Sprintf(`
		SELECT pd.name, p.zoho_id
		FROM %sproduct p
		JOIN %sproduct_description pd ON p.product_id = pd.product_id
		WHERE p.product_uid = ? AND pd.language_id = %d
	`, s.prefix, s.prefix, s.site.LanguageID)

	err = s.db.QueryRow(query, productUID).Scan(&name, &zohoId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("query product by uid: %w", err)
	}
	return name, zohoId, nil
}

func (s *MySql) OrderSearchStatus(statusId int, from time.Time) ([]*entity.CheckoutParams, error) {
	orders, _, err := s.queryOrders(s.stmtSelectOrderStatus, statusId, from)
	if err != nil {
		return nil, err
	}

	// add line items and shipping costs to each order
	if err = s.addOrderDataAll(orders); err != nil {
		return nil, err
	}

	return orders, nil
}

// queryOrders runs one of the oc_order SELECTs that share orderColumns() and scans every row
// into CheckoutParams, returning each row's zoho_id in a parallel slice. The orders come back
// with only the columns of oc_order itself — line items, totals and the post terminal are a
// separate query per order, added by addOrderDataAll.
func (s *MySql) queryOrders(stmtFn func() (*sql.Stmt, error), args ...any) ([]*entity.CheckoutParams, []string, error) {
	stmt, err := stmtFn()
	if err != nil {
		return nil, nil, err
	}
	rows, err := stmt.Query(args...)
	if err != nil {
		return nil, nil, fmt.Errorf("query: %w", err)
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var (
		orders  []*entity.CheckoutParams
		zohoIds []string
	)
	for rows.Next() {
		order, zohoId, err := s.scanOrderFromRows(rows)
		if err != nil {
			return nil, nil, err
		}
		orders = append(orders, order)
		zohoIds = append(zohoIds, zohoId)
	}

	if err = rows.Err(); err != nil {
		return nil, nil, err
	}

	return orders, zohoIds, nil
}

// addOrderDataAll fills in line items, totals, coupon and post terminal for every order.
func (s *MySql) addOrderDataAll(orders []*entity.CheckoutParams) error {
	for _, order := range orders {
		if _, err := s.addOrderData(order.OrderId, order); err != nil {
			return fmt.Errorf("add order data for %d: %w", order.OrderId, err)
		}
	}
	return nil
}

// SyncedOrder pairs an OpenCart order with the Zoho Sales Order id it was synced to.
type SyncedOrder struct {
	ZohoID string
	Order  *entity.CheckoutParams
}

// OrdersSyncedBetween returns every order placed in [from, to) that already carries a real Zoho
// Sales Order id, fully populated with line items and totals.
func (s *MySql) OrdersSyncedBetween(from, to time.Time) ([]SyncedOrder, error) {
	orders, zohoIds, err := s.queryOrders(s.stmtSelectOrdersSynced, from, to)
	if err != nil {
		return nil, err
	}

	if err = s.addOrderDataAll(orders); err != nil {
		return nil, err
	}

	found := make([]SyncedOrder, 0, len(orders))
	for i, order := range orders {
		found = append(found, SyncedOrder{ZohoID: zohoIds[i], Order: order})
	}

	return found, nil
}

func (s *MySql) OrderSearchId(orderId int64) (string, *entity.CheckoutParams, error) {
	orders, zohoIds, err := s.queryOrders(s.stmtSelectOrderId, orderId)
	if err != nil {
		return "", nil, err
	}
	if len(orders) == 0 {
		return "", nil, fmt.Errorf("order with id %d: %w", orderId, ErrOrderNotFound)
	}

	params, err := s.addOrderData(orderId, orders[0])

	return zohoIds[0], params, err
}

func (s *MySql) orderProducts(orderId int64) ([]*entity.LineItem, error) {
	stmt, err := s.stmtSelectOrderProducts()
	if err != nil {
		return nil, err
	}
	rows, err := stmt.Query(orderId)
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var products []*entity.LineItem
	for rows.Next() {
		var product entity.LineItem
		if err = rows.Scan(
			&product.Name,
			&product.Id,
			&product.Uid,
			&product.ZohoId,
			&product.Total,
			&product.Price,
			&product.Tax,
			&product.Qty,
			&product.Sku,
			&product.MasterPrice,
		); err != nil {
			return nil, err
		}
		products = append(products, &product)
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}

	return products, nil
}

func (s *MySql) OrderTotal(orderId int64, code string) (string, float64, error) {
	stmt, err := s.stmtSelectOrderTotals()
	if err != nil {
		return "", 0, err
	}
	rows, err := stmt.Query(orderId, code)
	if err != nil {
		return "", 0, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var title string
	var value float64
	for rows.Next() {
		if err = rows.Scan(
			&title,
			&value,
		); err != nil {
			return "", 0, err
		}
	}

	if err = rows.Err(); err != nil {
		return "", 0, err
	}

	return title, value, nil
}

// GetOrderProductTotals queries the sum of total and tax columns from order_product table for a given order.
// Returns sums in cents as stored in the database.
func (s *MySql) GetOrderProductTotals(orderId int64) (totalSum int64, taxSum int64, error error) {
	query := fmt.Sprintf("SELECT COALESCE(SUM(total), 0), COALESCE(SUM(tax), 0) FROM %sorder_product WHERE order_id = ?", s.prefix)

	err := s.db.QueryRow(query, orderId).Scan(&totalSum, &taxSum)
	if err != nil {
		return 0, 0, fmt.Errorf("query order product totals: %w", err)
	}

	return totalSum, taxSum, nil
}

// OrderProductSummary is a per-row snapshot of an order's items, joined with the
// product's zoho_id. Multiple rows may share a ZohoID; callers that need a unique
// per-product view should aggregate.
type OrderProductSummary struct {
	ZohoID       string
	Name         string
	Quantity     int
	TotalInCents int64
}

// GetOrderProductsSummary returns the current order_product rows for a given order
// with the product's zoho_id attached. Used for diffing pre/post webhook updates.
func (s *MySql) GetOrderProductsSummary(orderId int64) ([]OrderProductSummary, error) {
	query := fmt.Sprintf(`
		SELECT COALESCE(p.zoho_id, ''), op.name, op.quantity, op.total
		FROM %sorder_product op
		LEFT JOIN %sproduct p ON op.product_id = p.product_id
		WHERE op.order_id = ?
	`, s.prefix, s.prefix)

	rows, err := s.db.Query(query, orderId)
	if err != nil {
		return nil, fmt.Errorf("query order products summary: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []OrderProductSummary
	for rows.Next() {
		var (
			it         OrderProductSummary
			totalFloat float64
		)
		if err := rows.Scan(&it.ZohoID, &it.Name, &it.Quantity, &totalFloat); err != nil {
			return nil, fmt.Errorf("scan order product: %w", err)
		}
		it.TotalInCents = int64(math.Round(totalFloat * 100))
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate order products: %w", err)
	}
	return items, nil
}

// addOrderData retrieves tax, line items, shipping and coupon for a specific order.
func (s *MySql) addOrderData(orderId int64, order *entity.CheckoutParams) (*entity.CheckoutParams, error) {
	var err error
	// get sub total
	_, order.SubTotal, err = s.OrderTotal(orderId, s.site.TotalCode(config.TotalKeySubTotal))
	if err != nil {
		return nil, fmt.Errorf("get order sub total: %w", err)
	}
	// get order tax
	order.TaxTitle, order.TaxValue, err = s.OrderTotal(orderId, s.site.TotalCode(config.TotalKeyTax))
	if err != nil {
		return nil, fmt.Errorf("get order tax: %w", err)
	}
	//get discount
	order.DiscountTitle, order.Discount, err = s.OrderTotal(orderId, s.site.TotalCode(config.TotalKeyDiscount))
	if err != nil {
		return nil, fmt.Errorf("get order discount: %w", err)
	}
	// get shipping
	order.ShippingTitle, order.Shipping, err = s.OrderTotal(orderId, s.site.TotalCode(config.TotalKeyShipping))
	if err != nil {
		return nil, fmt.Errorf("get order shipping: %w", err)
	}
	// get coupon
	order.CouponTitle, order.Coupon, err = s.OrderTotal(orderId, s.site.TotalCode(config.TotalKeyCoupon))
	if err != nil {
		return nil, fmt.Errorf("get coupon: %w", err)
	}
	// add line items
	order.LineItems, err = s.orderProducts(orderId)
	if err != nil {
		return nil, fmt.Errorf("get order products: %w", err)
	}
	order.PostTerminal, order.OtherRecipient, err = s.OrderSimpleFields(orderId)
	if err != nil {
		return nil, fmt.Errorf("get simple fields: %w", err)
	}
	if s.site.CashRegister {
		order.PosID, err = s.OrderPosId(orderId)
		if err != nil {
			return nil, fmt.Errorf("get pos id: %w", err)
		}
	}

	return order, nil
}

// OrderSimpleFields reads the order's checkout fields from oc_order_simple_fields: the post
// terminal (column per site.post_terminal_field) and, when site.other_recipient is on and the
// customer ticked it, the other recipient.
func (s *MySql) OrderSimpleFields(orderId int64) (string, *entity.OtherRecipient, error) {
	stmt, err := s.stmtSelectOrderSimpleFields()
	if err != nil {
		return "", nil, err
	}
	var terminal, flag, name, phone string
	err = stmt.QueryRow(orderId).Scan(&terminal, &flag, &name, &phone)
	if err == sql.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(terminal), otherRecipient(s.recipientCols, flag, name, phone), nil
}

// otherRecipient returns the recipient the simple fields describe, or nil when the block is off
// or the flag does not say "another person".
func otherRecipient(cols *config.OtherRecipientFields, flag, name, phone string) *entity.OtherRecipient {
	if cols == nil || !cols.IsYes(flag) {
		return nil
	}
	return &entity.OtherRecipient{
		Name:  strings.Join(strings.Fields(name), " "),
		Phone: strings.TrimSpace(phone),
	}
}

// scanOrderFromRows scans a single row into CheckoutParams and returns the zoho_id.
// The rows must carry exactly the columns orderColumns() selects, in that order — including its
// omission of the wf_payment_* group on a site without the payments feature, where the Payment*
// fields are simply left at their zero values.
func (s *MySql) scanOrderFromRows(rows *sql.Rows) (*entity.CheckoutParams, string, error) {
	var order entity.CheckoutParams
	var client entity.ClientDetails
	var customField string
	var zohoId string

	dest := []any{
		&order.OrderId,
		&order.StatusId,
		&order.Created,
		&client.FirstName,
		&client.LastName,
		&client.Email,
		&client.Phone,
		&client.ShippingFirstName,
		&client.ShippingLastName,
		&client.GroupId,
		&customField,
		&client.Country,
		&client.ZipCode,
		&client.City,
		&client.Street,
		&client.Region,
		&client.CityId,
		&order.Currency,
		&order.CurrencyValue,
		&order.Total,
		&order.Comment,
		&zohoId,
	}
	if s.site.Payments {
		dest = append(dest,
			&order.PaymentStatus,
			&order.PaymentId,
			&order.PaymentAmount,
			&order.PaymentSessionId,
		)
	}
	dest = append(dest, &order.ShippingCode, &order.ShippingMethod, &order.PaymentCode)

	if err := rows.Scan(dest...); err != nil {
		return nil, "", err
	}

	_ = client.ParseTaxId(s.site.NipCustomFieldID, strings.TrimPrefix(strings.TrimSuffix(customField, " "), " "))
	order.ClientDetails = &client
	order.ClientDetails.TrimSpaces()
	order.Source = entity.SourceOpenCart

	return &order, zohoId, nil
}

// OrderSearchByZohoId searches for an order by its Zoho ID and returns the order_id and order data.
func (s *MySql) OrderSearchByZohoId(zohoId string) (int64, *entity.CheckoutParams, error) {
	orders, _, err := s.queryOrders(s.stmtSelectOrderByZohoId, zohoId)
	if err != nil {
		return 0, nil, err
	}
	if len(orders) == 0 {
		return 0, nil, fmt.Errorf("order with zoho_id '%s': %w", zohoId, ErrOrderNotFound)
	}

	order := orders[0]
	params, err := s.addOrderData(order.OrderId, order)
	if err != nil {
		return 0, nil, fmt.Errorf("add order data: %w", err)
	}

	return order.OrderId, params, nil
}

func (s *MySql) UpdateOrderZohoPaymentId(orderId int64, zohoPaymentId string) error {
	stmt, err := s.stmtUpdateOrderZohoPaymentId()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(zohoPaymentId, orderId)
	if err != nil {
		return fmt.Errorf("update zoho_payment_id: %w", err)
	}
	return nil
}

// UpdateOrderZohoPayment records both the created Zoho Payments record id and the
// wf_payment_status that it reflects, so subsequent status changes can be detected.
func (s *MySql) UpdateOrderZohoPayment(orderId int64, zohoPaymentId, syncedStatus string) error {
	stmt, err := s.stmtUpdateOrderZohoPayment()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(zohoPaymentId, syncedStatus, orderId)
	if err != nil {
		return fmt.Errorf("update zoho_payment: %w", err)
	}
	return nil
}

// SetOrderZohoPaymentStatus stores the wf_payment_status value that was last pushed to
// the linked Zoho Payments record.
func (s *MySql) SetOrderZohoPaymentStatus(orderId int64, syncedStatus string) error {
	stmt, err := s.stmtSetOrderZohoPaymentStatus()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(syncedStatus, orderId)
	if err != nil {
		return fmt.Errorf("set zoho_payment_status: %w", err)
	}
	return nil
}

// SetOrderPaymentState writes oc_order.wf_payment_status / _id / _amount.
//
// These columns belong to the shop's payment writer, not to this service — the one exception is a
// tranzzo shop after a zoho_managed takeover, where the module stops writing them (its
// syncOrderPaymentState returns early once isOrderZohoManaged) and reads them instead. Calling
// this anywhere else would put two writers on one column.
//
// amountMinor is in minor units, as the module writes and reads them.
func (s *MySql) SetOrderPaymentState(orderId int64, status, paymentId string, amountMinor int64) error {
	if status == "" {
		// An empty column means "no payment" to both sides. Writing one would erase the state
		// rather than report it, so an unmapped status must stop here, not blank the row.
		return fmt.Errorf("refusing to blank wf_payment_status for order %d", orderId)
	}

	stmt, err := s.stmtUpdateOrderPaymentState()
	if err != nil {
		return err
	}
	if _, err = stmt.Exec(status, paymentId, amountMinor, orderId); err != nil {
		return fmt.Errorf("set payment state for order %d: %w", orderId, err)
	}
	return nil
}

// EnqueueTranzzoOrderEvent inserts one zoho_order task into oc_tranzzo_queue, telling the UA
// shop's OpenCart module what a Zoho manager did to an order. The module's cron worker picks it up
// within a minute; we never read the row back, so there is nothing to poll for.
//
// The event is rejected here rather than queued when the module would only file it as "no_status":
// a row that cannot act is still a row its worker claims, retries and journals.
//
// Callers are expected to have checked SiteSettings.TranzzoPayments() — this table exists only on
// a shop running that module.
func (s *MySql) EnqueueTranzzoOrderEvent(orderId int64, event entity.TranzzoOrderEvent) error {
	if !event.Valid() {
		return fmt.Errorf("tranzzo event for order %d carries neither a status nor a flag", orderId)
	}

	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal tranzzo payload: %w", err)
	}

	stmt, err := s.stmtInsertTranzzoTask()
	if err != nil {
		return err
	}

	rootCode := entity.TranzzoRootCode(orderId)
	if _, err = stmt.Exec(entity.TranzzoQueueMethod, tranzzoEventCode(event), rootCode, string(payload)); err != nil {
		return fmt.Errorf("enqueue tranzzo task for %s: %w", rootCode, err)
	}
	return nil
}

// tranzzoEventCode is the value of the queue's `code` column, which together with method and
// root_code forms the module's dedup key. It names what the event *is*, so that two pushes of the
// same kind for one order collapse while genuinely different events do not.
//
// Takeover is given its own code deliberately: the module exempts zoho_managed from its own
// duplicate check because such an event may repeat an already-seen status and sum, with the flag
// as the only new thing. Folding it in here under a shared code would reintroduce exactly the loss
// that exemption exists to prevent.
func tranzzoEventCode(event entity.TranzzoOrderEvent) string {
	switch {
	case event.ZohoManaged:
		return "zoho_managed"
	case event.Cancel:
		return "cancel"
	default:
		return "status"
	}
}

// GetOrderZohoPaymentId returns the Zoho Payments record id stored for an order.
func (s *MySql) GetOrderZohoPaymentId(orderId int64) (string, error) {
	query := fmt.Sprintf("SELECT zoho_payment_id FROM %sorder WHERE order_id = ?", s.prefix)
	var zohoPaymentId string
	err := s.db.QueryRow(query, orderId).Scan(&zohoPaymentId)
	if err != nil {
		return "", fmt.Errorf("query zoho_payment_id: %w", err)
	}
	return zohoPaymentId, nil
}

// GetOrdersPendingPayment returns orders that have been synced to Zoho (zoho_id set)
// and have payment data from wfsync (wf_payment_status set) but no Zoho payment record yet.
func (s *MySql) GetOrdersPendingPayment() ([]*entity.CheckoutParams, error) {
	orders, _, err := s.queryOrders(s.stmtSelectOrdersPendingPayment)
	return orders, err
}

// GetOrdersPendingPaymentUpdate returns orders that already have a Zoho Payments record
// (real zoho_payment_id, not the "[ERR]" sentinel) whose wf_payment_status has since
// advanced (e.g. held -> paid) beyond what was last synced to Zoho (zoho_payment_status).
func (s *MySql) GetOrdersPendingPaymentUpdate() ([]*entity.CheckoutParams, error) {
	orders, _, err := s.queryOrders(s.stmtSelectOrdersPendingPaymentUpdate)
	return orders, err
}

// GetOrderZohoId returns the zoho_id for a given order.
func (s *MySql) GetOrderZohoId(orderId int64) (string, error) {
	query := fmt.Sprintf("SELECT zoho_id FROM %sorder WHERE order_id = ?", s.prefix)
	var zohoId string
	err := s.db.QueryRow(query, orderId).Scan(&zohoId)
	if err != nil {
		return "", fmt.Errorf("query zoho_id: %w", err)
	}
	return zohoId, nil
}

// OrderProductData represents the data needed to insert a product line item into an order.
// All monetary values are in cents (int64) to avoid floating point precision issues.
type OrderProductData struct {
	ZohoID       string
	Quantity     int
	PriceInCents int64 // Per-unit price, in cents
	TotalInCents int64 // Line total, in cents
	TaxInCents   int64 // Unit tax, in cents
}

// OrderUpdateTransaction encapsulates all data needed for a complete order update within a transaction
type OrderUpdateTransaction struct {
	OrderID    int64
	Items      []OrderProductData
	OrderTotal int64 // in cents, base currency like every other amount here
	Totals     OrderTotalsData
	// NewStatusID, when > 0, updates oc_order.order_status_id atomically with the
	// rest of the transaction. The order_history row uses this status. Leave at 0
	// to keep the existing status.
	NewStatusID   int64
	StatusComment string
}

// OrderTotalsData contains all order_total entries to be updated
type OrderTotalsData struct {
	SubTotal      int64 // in cents
	Tax           int64 // in cents
	TaxTitle      string
	Discount      int64 // in cents
	DiscountTitle string
	Shipping      int64 // in cents
	ShippingTitle string
	Coupon        int64
	CouponTitle   string
	Total         int64 // in cents
}

// UpdateOrderWithTransaction performs a complete order update within a single transaction.
// This ensures atomicity - either all changes succeed or all are rolled back.
// Steps: 1) Delete items, 2) Insert new items, 3) Update order.total (and order_status_id if changed), 4) Update order_total entries, 5) Add order_history
func (s *MySql) UpdateOrderWithTransaction(data OrderUpdateTransaction) error {
	// Begin transaction
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// Unconditional: several early returns below do not go through err, and an open transaction
	// would keep the order row locked FOR UPDATE. After Commit this is a no-op (ErrTxDone).
	defer func() { _ = tx.Rollback() }()

	// Get current order status for order_history. FOR UPDATE locks the order row so
	// concurrent webhooks for the same order serialize through this transaction
	// instead of racing the DELETE/INSERT below.
	var orderStatusId int64
	selectStatusQuery := fmt.Sprintf("SELECT order_status_id FROM %sorder WHERE order_id = ? FOR UPDATE", s.prefix)
	err = tx.QueryRow(selectStatusQuery, data.OrderID).Scan(&orderStatusId)
	if err != nil {
		return fmt.Errorf("get order status: %w", err)
	}

	// Step 1: Delete all existing order items
	deleteQuery := fmt.Sprintf("DELETE FROM %sorder_product WHERE order_id = ?", s.prefix)
	_, err = tx.Exec(deleteQuery, data.OrderID)
	if err != nil {
		return fmt.Errorf("delete existing order items: %w", err)
	}

	// Step 2: Insert new order items.
	// LIMIT 1 prevents fan-out if product.zoho_id is not unique or if product_description
	// has more than one row for the same (product_id, language_id) — either would otherwise
	// silently insert duplicate order_product rows for a single line item.
	insertQuery := fmt.Sprintf(`
		INSERT INTO %sorder_product (order_id, product_id, name, model, quantity, price, total, tax, reward, sku, upc, ean, jan, isbn, mpn, location, weight, discount_type, discount_amount)
		SELECT ?, p.product_id, pd.name, p.model, ?, ?, ?, ?, 0, p.sku, p.upc, p.ean, p.jan, p.isbn, p.mpn, p.location, p.weight, '', 0
		FROM %sproduct p
		JOIN %sproduct_description pd ON p.product_id = pd.product_id
		WHERE p.zoho_id = ? AND pd.language_id = %d
		LIMIT 1
	`, s.prefix, s.prefix, s.prefix, s.site.LanguageID)

	for _, item := range data.Items {
		// Empty zoho_id would match every product whose zoho_id is the default '' string.
		// API validation forbids this, but guard defensively in case this path is reused.
		if item.ZohoID == "" {
			return fmt.Errorf("empty zoho_id in order item")
		}

		priceFloat := float64(item.PriceInCents) / 100.0
		totalFloat := float64(item.TotalInCents) / 100.0
		taxFloat := float64(item.TaxInCents) / 100.0

		res, err := tx.Exec(insertQuery, data.OrderID, item.Quantity, priceFloat, totalFloat, taxFloat, item.ZohoID)
		if err != nil {
			return fmt.Errorf("insert order item (zoho_id: %s): %w", item.ZohoID, err)
		}
		rowsAffected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("get rows affected: %w", err)
		}
		if rowsAffected < 1 {
			return &entity.ProductNotFoundError{ZohoID: item.ZohoID}
		}
	}

	// Step 3: Update order.total (and optionally order_status_id) in the order table.
	now := s.shopNow()
	totalFloat := float64(data.OrderTotal) / 100

	effectiveStatusId := orderStatusId
	if data.NewStatusID > 0 && data.NewStatusID != orderStatusId {
		updateQuery := fmt.Sprintf("UPDATE %sorder SET date_modified = ?, total = ?, order_status_id = ? WHERE order_id = ?", s.prefix)
		_, err = tx.Exec(updateQuery, now, totalFloat, data.NewStatusID, data.OrderID)
		if err != nil {
			return fmt.Errorf("update order total and status: %w", err)
		}
		effectiveStatusId = data.NewStatusID
	} else {
		updateQuery := fmt.Sprintf("UPDATE %sorder SET date_modified = ?, total = ? WHERE order_id = ?", s.prefix)
		_, err = tx.Exec(updateQuery, now, totalFloat, data.OrderID)
		if err != nil {
			return fmt.Errorf("update order total: %w", err)
		}
	}

	// Step 4: Update all order_total entries
	// First, reset all totals to zero
	resetTotalsQuery := fmt.Sprintf("UPDATE %sorder_total SET value = 0 WHERE order_id = ?", s.prefix)
	_, err = tx.Exec(resetTotalsQuery, data.OrderID)
	if err != nil {
		return fmt.Errorf("reset order totals: %w", err)
	}

	// Then update each total by code
	updateTotalQuery := fmt.Sprintf("UPDATE %sorder_total SET value = ? WHERE order_id = ? AND code = ?", s.prefix)

	totalsToUpdate := []struct {
		code  string
		value int64
	}{
		{s.site.TotalCode(config.TotalKeySubTotal), data.Totals.SubTotal},
		{s.site.TotalCode(config.TotalKeyTax), data.Totals.Tax},
		{s.site.TotalCode(config.TotalKeyDiscount), data.Totals.Discount},
		{s.site.TotalCode(config.TotalKeyShipping), data.Totals.Shipping},
		{s.site.TotalCode(config.TotalKeyCoupon), data.Totals.Coupon},
		{s.site.TotalCode(config.TotalKeyTotal), data.Totals.Total},
	}

	for _, t := range totalsToUpdate {
		valueFloat := float64(t.value) / 100.0
		_, err = tx.Exec(updateTotalQuery, valueFloat, data.OrderID, t.code)
		if err != nil {
			return fmt.Errorf("update order_total (code: %s): %w", t.code, err)
		}
	}

	// Step 5: Add order_history record (tied to the post-update status).
	historyQuery := fmt.Sprintf(`
		INSERT INTO %sorder_history (order_id, order_status_id, notify, comment, date_added)
		VALUES (?, ?, 0, ?, ?)
	`, s.prefix)
	comment := fmt.Sprintf("Order updated from zoho, total = %.2f", totalFloat)
	if data.StatusComment != "" {
		comment = data.StatusComment + ". " + comment
	}
	_, err = tx.Exec(historyQuery, data.OrderID, effectiveStatusId, comment, now)
	if err != nil {
		return fmt.Errorf("insert order history: %w", err)
	}

	// Commit transaction
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// OrderPosId returns the Tranzzo checkout id (merchant) of the cash register ruleta assigned to the
// order, or "" while none is assigned.
func (s *MySql) OrderPosId(orderId int64) (string, error) {
	stmt, err := s.stmtSelectOrderPosId()
	if err != nil {
		return "", err
	}
	var posId string
	err = stmt.QueryRow(orderId).Scan(&posId)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(posId), nil
}

// PendingPosOrder is an order already in Zoho whose cash register has not been sent there yet.
type PendingPosOrder struct {
	OrderId int64
	ZohoId  string
	PosId   string
}

// GetOrdersPendingPos returns orders inside the lookback window that have a register with a merchant
// assigned and a Sales Order in Zoho, but no posId recorded as sent.
func (s *MySql) GetOrdersPendingPos() ([]PendingPosOrder, error) {
	return s.pendingPosOrders(s.stmtSelectOrdersPendingPos)
}

// GetOrdersPendingRegister returns orders inside the lookback window that are in Zoho but have no
// ruleta register pinned yet. PosId is always empty.
func (s *MySql) GetOrdersPendingRegister() ([]PendingPosOrder, error) {
	return s.pendingPosOrders(s.stmtSelectOrdersPendingRegister)
}

func (s *MySql) pendingPosOrders(stmtFn func() (*sql.Stmt, error)) ([]PendingPosOrder, error) {
	stmt, err := stmtFn()
	if err != nil {
		return nil, err
	}
	from := time.Now().AddDate(0, 0, -s.site.LookbackDays)
	rows, err := stmt.Query(from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []PendingPosOrder
	for rows.Next() {
		var o PendingPosOrder
		if err = rows.Scan(&o.OrderId, &o.ZohoId, &o.PosId); err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// SetOrderZohoPosId records the posId written to the order's Sales Order.
func (s *MySql) SetOrderZohoPosId(orderId int64, posId string) error {
	stmt, err := s.stmtUpdateOrderZohoPosId()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(posId, orderId)
	return err
}
