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
