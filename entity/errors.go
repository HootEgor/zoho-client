package entity

import "errors"

// ErrOrderNotFound is returned when a lookup found no such order, as opposed to failing to ask.
//
// It lives here rather than in the database package so the HTTP handlers can tell the two apart
// without importing that package: a webhook for an order this instance does not carry is an
// ordinary outcome — the other shop's order, or one never synced — while a database that cannot
// answer is a fault, and they do not belong at the same log level.
var ErrOrderNotFound = errors.New("order not found")

// ErrProductNotInRepo is returned by the product repository when it holds no Zoho product id for
// a uid on this site, as opposed to failing to answer.
var ErrProductNotInRepo = errors.New("product not in repository")

// ProductNotFoundError is returned when an order line names a Zoho product id that no shop product
// carries in oc_product.zoho_id. The ids are filled lazily, so the usual cause is a product never
// ordered on the site rather than one missing from it.
type ProductNotFoundError struct {
	ZohoID string
}

func (e *ProductNotFoundError) Error() string {
	return "product not found in database (zoho_id: " + e.ZohoID + ")"
}
