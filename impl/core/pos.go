package core

import (
	"log/slog"
	"zohoclient/entity"
	"zohoclient/internal/lib/sl"
)

// paymentForm resolves the «Форма оплати» picklist value from the order's payment_code. An unmapped
// code leaves the field empty, and is warned about only on a shop that configured the map.
func (c *Core) paymentForm(oc *entity.CheckoutParams) string {
	form, ok := c.site.PaymentForm(oc.PaymentCode)
	if !ok && c.site.PaymentFormsConfigured() {
		c.log.With(
			slog.Int64("order_id", oc.OrderId),
			slog.String("payment_code", oc.PaymentCode),
		).Warn("payment_code not in zoho.payment_forms, Форма оплати left empty")
	}
	return form
}

// fopLookup returns the FOPs lookup for a Tranzzo checkout id. A miss is nil with no error: the
// FOPs record is missing and retrying will not find it. An error means Zoho could not be asked, and
// the caller must not record the posId as sent, so the pending pass tries again.
func (c *Core) fopLookup(log *slog.Logger, posId string) (*entity.ZohoLookup, error) {
	if posId == "" {
		return nil, nil
	}

	c.fopsMu.Lock()
	id, ok := c.fops[posId]
	c.fopsMu.Unlock()
	if ok {
		return &entity.ZohoLookup{ID: id}, nil
	}

	id, err := c.zoho.FindFOPByCheckoutID(posId)
	if err != nil {
		log.With(slog.String("pos_id", posId), sl.Err(err)).Warn("FOP lookup failed")
		return nil, err
	}
	if id == "" {
		log.With(slog.String("pos_id", posId)).Warn("no FOP with this Tranzzo_checkout_id")
		return nil, nil
	}

	c.fopsMu.Lock()
	if c.fops == nil {
		c.fops = make(map[string]string)
	}
	c.fops[posId] = id
	c.fopsMu.Unlock()
	return &entity.ZohoLookup{ID: id}, nil
}

// ProcessPosUpdates writes posId and FOP onto Sales Orders that reached Zoho before ruleta assigned
// them a register — the register is requested only when the customer goes to pay.
func (c *Core) ProcessPosUpdates() {
	orders, err := c.repo.GetOrdersPendingPos()
	if err != nil {
		c.log.With(sl.Err(err)).Error("get orders pending pos")
		return
	}

	for _, o := range orders {
		log := c.log.With(
			slog.Int64("order_id", o.OrderId),
			slog.String("zoho_id", o.ZohoId),
			slog.String("pos_id", o.PosId),
		)

		fop, err := c.fopLookup(log, o.PosId)
		if err != nil {
			continue
		}
		pos := entity.ZohoOrderPos{PosID: o.PosId, FOP: fop}
		modifiedTime, err := c.zoho.UpdateOrderPos(o.ZohoId, pos)
		if err != nil {
			log.With(sl.Err(err)).Error("update Zoho order pos")
			continue
		}

		// Our own write comes back as a webhook; the stored time marks it as an echo.
		if t, ok := parseZohoTime(modifiedTime); ok {
			if err = c.repo.SetOrderZohoModifiedTime(o.OrderId, t); err != nil {
				log.With(sl.Err(err)).Warn("store zoho_modified_time failed")
			}
		}
		if err = c.repo.SetOrderZohoPosId(o.OrderId, o.PosId); err != nil {
			log.With(sl.Err(err)).Error("store zoho_pos_id")
			continue
		}

		log.With(slog.Bool("fop", fop != nil)).Info("order pos updated")
	}
}

// assignRegister asks ruleta to pin a register to an order that has none yet, so its posId can go
// out with the Sales Order whatever the payment method. A failure never holds the order back: it is
// sent without posId and ProcessRegisterAssignments asks again on the next pass. Dry-run skips it,
// since ruleta stamps the register onto the shop's order.
func (c *Core) assignRegister(log *slog.Logger, order *entity.CheckoutParams) {
	if c.registers == nil || !c.site.CashRegister || c.dryRun || order.PosID != "" {
		return
	}
	a, err := c.registers.AssignRegister(order.OrderId)
	if err != nil {
		c.reportAssignFailure(log, order.OrderId, err)
		return
	}
	c.clearAssignFailure(order.OrderId)
	order.PosID = a.Merchant
	log.With(
		slog.String("register_id", a.RegisterID),
		slog.String("register", a.Name),
		slog.String("payment_method", a.PaymentMethod),
		slog.String("pos_id", a.Merchant),
	).Debug("ruleta register assigned")
}

// ProcessRegisterAssignments retries the ruleta assignment for orders already in Zoho without a
// register. A success stamps oc_order.register_id, and ProcessPosUpdates then sends posId/FOP.
func (c *Core) ProcessRegisterAssignments() {
	if c.registers == nil {
		return
	}
	orders, err := c.repo.GetOrdersPendingRegister()
	if err != nil {
		c.log.With(sl.Err(err)).Error("get orders pending register")
		return
	}
	for _, o := range orders {
		log := c.log.With(slog.Int64("order_id", o.OrderId), slog.String("zoho_id", o.ZohoId))
		a, err := c.registers.AssignRegister(o.OrderId)
		if err != nil {
			c.reportAssignFailure(log, o.OrderId, err)
			continue
		}
		c.clearAssignFailure(o.OrderId)
		log.With(
			slog.String("register_id", a.RegisterID),
			slog.String("payment_method", a.PaymentMethod),
		).Info("ruleta register assigned after sync")
	}
}

// reportAssignFailure logs a ruleta failure at error level — which reaches the bot — the first time
// it is seen for an order, and at debug level while the same failure repeats on later passes.
func (c *Core) reportAssignFailure(log *slog.Logger, orderId int64, err error) {
	msg := err.Error()
	c.assignFailedMu.Lock()
	if c.assignFailed == nil {
		c.assignFailed = make(map[int64]string)
	}
	repeat := c.assignFailed[orderId] == msg
	c.assignFailed[orderId] = msg
	c.assignFailedMu.Unlock()

	log = log.With(sl.Err(err))
	if repeat {
		log.Debug("ruleta register assignment still failing")
		return
	}
	log.Error("ruleta register assignment failed, order goes to Zoho without posId; retried next pass")
}

func (c *Core) clearAssignFailure(orderId int64) {
	c.assignFailedMu.Lock()
	delete(c.assignFailed, orderId)
	c.assignFailedMu.Unlock()
}
