package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/database/sql"
	"zohoclient/internal/lib/sl"
)

// productFillBudget bounds the fill an inbound webhook runs on a product miss: Zoho's caller
// waits for the answer, so the fill is cut short rather than the webhook timing out.
const productFillBudget = 20 * time.Second

// productFillStats is what one fill pass did. Checked counts repository lookups; Skipped counts
// products left out because a recent lookup already found nothing for them.
type productFillStats struct {
	Candidates int
	Checked    int
	Filled     int
	NotFound   int
	Failed     int
	Skipped    int
}

func (s productFillStats) attrs() []any {
	return []any{
		slog.Int("candidates", s.Candidates),
		slog.Int("checked", s.Checked),
		slog.Int("filled", s.Filled),
		slog.Int("not_found", s.NotFound),
		slog.Int("failed", s.Failed),
		slog.Int("skipped", s.Skipped),
	}
}

// productFillOptions shapes one pass. A product whose last lookup found nothing less than
// skipMissesFor ago is skipped, unless its name is in first; names in first are also looked up
// before every other product.
type productFillOptions struct {
	skipMissesFor time.Duration
	first         map[string]bool
}

// fillProductZohoIDs stores the Zoho id of every shop product that has a 1C uid but no Zoho id,
// asking the product repository at most fillRate times a second. Only one pass runs at a time; a
// second caller waits for the first, as long as its ctx allows.
func (c *Core) fillProductZohoIDs(ctx context.Context, opts productFillOptions) (productFillStats, error) {
	var stats productFillStats
	select {
	case c.fillSem <- struct{}{}:
	case <-ctx.Done():
		return stats, ctx.Err()
	}
	defer func() { <-c.fillSem }()

	products, err := c.repo.ProductsWithoutZohoID()
	if err != nil {
		return stats, fmt.Errorf("list products without zoho_id: %w", err)
	}
	products = orderFillCandidates(products, opts.first)
	stats.Candidates = len(products)

	var gap time.Duration
	if c.fillRate > 0 {
		gap = time.Duration(float64(time.Second) / c.fillRate)
	}

	// Several products may share one uid; one lookup fills them all.
	seen := make(map[string]bool, len(products))
	for _, p := range products {
		if seen[p.UID] {
			continue
		}
		seen[p.UID] = true

		if opts.skipMissesFor > 0 && !opts.first[normalizeProductName(p.Name)] {
			if missed, ok := c.fillMisses[p.UID]; ok && time.Since(missed) < opts.skipMissesFor {
				stats.Skipped++
				continue
			}
		}

		if stats.Checked > 0 && gap > 0 {
			t := time.NewTimer(gap)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return stats, ctx.Err()
			}
		}
		stats.Checked++

		zohoID, err := c.prodRepo.GetProductZohoID(p.UID)
		switch {
		case errors.Is(err, entity.ErrProductNotInRepo):
			stats.NotFound++
			c.fillMisses[p.UID] = time.Now()
			c.log.With(
				slog.Int64("product_id", p.ID),
				slog.String("product_uid", p.UID),
				slog.String("product", p.Name),
			).Debug("product zoho_id fill: not in repository")
		case err != nil:
			stats.Failed++
			c.log.With(
				slog.String("product_uid", p.UID),
				sl.Err(err),
			).Debug("product zoho_id fill: lookup failed")
		default:
			if err := c.repo.UpdateProductZohoId(p.UID, zohoID); err != nil {
				stats.Failed++
				c.log.With(
					slog.String("product_uid", p.UID),
					slog.String("zoho_id", zohoID),
					sl.Err(err),
				).Warn("product zoho_id fill: store failed")
				continue
			}
			stats.Filled++
			delete(c.fillMisses, p.UID)
		}
	}
	return stats, nil
}

// orderFillCandidates moves the products named in first to the front, keeping the order otherwise.
func orderFillCandidates(products []sql.ProductWithoutZohoID, first map[string]bool) []sql.ProductWithoutZohoID {
	if len(first) == 0 {
		return products
	}
	ordered := make([]sql.ProductWithoutZohoID, 0, len(products))
	var rest []sql.ProductWithoutZohoID
	for _, p := range products {
		if first[normalizeProductName(p.Name)] {
			ordered = append(ordered, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(ordered, rest...)
}

func normalizeProductName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// startProductFill runs the fill at startup and then every fillInterval, until Stop.
func (c *Core) startProductFill() {
	if c.fillInterval <= 0 || c.prodRepo == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-c.stopCh
			cancel()
		}()

		ticker := time.NewTicker(c.fillInterval)
		defer ticker.Stop()
		for {
			started := time.Now()
			stats, err := c.fillProductZohoIDs(ctx, productFillOptions{})
			log := c.log.With(stats.attrs()...).With(slog.Duration("took", time.Since(started).Round(time.Second)))
			if err != nil && ctx.Err() == nil {
				log.With(sl.Err(err)).Error("product zoho_id fill failed")
			} else if err == nil {
				log.Info("product zoho_id fill done")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// applyWithProductFill runs the order transaction and, when it fails on a product no shop product
// carries the Zoho id of, fills the missing ids and runs it once more. The transaction rolls back
// on the miss, so the retry starts from the same state.
func (c *Core) applyWithProductFill(log *slog.Logger, tx sql.OrderUpdateTransaction, orderZohoID string) error {
	err := c.repo.UpdateOrderWithTransaction(tx)
	var missing *entity.ProductNotFoundError
	if !errors.As(err, &missing) || c.prodRepo == nil {
		return err
	}

	// The webhook carries ids only; the Sales Order has the names, which both put the likely
	// product first in the fill and name it in the error.
	names := c.zohoProductNames(log, orderZohoID)
	first := make(map[string]bool, len(names))
	for _, n := range names {
		first[normalizeProductName(n)] = true
	}

	ctx, cancel := context.WithTimeout(context.Background(), productFillBudget)
	defer cancel()
	stats, fillErr := c.fillProductZohoIDs(ctx, productFillOptions{skipMissesFor: c.fillInterval, first: first})
	fillLog := log.With(stats.attrs()...).With(slog.String("missing_zoho_id", missing.ZohoID))
	if fillErr != nil {
		fillLog = fillLog.With(sl.Err(fillErr))
	}
	fillLog.Info("order update hit a product without zoho_id, filled and retrying")

	err = c.repo.UpdateOrderWithTransaction(tx)
	if errors.As(err, &missing) {
		name := names[missing.ZohoID]
		if name == "" {
			name = "?"
		}
		return fmt.Errorf("product %q (zoho_id %s) not found in the shop: no product carries this Zoho id "+
			"and the product repository returned none for this site: %w", name, missing.ZohoID, err)
	}
	return err
}

// zohoProductNames reads the Sales Order's subform for product names by Zoho product id. Failing
// to read it only costs the names.
func (c *Core) zohoProductNames(log *slog.Logger, orderZohoID string) map[string]string {
	names := make(map[string]string)
	if c.zoho == nil || orderZohoID == "" {
		return names
	}
	record, err := c.zoho.GetOrder(orderZohoID)
	if err != nil {
		log.With(sl.Err(err)).Warn("read sales order for product names")
		return names
	}
	for _, row := range record.OrderedItems {
		if row.Product.ID != "" && row.Product.Name != "" {
			names[row.Product.ID] = row.Product.Name
		}
	}
	return names
}
