package core

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/database/sql"
	"zohoclient/internal/lib/sl"
)

func (c *Core) UpdateOrder(orderDetails *entity.ApiOrder) error {
	// zoho_id is the only correlation available until we resolve the OpenCart
	// order_id — attach it to the base log so pre-resolution messages aren't orphan.
	log := c.log.With(
		sl.Module("core.UpdateOrder"),
		slog.String("zoho_id", orderDetails.ZohoID),
	)

	if orderDetails.ZohoID == "" {
		return fmt.Errorf("zoho_id is required")
	}

	// Retry logic to handle race condition: webhook may arrive before zoho_id is saved to database.
	// Under dry-run there is no such race - the zoho_id is never written at all - so retrying only
	// spends the request's timeout budget on a lookup that cannot start succeeding.
	maxRetries := 5
	const retryDelay = 200 * time.Millisecond
	if c.dryRun {
		maxRetries = 1
	}

	var orderId int64
	var orderParams *entity.CheckoutParams
	var err error

	for attempt := 0; attempt < maxRetries; attempt++ {
		orderId, orderParams, err = c.repo.OrderSearchByZohoId(orderDetails.ZohoID)
		if err == nil {
			break
		}
		if attempt < maxRetries-1 {
			log.With(slog.Int("attempt", attempt+1)).Debug("order not found, retrying...")
			time.Sleep(retryDelay)
		}
	}
	if err != nil {
		// A dry-run instance records no zoho_id, so every webhook for an order it "synced" finds
		// nothing - that is the mode working as intended, not a fault. Report it and answer the
		// caller normally; a real lookup failure (the database itself) still errors.
		if c.dryRun && errors.Is(err, sql.ErrOrderNotFound) {
			log.Warn("DRY RUN: no order carries this zoho_id, nothing to update")
			return nil
		}
		// Deliberately not logged here. The caller reports every failure of this method, and a
		// line at each level turns one condition into two entries that have to be read together
		// to learn nothing more than either says alone. The sentinel is passed through with %w so
		// the handler can still tell a missing order from a database that cannot answer.
		if errors.Is(err, sql.ErrOrderNotFound) {
			return fmt.Errorf("no order carries zoho_id %s after %d attempts: %w",
				orderDetails.ZohoID, maxRetries, err)
		}
		return fmt.Errorf("order lookup failed after %d attempts: %w", maxRetries, err)
	}

	// Zoho holds the order in the currency it was placed in; OpenCart stores the base currency.
	currencyRate := orderParams.ConversionRate()

	// order_id known from here on — add it to the base log so every downstream
	// message (errors, diff, suppression) is correlated.
	log = log.With(slog.Int64("order_id", orderId))

	// Echo suppression: compare the payload's Modified_Time against the value we
	// stored after our own last write to Zoho. If the payload is older or equal,
	// this is our own write coming back as a webhook — skip it. Missing/unparseable
	// payload timestamps fall through (we have no way to dedupe and must apply).
	incomingModified, hasIncoming := parseZohoTime(orderDetails.ModifiedTime)
	if hasIncoming {
		storedModified, err := c.repo.GetOrderZohoModifiedTime(orderId)
		if err != nil {
			log.With(sl.Err(err)).Error("failed to get zoho_modified_time")
			return fmt.Errorf("failed to get zoho_modified_time: %w", err)
		}
		if !storedModified.IsZero() && !incomingModified.After(storedModified) {
			log.With(
				slog.Time("incoming", incomingModified),
				slog.Time("stored", storedModified),
			).Debug("skipping echo webhook")
			return nil
		}
	} else {
		// Investigating: see how often inbound payloads arrive without a usable
		// Modified_Time. Log the raw value so we can tell "field absent" from
		// "field present but unparseable", and the stored value for context.
		storedModified, getErr := c.repo.GetOrderZohoModifiedTime(orderId)
		log.With(
			slog.String("raw_modified_time", orderDetails.ModifiedTime),
			slog.Time("stored", storedModified),
			slog.Bool("stored_present", !storedModified.IsZero()),
			slog.Any("stored_err", getErr),
		).Debug("inbound payload has no usable Modified_Time, echo suppression bypassed")
	}

	// Snapshot current items + status + total so we can report what the webhook
	// actually changed once the transaction commits.
	previousItems, err := c.repo.GetOrderProductsSummary(orderId)
	if err != nil {
		log.With(sl.Err(err)).Error("failed to load current items")
		return fmt.Errorf("failed to load current items: %w", err)
	}
	previousStatusId := orderParams.StatusId
	previousTotal := orderParams.Total

	// Resolve the new status, but defer the write to the transaction so a TX failure
	// can't leave the order with a new status and stale items.
	newStatusId := previousStatusId
	// A status that arrived but did not resolve is not forwarded to the shop's payment module
	// either. The module matches the status as text against its own capture/cancel lists, which
	// are configured independently of zoho.order_status_map, so a phrase missing here but present
	// there would move money on a status this service could not even place. The order stays where
	// it was; so does the payment.
	statusResolved := true
	if orderDetails.Status != "" {
		statusId := c.GetStatusIdByName(orderDetails.Status)
		if statusId > 0 {
			log = log.With(slog.Int("status_id", statusId))
			newStatusId = statusId
		} else {
			statusResolved = false
			log.With(slog.String("status", orderDetails.Status)).
				Warn("unknown status name from Zoho, keeping current and not telling the shop")
		}
	}

	// A status change that carries a customer letter is applied by the shop's api/notify, which
	// changes the status and sends the letter in one request; every other one is written directly.
	var mail *entity.NotifyRequest
	if statusResolved && orderDetails.Status != "" {
		var modified time.Time
		if hasIncoming {
			modified = incomingModified
		}
		mail = c.planNotify(log, orderDetails, orderId, orderParams, previousStatusId, newStatusId, modified)
	}
	if mail != nil {
		log = log.With(slog.String("mail_code", mail.MailCode))
		if r := orderDetails.Reason(); r != "" && mail.MailCode == entity.MailRejected {
			log = log.With(slog.String("decline_reason", r))
		}
	}

	// The order's VAT rate (decimal, e.g. 0.23 for 23% VAT).
	taxRate := orderParams.VatRate()

	// Dedupe by ZohoID first: Zoho subforms can carry the same product on multiple lines
	// (split discounts, free gifts). Without merging, each line would become a separate
	// order_product row pointing at the same product_id.
	mergedItems := mergeItemsByZohoID(orderDetails.OrderedItems)
	baseItems, baseGrandTotal := inBaseCurrency(mergedItems, orderDetails.GrandTotal, currencyRate)

	// Zoho pings us on every status change, and the subform is usually untouched. Rewriting the
	// items and totals on such a webhook would restate figures nobody changed — and on an order
	// that predates the OpenCart VAT fix (docs/OPENCART_VAT_BUG_RU.md) it would silently rewrite
	// its tax and coupon rows into their lawful equivalents, altering numbers that may already
	// have been declared. So when the subform still matches what OpenCart holds, move the status
	// and touch nothing else.
	if itemsUnchanged(mergedItems, orderParams, c.shippingItemZohoId) {
		// Leaving the totals alone is the right call, but it is not the same as nothing having
		// changed: itemsUnchanged compares products and quantities only, so Zoho repricing those
		// same lines (a manager editing DiscountP or List_Price, a workflow reapplying a discount
		// rule) passes as "unchanged" here. Neither side will ever reconcile that, so the order
		// silently ends up worth two different amounts in two systems. Report it.
		// Compared in the order's currency, the one both the tolerance and Zoho's figure are in.
		ocTotal := orderParams.Total * currencyRate
		if diff, diverged := totalsDiverged(ocTotal, orderDetails.GrandTotal); diverged {
			log.With(
				slog.Float64("oc_total", round2(ocTotal)),
				slog.Float64("zoho_total", round2(orderDetails.GrandTotal)),
				slog.Float64("diff", round2(diff)),
				slog.String("currency", orderParams.Currency),
			).Warn("Zoho grand total diverges from OpenCart while items are unchanged; totals left untouched")
		}
		// Dry run stops here: the webhook was received, the order resolved and the payload
		// compared against what OpenCart holds, but nothing is written back to the shop.
		if c.dryRun {
			log.With(
				slog.Int("status_from", previousStatusId),
				slog.Int("status_to", newStatusId),
				slog.Bool("letter", mail != nil),
			).Warn("DRY RUN: order update not applied (status only, items and totals untouched)")
			return nil
		}

		queued := mail != nil && c.enqueueNotify(log, mail, orderDetails.ZohoID, previousStatusId)
		if !queued && newStatusId != previousStatusId {
			if err := c.repo.ChangeOrderStatus(orderId, int64(newStatusId), "Updated via API"); err != nil {
				log.With(sl.Err(err)).Error("failed to update order status")
				return fmt.Errorf("failed to update order status: %w", err)
			}
		}
		if statusResolved && orderDetails.Status != "" {
			c.supersedeNotify(log, orderId, newStatusId)
		}
		if hasIncoming {
			if err := c.repo.SetOrderZohoModifiedTime(orderId, incomingModified); err != nil {
				log.With(sl.Err(err)).Warn("store zoho_modified_time failed")
			}
		}
		c.saveOrderVersionToMongo(orderId, orderDetails)
		// The shop's payment module is told the status even though the basket did not move: a
		// status is exactly what it acts on, and this path carries every plain status change a
		// manager makes — including the cancellation that must release a hold. The sum sent is
		// OpenCart's own total, which this path deliberately left untouched.
		if statusResolved {
			c.notifyTranzzo(log, orderId,
				c.tranzzoOrderEvent(newStatusId, orderDetails.Status, orderDetails.ZohoID, orderParams.Total))
		}
		c.queuePaymentRecheck(log, orderId, orderDetails.ZohoID)
		log.With(
			slog.Int("status_from", previousStatusId),
			slog.Int("status_to", newStatusId),
		).Info("order update applied (status only, items and totals untouched)")
		return nil
	}

	// Reconstruct OpenCart's order_total rows and per-line product data from the payload.
	totals := c.computeReverseTotals(baseItems, baseGrandTotal, orderParams)

	// Execute entire update in a single transaction
	txData := sql.OrderUpdateTransaction{
		OrderID:    orderId,
		Items:      totals.Products,
		OrderTotal: totals.Total,
		Totals: sql.OrderTotalsData{
			SubTotal: totals.ItemsTotal,
			Tax:      totals.Tax,
			Discount: totals.Discount,
			Shipping: totals.Shipping,
			Total:    totals.Total,
			Coupon:   totals.Coupon,
		},
		NewStatusID:   int64(newStatusId),
		StatusComment: "Updated via API",
	}
	// The shop applies the status together with the letter, so the transaction leaves it alone (0,
	// not the previous id: the worker may already have moved it). Queued before the commit so a
	// queue failure still leaves the status to the transaction.
	if mail != nil && !c.dryRun && c.enqueueNotify(log, mail, orderDetails.ZohoID, previousStatusId) {
		txData.NewStatusID = 0
	}

	// Dry run stops here: the reverse totals are computed and reported so the arithmetic can be
	// checked against a live shop, but the transaction is never executed - no status change, no
	// item replacement, no total rewrite, and no zoho_modified_time to hide the next webhook.
	if c.dryRun {
		c.reportDryRunUpdate(log, previousItems, mergedItems, previousStatusId, newStatusId,
			previousTotal, currencyRate, orderParams.Currency, totals)
		return nil
	}

	err = c.applyWithProductFill(log, txData, orderDetails.ZohoID)
	if err != nil {
		log.With(sl.Err(err)).Error("failed to update order")
		return fmt.Errorf("failed to update order: %w", err)
	}
	if statusResolved && orderDetails.Status != "" {
		c.supersedeNotify(log, orderId, newStatusId)
	}

	// Record the version we just applied so a future echo for this same change is
	// recognised and suppressed. Failure is non-fatal — worst case the next echo
	// triggers an idempotent reload.
	if hasIncoming {
		if err := c.repo.SetOrderZohoModifiedTime(orderId, incomingModified); err != nil {
			log.With(sl.Err(err)).Warn("store zoho_modified_time failed")
		}
	}

	// Audit what the webhook actually changed.
	newTotal := float64(totals.Total) / 100
	logOrderDiff(log, previousItems, mergedItems, c.shippingItemZohoId,
		previousStatusId, newStatusId,
		previousTotal*currencyRate, newTotal*currencyRate, orderParams.Currency, false)

	// Save order version to MongoDB
	c.saveOrderVersionToMongo(orderId, orderDetails)

	// Tell the shop's payment module, now that the corrected order is committed: it decides what
	// to charge from the order's own basket, so it has to read the new one. newTotal is the
	// figure in the shop's currency, which is what the module's sumToMinor expects.
	if statusResolved {
		c.notifyTranzzo(log, orderId,
			c.tranzzoOrderEvent(newStatusId, orderDetails.Status, orderDetails.ZohoID, newTotal))
	}
	c.queuePaymentRecheck(log, orderId, orderDetails.ZohoID)

	log.With(
		slog.String("sub_total", fmtCents(totals.ItemsTotal)),
		slog.String("shipping", fmtCents(totals.Shipping)),
		slog.String("discount", fmtCents(totals.Discount)),
		slog.String("coupon", fmtCents(totals.Coupon)),
		slog.String("tax_total", fmtCents(totals.Tax)),
		slog.Float64("tax_rate", round4(taxRate)),
		slog.String("total", fmtCents(totals.Total)),
		slog.String("zoho_total", fmtCents(int64(math.Round(orderDetails.GrandTotal*100)))),
	).Debug("order updated")

	return nil
}

// reportDryRunUpdate logs what an inbound webhook would have written to OpenCart. It mirrors the
// applied path exactly - the same diff at info level, the same order_total breakdown at debug -
// so a dry-run log can be read against a live one.
func (c *Core) reportDryRunUpdate(
	log *slog.Logger,
	previousItems []sql.OrderProductSummary,
	incoming []entity.ApiOrderedItem,
	previousStatusId, newStatusId int,
	previousTotal, currencyRate float64,
	currency string,
	totals reverseTotals,
) {
	newTotal := float64(totals.Total) / 100
	logOrderDiff(log, previousItems, incoming, c.shippingItemZohoId,
		previousStatusId, newStatusId,
		previousTotal*currencyRate, newTotal*currencyRate, currency, true)

	log.With(
		slog.String("sub_total", fmtCents(totals.ItemsTotal)),
		slog.String("shipping", fmtCents(totals.Shipping)),
		slog.String("discount", fmtCents(totals.Discount)),
		slog.String("coupon", fmtCents(totals.Coupon)),
		slog.String("tax_total", fmtCents(totals.Tax)),
		slog.String("total", fmtCents(totals.Total)),
		slog.Int("items", len(totals.Products)),
	).Debug("DRY RUN: order_total rows that would have been written")
}

// reverseTotals is the OpenCart order_total breakdown (in cents) plus the per-line
// order_product rows reconstructed from a Zoho reverse-sync payload. Discount and Coupon
// follow OpenCart's negative-sign convention.
type reverseTotals struct {
	Products   []sql.OrderProductData
	ItemsTotal int64 // sub_total
	Shipping   int64
	Tax        int64
	Discount   int64 // post-tax discount, negative
	Coupon     int64 // pre-tax coupon, negative
	Total      int64
}

// computeReverseTotals rebuilds OpenCart's order_total rows and order_product data from a Zoho
// reverse-sync payload. items must already be deduped by ZohoID; oc is the order as OpenCart
// currently holds it, used to recover information the payload cannot carry.
//
// Zoho derives its grand total as Sub_Total x (1 + VAT%) + the non-taxable lines, where
// Sub_Total is the sum of the taxable subform line totals (which Zoho recomputes itself from
// ListPrice and DiscountP — the Total we send is ignored). Shipping is the non-taxable line and
// is untaxed on both sides. Since every at-sale reduction lowers the VAT base, the whole
// reduction is carried in the lines and nothing is hidden at order level:
//
//	itemsTotal = sum(qty x price actually paid)      -> order_total.sub_total
//	netLines   = sum(product line totals Zoho recomputed)
//	tax        = netLines x rate                     -> VAT sits on the discounted product lines
//	reduction  = itemsTotal + shipping + tax - grandTotal
//
// reduction is derived from the other rows rather than measured, so the rows always sum to the
// grand total and OpenCart stays internally consistent even after a manager edits the subform.
// The payload cannot say how that reduction divides between the coupon and discount rows, so
// the split comes from the order's stored totals.
func (c *Core) computeReverseTotals(items []entity.ApiOrderedItem, grandTotalFloat float64, oc *entity.CheckoutParams) reverseTotals {
	rate := oc.VatRate()

	// Zoho's ListPrice may be the catalogue (master) price, while OpenCart's sub_total is built
	// from the price actually paid. Recover the paid price per product from the stored order.
	paidPrices := make(map[string]float64, len(oc.LineItems))
	for _, li := range oc.LineItems {
		if li != nil && li.ZohoId != "" && li.Price > 0 {
			paidPrices[li.ZohoId] = li.Price
		}
	}

	var itemsTotalF, netProductsF, shippingF float64
	products := make([]sql.OrderProductData, 0, len(items))
	for _, item := range items {
		if item.ZohoID == c.shippingItemZohoId {
			// The line total, not the unit price: it is the amount the non-taxable line
			// contributes to Zoho's grand total, so the order_total rows still reconcile if a
			// manager discounts the carriage or splits it across several lines.
			shippingF += item.Total
			continue
		}

		// A product added by the manager in Zoho has no OpenCart counterpart: fall back to the
		// list price it arrived with.
		paidUnit, ok := paidPrices[item.ZohoID]
		if !ok {
			paidUnit = item.Price
		}

		lineTotal := paidUnit * float64(item.Quantity)
		itemsTotalF += lineTotal
		netProductsF += item.Total

		products = append(products, sql.OrderProductData{
			ZohoID:       item.ZohoID,
			Quantity:     item.Quantity,
			PriceInCents: cents(paidUnit),
			TotalInCents: cents(lineTotal),
			TaxInCents:   cents(paidUnit * rate),
		})
	}

	grandTotal := cents(grandTotalFloat)
	itemsTotal := cents(itemsTotalF)
	shipping := cents(shippingF)
	taxTotal := cents(netProductsF * rate)

	// Everything the lines gave up. Derived so the rows always sum to the grand total; a
	// non-positive result means there was no reduction, and any remainder folds into tax so the
	// rows stay exact.
	reduction := itemsTotal + shipping + taxTotal - grandTotal
	// Rounding slack: the payload is in cents of the order's currency, and one of those is
	// several base cents when the order was placed in a stronger currency (1 EUR cent ≈ 4 grosz).
	slack := max(int64(math.Ceil(1/oc.ConversionRate())), 1)
	if reduction <= slack {
		reduction = 0
		taxTotal = grandTotal - itemsTotal - shipping
	}

	coupon, discount := c.splitReductions(oc, reduction)

	return reverseTotals{
		Products:   products,
		ItemsTotal: itemsTotal,
		Shipping:   shipping,
		Tax:        taxTotal,
		Discount:   discount,
		Coupon:     coupon,
		Total:      grandTotal,
	}
}

// inBaseCurrency converts the amounts of a Zoho payload, which are in the order's currency, into
// the shop's base currency OpenCart stores — the inverse of CheckoutParams.InOrderCurrency. rate is
// oc_order.currency_value. A base-currency order (rate 1) comes back untouched.
func inBaseCurrency(items []entity.ApiOrderedItem, grandTotal, rate float64) ([]entity.ApiOrderedItem, float64) {
	if rate == 1 {
		return items, grandTotal
	}
	converted := make([]entity.ApiOrderedItem, len(items))
	for i, it := range items {
		it.Price /= rate
		it.Total /= rate
		converted[i] = it
	}
	return converted, grandTotal / rate
}

// itemsUnchanged reports whether the Zoho subform still matches the products OpenCart holds:
// the same zoho_ids in the same quantities. The shipping pseudo-product is ignored on both
// sides — it is not an OpenCart order_product, it rides in the shipping order_total row.
func itemsUnchanged(items []entity.ApiOrderedItem, oc *entity.CheckoutParams, shippingZohoID string) bool {
	stored := make(map[string]int, len(oc.LineItems))
	for _, li := range oc.LineItems {
		if li == nil || li.ZohoId == "" || li.ZohoId == shippingZohoID {
			continue
		}
		stored[li.ZohoId] += int(li.Qty)
	}

	seen := 0
	for _, it := range items {
		if it.ZohoID == shippingZohoID {
			continue
		}
		if stored[it.ZohoID] != it.Quantity {
			return false
		}
		seen++
	}
	return seen == len(stored)
}

const (
	// totalsDivergenceFloor is the smallest gap worth reporting, in order currency. Below this a
	// difference cannot be anything but rounding, whatever the order's size.
	totalsDivergenceFloor = 1.0
	// totalsDivergenceRate scales the tolerance with the order so long subforms, where the drift
	// accumulates line by line, are not reported over and over.
	totalsDivergenceRate = 0.001
)

// totalsDiverged reports whether Zoho's grand total has moved away from the total OpenCart holds
// by more than per-line rounding can account for. Zoho recomputes its grand total from List_Price
// and DiscountP values it stores to 2 decimals, so a few groszy of drift across a long subform is
// expected and meaningless; past max(1.00, 0.1% of the order) the money itself has changed.
// Returns the signed difference (Zoho minus OpenCart) and whether it exceeds the tolerance.
// A payload carrying no usable grand total never diverges — there is nothing to compare against.
func totalsDiverged(ocTotal, zohoTotal float64) (float64, bool) {
	if ocTotal <= 0 || zohoTotal <= 0 {
		return 0, false
	}
	diff := zohoTotal - ocTotal
	tolerance := math.Max(totalsDivergenceFloor, ocTotal*totalsDivergenceRate)
	return diff, math.Abs(diff) > tolerance
}

// splitReductions divides the reduction recovered from a Zoho payload between OpenCart's coupon
// and discount rows (both stored negative). The lines carry the two blended into one figure and
// the payload cannot separate them, so when an order has both they are split in the same
// proportion the stored order used.
func (c *Core) splitReductions(oc *entity.CheckoutParams, reduction int64) (coupon, discount int64) {
	couponAmt := math.Abs(oc.Coupon)
	discountAmt := math.Abs(oc.Discount)

	switch {
	case reduction <= 0 || couponAmt+discountAmt == 0:
		return 0, 0
	case discountAmt == 0:
		return -reduction, 0
	case couponAmt == 0:
		return 0, -reduction
	default:
		share := couponAmt / (couponAmt + discountAmt)
		couponPart := int64(math.Round(float64(reduction) * share))
		return -couponPart, -(reduction - couponPart)
	}
}

// cents converts a currency amount to integer cents.
func cents(v float64) int64 {
	return int64(math.Round(v * 100))
}

// parseZohoTime parses a Zoho CRM datetime string. Zoho returns RFC3339 timestamps
// (e.g. "2024-01-15T10:30:00+02:00"); a few legacy callers also emit the variant
// without seconds. Returns the parsed time in UTC and a bool indicating success.
func parseZohoTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// mergeItemsByZohoID collapses items sharing a ZohoID into a single line.
// Quantity and Total are summed; Price is recomputed from the combined Total/Quantity
// so downstream paid-unit math stays consistent (falls back to the first seen Price
// when Quantity is zero).
func mergeItemsByZohoID(items []entity.ApiOrderedItem) []entity.ApiOrderedItem {
	merged := make([]entity.ApiOrderedItem, 0, len(items))
	index := make(map[string]int, len(items))

	for _, item := range items {
		if pos, ok := index[item.ZohoID]; ok {
			merged[pos].Quantity += item.Quantity
			merged[pos].Total += item.Total
			if merged[pos].Quantity > 0 {
				merged[pos].Price = merged[pos].Total / float64(merged[pos].Quantity)
			}
			continue
		}
		index[item.ZohoID] = len(merged)
		merged = append(merged, item)
	}

	return merged
}

// itemDiffEntry is one aggregated line used for before/after comparison.
type itemDiffEntry struct {
	Name     string
	Quantity int
}

// logOrderDiff emits a single Info log describing what the webhook changed:
// status (if any), grand total (if changed), and items added/removed/changed.
// The shipping pseudo-product is excluded from item diffs.
func logOrderDiff(
	log *slog.Logger,
	previous []sql.OrderProductSummary,
	incoming []entity.ApiOrderedItem,
	shippingZohoID string,
	previousStatusId, newStatusId int,
	previousTotal, newTotal float64,
	currency string,
	dryRun bool,
) {
	// Same diff either way; only the verdict differs.
	outcome := "order update applied"
	if dryRun {
		outcome = "DRY RUN: order update not applied"
	}

	prevMap := make(map[string]itemDiffEntry, len(previous))
	for _, it := range previous {
		if shippingZohoID != "" && it.ZohoID == shippingZohoID {
			continue
		}
		key := it.ZohoID
		if key == "" {
			// Unmapped products are still worth surfacing; fall back to the name
			// so they aren't all collapsed into one bucket.
			key = "name:" + it.Name
		}
		e := prevMap[key]
		e.Name = it.Name
		e.Quantity += it.Quantity
		prevMap[key] = e
	}

	newMap := make(map[string]itemDiffEntry, len(incoming))
	for _, it := range incoming {
		if shippingZohoID != "" && it.ZohoID == shippingZohoID {
			continue
		}
		e := newMap[it.ZohoID]
		e.Quantity += it.Quantity
		newMap[it.ZohoID] = e
	}

	var added, removed, changed []string
	for zid, n := range newMap {
		o, ok := prevMap[zid]
		if !ok {
			added = append(added, fmt.Sprintf("%s x%d", zid, n.Quantity))
			continue
		}
		if o.Quantity != n.Quantity {
			label := zid
			if o.Name != "" {
				label = fmt.Sprintf("%s (%s)", o.Name, zid)
			}
			changed = append(changed, fmt.Sprintf("%s %d→%d", label, o.Quantity, n.Quantity))
		}
	}
	for zid, o := range prevMap {
		if _, ok := newMap[zid]; ok {
			continue
		}
		label := zid
		if o.Name != "" {
			label = fmt.Sprintf("%s (%s)", o.Name, zid)
		}
		removed = append(removed, fmt.Sprintf("%s x%d", label, o.Quantity))
	}

	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)

	totalDelta := newTotal - previousTotal
	totalChanged := math.Abs(totalDelta) >= 0.005 // ignore sub-cent float jitter
	statusChanged := previousStatusId != newStatusId

	if !totalChanged && !statusChanged && len(added) == 0 && len(removed) == 0 && len(changed) == 0 {
		log.Info(outcome + " (no observable changes)")
		return
	}

	attrs := []any{}
	if statusChanged {
		attrs = append(attrs,
			slog.Int("status_from", previousStatusId),
			slog.Int("status_to", newStatusId),
		)
	}
	if totalChanged {
		attrs = append(attrs,
			slog.String("total_from", fmt.Sprintf("%.2f %s", previousTotal, currency)),
			slog.String("total_to", fmt.Sprintf("%.2f %s", newTotal, currency)),
			slog.String("total_delta", fmt.Sprintf("%+.2f %s", totalDelta, currency)),
		)
	}
	if len(added) > 0 {
		attrs = append(attrs, slog.String("products_added", strings.Join(added, ", ")))
	}
	if len(removed) > 0 {
		attrs = append(attrs, slog.String("products_removed", strings.Join(removed, ", ")))
	}
	if len(changed) > 0 {
		attrs = append(attrs, slog.String("products_changed", strings.Join(changed, ", ")))
	}

	log.With(attrs...).Info(outcome)
}
