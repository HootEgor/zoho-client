package sql

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// UnpaidProformaOrder is an order whose proforma letter went out and which still waits for its
// bank transfer, as far as its status says.
type UnpaidProformaOrder struct {
	OrderID         int64
	ZohoID          string
	StatusID        int
	PaymentCode     string
	WfPaymentStatus string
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
// the payment codes, and a status still awaiting payment. The age decision is the caller's.
func (s *MySql) UnpaidProformaOrders(paymentCodes []string, statuses []int) ([]UnpaidProformaOrder, error) {
	if len(paymentCodes) == 0 || len(statuses) == 0 {
		return nil, nil
	}
	wf := "''"
	if s.site.Payments {
		wf = "IFNULL(wf_payment_status, '')"
	}
	args := make([]any, 0, len(paymentCodes)+len(statuses))
	for _, c := range paymentCodes {
		args = append(args, c)
	}
	for _, st := range statuses {
		args = append(args, st)
	}
	query := fmt.Sprintf(`
		SELECT order_id, IFNULL(zoho_id, ''), order_status_id, payment_code, %s,
		       proforma_mail_sent_at, TIMESTAMPDIFF(SECOND, proforma_mail_sent_at, NOW())
		  FROM %sorder
		 WHERE proforma_mail_sent_at IS NOT NULL
		   AND payment_code IN (%s)
		   AND order_status_id IN (%s)
		 ORDER BY order_id`,
		wf, s.prefix, placeholders(len(paymentCodes)), placeholders(len(statuses)))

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
			&o.ProformaSentAt, &ageSec); err != nil {
			return nil, fmt.Errorf("scan unpaid proforma order: %w", err)
		}
		o.Age = time.Duration(ageSec) * time.Second
		out = append(out, o)
	}
	return out, rows.Err()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
