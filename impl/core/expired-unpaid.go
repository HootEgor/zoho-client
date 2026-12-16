package core

import (
	"fmt"
	"log/slog"
	"slices"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/database/sql"
	"zohoclient/internal/lib/sl"
)

// ExpiryRepository is the expired_unpaid timer's view of the shop database.
type ExpiryRepository interface {
	UnpaidProformaOrders(paymentCodes []string, statuses, paidStatuses []int) ([]sql.UnpaidProformaOrder, error)
	OrderEverInStatus(orderID int64, statuses []int) (bool, error)
}

// SetExpiredUnpaid enables the letter 5 timer (Ta8e7a818): a bank-transfer order whose proforma
// letter is older than s.After and which still sits in an awaiting status gets «Замовлення
// втратило силу» through the notify queue; the shop cancels it in the same request.
// Mode on needs the notify queue: call SetSiteNotifier first.
func (c *Core) SetExpiredUnpaid(repo ExpiryRepository, s *config.ExpiredUnpaidSettings) {
	if s.Mode == config.ExpiredUnpaidOn && !c.notifyEnabled() {
		c.log.Error("expired_unpaid disabled: mode on needs site notify and its queue")
		return
	}
	c.expiryRepo = repo
	c.expiry = s
	c.expirySeen = make(map[int64]bool)
}

func (c *Core) expiryEnabled() bool {
	return c.expiry != nil && c.expiryRepo != nil
}

// expiredUnpaidKey is fixed per order. The once-per-order guarantee rests on it: a job under this
// key exists in notify_queue from the first enqueue on, whatever became of it, so a later tick
// cannot queue the letter again — not even after the shop gave it up. The status alone could not
// carry that: the order stays in its awaiting status while the job waits for the shop, and stays
// there for good if the letter is given up.
func expiredUnpaidKey(orderID int64) string {
	return fmt.Sprintf("timer-%d-%s", orderID, entity.MailExpiredUnpaid)
}

// expirySkip says why an order is not (yet) a candidate; "" means it is one. The SQL already
// narrows by payment code and status; they are checked again so the decision is in one place.
func expirySkip(o sql.UnpaidProformaOrder, s *config.ExpiredUnpaidSettings, site *config.SiteSettings) string {
	switch {
	case !slices.Contains(s.PaymentCodes, o.PaymentCode):
		return "not a bank transfer"
	case !s.Awaiting(o.StatusID):
		return "status no longer awaits payment"
	case wfPaymentArrived(site, o.WfPaymentStatus):
		return "payment recorded in wf_payment_status"
	case o.EverPaid:
		return "payment status seen in order history"
	case o.Age < s.After:
		return "proforma letter not old enough"
	}
	return ""
}

// wfPaymentArrived: money held or captured by the payment module. A transfer order should have no
// such status; if it has one, the customer paid by other means and the order must not expire.
func wfPaymentArrived(site *config.SiteSettings, status string) bool {
	if status == "" {
		return false
	}
	key := entity.PaymentStatusKey(status)
	if site.PaymentSource == config.PaymentSourceTranzzo {
		key = entity.TranzzoPaymentStatusKey(status)
	}
	return key == entity.PaymentKeyPaid || key == entity.PaymentKeyHeld
}

// ProcessExpiredUnpaid is one tick of the timer.
func (c *Core) ProcessExpiredUnpaid() {
	if !c.expiryEnabled() {
		return
	}
	log := c.log.With(sl.Module("core.expired_unpaid"), slog.String("mode", c.expiry.Mode))
	orders, err := c.expiryRepo.UnpaidProformaOrders(c.expiry.PaymentCodes, c.expiry.AwaitingStatuses, c.expiry.PaidStatuses)
	if err != nil {
		log.With(sl.Err(err)).Error("unpaid proforma orders not read")
		return
	}
	queued, candidates := 0, 0
	for _, o := range orders {
		if expirySkip(o, c.expiry, c.site) != "" {
			continue
		}
		candidates++
		olog := log.With(
			slog.Int64("order_id", o.OrderID),
			slog.String("zoho_id", o.ZohoID),
			slog.Int("status", o.StatusID),
			slog.String("payment_code", o.PaymentCode),
			slog.String("proforma_mail_sent_at", o.ProformaSentAt.Format(time.DateTime)),
			slog.String("age", o.Age.Round(time.Hour).String()),
		)
		if c.expiry.DryRun() || c.dryRun {
			// Logged once per process: the tick repeats hourly and every line reaches the bot.
			if !c.expirySeen[o.OrderID] {
				c.expirySeen[o.OrderID] = true
				olog.Info("expired_unpaid candidate (dry-run, nothing queued)")
			}
			continue
		}
		if c.enqueueExpiredUnpaid(olog, o) {
			queued++
		}
	}
	log.With(
		slog.Int("checked", len(orders)),
		slog.Int("candidates", candidates),
		slog.Int("queued", queued),
	).Debug("expired_unpaid tick")
}

func (c *Core) enqueueExpiredUnpaid(log *slog.Logger, o sql.UnpaidProformaOrder) bool {
	if !c.notifyEnabled() {
		return false
	}
	key := expiredUnpaidKey(o.OrderID)
	status := c.site.StatusCanceled
	req := &entity.NotifyRequest{
		IdempotencyKey: key,
		OrderID:        o.OrderID,
		MailCode:       entity.MailExpiredUnpaid,
		OrderStatusID:  &status,
	}
	job, err := entity.NewNotifyJob(req, o.ZohoID, o.StatusID, time.Now())
	if err != nil {
		log.With(sl.Err(err)).Error("expired_unpaid not queued: invalid request")
		return false
	}
	inserted, err := c.notifyQueue.InsertNotifyJob(job)
	if err != nil {
		log.With(sl.Err(err)).Error("expired_unpaid not queued: notify queue unavailable")
		return false
	}
	if !inserted {
		// Already queued, sent, dropped or given up for this order: never again.
		return false
	}
	log.With(slog.Int("status_to", status)).Info("expired_unpaid queued for the shop")
	select {
	case c.notifyKick <- struct{}{}:
	default:
	}
	return true
}

// expiredUnpaidStale reports why a queued letter 5 must not go out any more, "" if it still must.
// It runs before every attempt: a payment a manager records while the job waits or retries moves
// the order out of the awaiting statuses, and the customer must not then be told it expired.
// A paid status in the order history drops it too, even if the order is back in an awaiting one.
func (c *Core) expiredUnpaidStale(job *entity.NotifyJob) string {
	if !c.expiryEnabled() || c.expiry.DryRun() {
		return "expired_unpaid timer is not on"
	}
	_, params, err := c.repo.OrderSearchId(job.OrderID)
	if err != nil || params == nil {
		return ""
	}
	if !c.expiry.Awaiting(params.StatusId) {
		return fmt.Sprintf("order moved to status %d, no longer awaiting payment", params.StatusId)
	}
	everPaid, err := c.expiryRepo.OrderEverInStatus(job.OrderID, c.expiry.PaidStatuses)
	if err != nil {
		// The letter cancels the order: unable to rule out a payment, it must not go out.
		return "order history not read: " + err.Error()
	}
	if everPaid {
		return "payment status seen in order history"
	}
	return ""
}

func (c *Core) startExpiredUnpaid() {
	if !c.expiryEnabled() {
		return
	}
	go func() {
		ticker := time.NewTicker(c.expiry.Interval)
		defer ticker.Stop()
		for {
			c.ProcessExpiredUnpaid()
			select {
			case <-c.stopCh:
				return
			case <-ticker.C:
			}
		}
	}()
}
