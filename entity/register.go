package entity

// RegisterAssignment is the cash register ruleta pinned to an order, as POST
// /v1/orders/{order_id}/register returns it. It carries no payment credentials.
type RegisterAssignment struct {
	OrderID       int64  `json:"order_id"`
	RegisterID    string `json:"register_id"`
	Name          string `json:"name"`
	Merchant      string `json:"merchant"`
	PaymentMethod string `json:"payment_method"`
}
