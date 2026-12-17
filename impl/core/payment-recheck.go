package core

import (
	"log/slog"
	"zohoclient/entity"
	"zohoclient/internal/lib/sl"
)

// paymentRecheckBacklog bounds the orders waiting for a re-read. A burst beyond it is dropped:
// the next webhook for the same order asks again.
const paymentRecheckBacklog = 64

type paymentRecheck struct {
	orderId int64
	zohoID  string
}

// startPaymentRecheck runs the worker that reads an order's Payments back from Zoho after each
// order webhook on a tranzzo shop.
//
// The payments webhook alone is not enough. A payment a manager raises in Zoho is moved to
// «Оплачено» by something that does not fire Zoho workflows, so the PaymentWebHook rule never
// reports it and wf_payment_* stays at «В процесі» (orders 200106, 200107; T45a0c307). The order
// itself does change — its status follows the payment — and that webhook does arrive, so it is the
// moment to look.
//
// The read runs here rather than in the request: it is a Zoho API call, and the router gives a
// webhook five seconds. Order relative to the order's own queue task does not matter, because the
// takeover event detectZohoPaymentTakeover enqueues is itself a task the module reads wf_payment_*
// on.
func (c *Core) startPaymentRecheck() {
	if !c.paymentRecheckEnabled() {
		return
	}
	go func() {
		for {
			select {
			case <-c.stopCh:
				return
			case r := <-c.paymentRechecks:
				c.recheckZohoPayments(r.orderId, r.zohoID)
			}
		}
	}()
}

func (c *Core) paymentRecheckEnabled() bool {
	return c.site.Payments && c.site.TranzzoPayments() && !c.dryRun
}

// queuePaymentRecheck asks the worker to re-read the order's Payments. It never blocks the
// webhook: with the backlog full the request is dropped and logged.
func (c *Core) queuePaymentRecheck(log *slog.Logger, orderId int64, zohoID string) {
	if !c.paymentRecheckEnabled() || c.paymentRechecks == nil {
		return
	}
	select {
	case c.paymentRechecks <- paymentRecheck{orderId: orderId, zohoID: zohoID}:
	default:
		log.Warn("payment recheck backlog full, Zoho payments not re-read for this webhook")
	}
}

// recheckZohoPayments reads the Sales Order's Payments from Zoho and treats the list exactly as a
// payments webhook carrying it: a payment raised in Zoho hands control over and has its state
// written back to wf_payment_*; a list of only our own payments changes nothing.
func (c *Core) recheckZohoPayments(orderId int64, zohoID string) {
	log := c.log.With(
		sl.Module("core.recheckZohoPayments"),
		slog.String("zoho_id", zohoID),
		slog.Int64("order_id", orderId),
	)

	payments, err := c.zoho.GetOrderPayments(zohoID)
	if err != nil {
		log.With(sl.Err(err)).Warn("read order payments from Zoho")
		return
	}
	if len(payments) == 0 {
		return
	}

	zohoPaymentId, err := c.repo.GetOrderZohoPaymentId(orderId)
	if err != nil {
		// Without our own id every payment would look foreign, and a false takeover is the one
		// mistake the module cannot undo.
		log.With(sl.Err(err)).Warn("get zoho_payment_id, payments not rechecked")
		return
	}

	c.detectZohoPaymentTakeover(log, orderId, zohoPaymentId, &entity.ApiPaymentUpdate{
		ZohoID:   zohoID,
		Payments: payments,
	})
}
