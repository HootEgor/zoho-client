package services

import (
	"encoding/json"
	"strings"
	"testing"
	"zohoclient/entity"
)

// The update payload carries the new rows followed by a delete for each row the order held.
func TestReplacingRows(t *testing.T) {
	tests := []struct {
		name  string
		stale []string
		want  string
	}{
		{"no stale rows", nil,
			`[{"DiscountP":0,"GetDiscount":0,"List_Price":8.8513,"Product_Name":{"id":"739178000000000001","name":""},"Quantity":2,"Total":17.7026}]`},
		{"stale rows deleted", []string{"739178000073293400", "739178000073293401"},
			`[{"DiscountP":0,"GetDiscount":0,"List_Price":8.8513,"Product_Name":{"id":"739178000000000001","name":""},"Quantity":2,"Total":17.7026},` +
				`{"_delete":null,"id":"739178000073293400"},{"_delete":null,"id":"739178000073293401"}]`},
	}
	order := entity.ZohoOrder{
		Subject:  "Order #18313",
		Currency: "EUR",
		OrderedItems: []entity.OrderedItem{{
			Product:   entity.ZohoProduct{ID: "739178000000000001"},
			Quantity:  2,
			ListPrice: 8.8513,
			Total:     17.7026,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := replacingRows(order, tt.stale)
			if err != nil {
				t.Fatalf("replacingRows() error = %v", err)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := string(raw)
			if !strings.Contains(got, `"Ordered_Items":`+tt.want) {
				t.Errorf("Ordered_Items not as expected:\n%s\nwant %s", got, tt.want)
			}
			if strings.Contains(got, `"Status"`) {
				t.Errorf("empty Status sent: %s", got)
			}
			if !strings.Contains(got, `"Subject":"Order #18313"`) || !strings.Contains(got, `"Currency":"EUR"`) {
				t.Errorf("order fields lost: %s", got)
			}
		})
	}
}

// Search answers in no defined order; the list must come back oldest first, because the live
// payment is picked as the last unsettled one. The records are order 200107's (T45a0c307).
func TestDecodeOrderPayments_OldestFirst(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"739178000076999943","Name":"Payments #order-739178000076991192","Status":"Оплачено","Sum":7857,"Currency":"UAH","Created_Time":"2026-12-16T13:23:51+02:00"},
		{"id":"739178000076963283","Name":"Payment #200107","Status":"Скасовано","Sum":7965.45,"Currency":"UAH","Created_Time":"2026-12-15T22:50:50+02:00"},
		{"id":"739178000076999753","Name":"Payments #order-739178000076991192","Status":"Скасовано","Sum":7857,"Currency":"UAH","Created_Time":"2026-12-16T11:12:52+02:00"},
		{"id":"739178000076999300","Name":"Payments #order-739178000076991192","Status":"Скасовано","Sum":7965.45,"Currency":"UAH","Created_Time":"2026-12-16T09:47:21+02:00"}
	]}`)

	got, err := decodeOrderPayments(body, "739178000076991192")
	if err != nil {
		t.Fatalf("decodeOrderPayments() error = %v", err)
	}
	want := []string{"739178000076963283", "739178000076999300", "739178000076999753", "739178000076999943"}
	if len(got) != len(want) {
		t.Fatalf("got %d payments, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i].ZohoID != id {
			t.Errorf("payment %d = %s, want %s", i, got[i].ZohoID, id)
		}
		if got[i].OrderID != "739178000076991192" {
			t.Errorf("payment %d order_id = %q", i, got[i].OrderID)
		}
	}
	if last := got[3]; last.Status != "Оплачено" || last.Sum != 7857 {
		t.Errorf("last payment = %+v", last)
	}
}

// Within one second the id decides, compared as a number.
func TestDecodeOrderPayments_SameSecondOrderedById(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"739178000076999944","Created_Time":"2026-12-16T13:23:51+02:00"},
		{"id":"99","Created_Time":"2026-12-16T13:23:51+02:00"},
		{"id":"739178000076999943","Created_Time":"2026-12-16T13:23:51+02:00"}
	]}`)
	got, err := decodeOrderPayments(body, "1")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{got[0].ZohoID, got[1].ZohoID, got[2].ZohoID}
	if strings.Join(ids, ",") != "99,739178000076999943,739178000076999944" {
		t.Errorf("order = %v", ids)
	}
}
