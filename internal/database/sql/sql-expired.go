package sql

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"zohoclient/entity"
)

// UnpaidProformaOrder is an order whose proforma letter went out and which still waits for its
// bank transfer, as far as its status says.
type UnpaidProformaOrder struct {
	OrderID         int64
	ZohoID          string
	StatusID        int
	PaymentCode     string
	WfPaymentStatus string
	// EverPaid: oc_order_history shows the order in one of the paid statuses at some point.
	EverPaid bool
	// ProformaSentAt is the shop's wall clock, for the log only.
	ProformaSentAt time.Time
	// Age is measured by MySQL against its own NOW(), the clock the shop wrote the column with,
	// so no timezone takes part in it.
	Age time.Duration
}

// OrderHasColumn reports whether oc_order carries the column.
func (s *MySql) OrderHasColumn(name string) (bool, error) {
	cols, err := s.loadTableStructure("order")
	if err != nil {
		return false, err
	}
	_, ok := cols[name]
	return ok, nil
}

// UnpaidProformaOrders returns orders with a proforma letter sent (proforma_mail_sent_at), one of
// the payment codes, and a status still awaiting payment. EverPaid is set from oc_order_history
// against paidStatuses (always false when it is empty). The age decision is the caller's.
func (s *MySql) UnpaidProformaOrders(paymentCodes []string, statuses, paidStatuses []int) ([]UnpaidProformaOrder, error) {
	if len(paymentCodes) == 0 || len(statuses) == 0 {
		return nil, nil
	}
	wf := "''"
	if s.site.Payments {
		wf = "IFNULL(o.wf_payment_status, '')"
	}
	args := make([]any, 0, len(paidStatuses)+len(paymentCodes)+len(statuses))
	everPaid, paidArgs := s.everInStatusExpr(paidStatuses)
	args = append(args, paidArgs...)
	for _, c := range paymentCodes {
		args = append(args, c)
	}
	for _, st := range statuses {
		args = append(args, st)
	}
	query := fmt.Sprintf(`
		SELECT o.order_id, IFNULL(o.zoho_id, ''), o.order_status_id, o.payment_code, %s, %s,
		       o.proforma_mail_sent_at, TIMESTAMPDIFF(SECOND, o.proforma_mail_sent_at, NOW())
		  FROM %sorder o
		 WHERE o.proforma_mail_sent_at IS NOT NULL
		   AND o.payment_code IN (%s)
		   AND o.order_status_id IN (%s)
		 ORDER BY o.order_id`,
		wf, everPaid, s.prefix, placeholders(len(paymentCodes)), placeholders(len(statuses)))

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query unpaid proforma orders: %w", err)
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var out []UnpaidProformaOrder
	for rows.Next() {
		var o UnpaidProformaOrder
		var ageSec int64
		if err := rows.Scan(&o.OrderID, &o.ZohoID, &o.StatusID, &o.PaymentCode, &o.WfPaymentStatus,
			&o.EverPaid, &o.ProformaSentAt, &ageSec); err != nil {
			return nil, fmt.Errorf("scan unpaid proforma order: %w", err)
		}
		o.Age = time.Duration(ageSec) * time.Second
		out = append(out, o)
	}
	return out, rows.Err()
}

// OrderEverInStatus reports whether oc_order_history shows the order in one of the statuses at
// some point. An empty list is false without a query.
func (s *MySql) OrderEverInStatus(orderID int64, statuses []int) (bool, error) {
	if len(statuses) == 0 {
		return false, nil
	}
	expr, args := s.everInStatusExpr(statuses)
	args = append(args, orderID)
	query := fmt.Sprintf(`SELECT %s FROM %sorder o WHERE o.order_id = ?`, expr, s.prefix)
	var ever bool
	err := s.db.QueryRow(query, args...).Scan(&ever)
	if errors.Is(err, sql.ErrNoRows) {
		return false, entity.ErrOrderNotFound
	}
	if err != nil {
		return false, fmt.Errorf("query order %d history: %w", orderID, err)
	}
	return ever, nil
}

// everInStatusExpr is a select expression over the outer alias o: 1 when the order's history
// holds one of the statuses. With none it is a constant 0, never an empty IN ().
func (s *MySql) everInStatusExpr(statuses []int) (string, []any) {
	if len(statuses) == 0 {
		return "0", nil
	}
	args := make([]any, 0, len(statuses))
	for _, st := range statuses {
		args = append(args, st)
	}
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM %sorder_history h
		                WHERE h.order_id = o.order_id AND h.order_status_id IN (%s))`,
		s.prefix, placeholders(len(statuses))), args
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
