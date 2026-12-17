package core

import (
	"errors"
	"testing"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

type recheckZoho struct {
	fakeZoho
	payments []entity.ApiPayment
	err      error
	calls    int
}

func (z *recheckZoho) GetOrderPayments(string) ([]entity.ApiPayment, error) {
	z.calls++
	return z.payments, z.err
}

func recheckCore(ourPaymentId string, payments []entity.ApiPayment) (*Core, *paymentTakeoverRepo, *recheckZoho) {
	core, repo := takeoverCore(ourPaymentId, true)
	core.site.Payments = true
	z := &recheckZoho{payments: payments}
	core.zoho = z
	return core, repo, z
}

// Order 200107 (T45a0c307): our payment cancelled, three links raised in Zoho, the last one paid
// for a corrected sum. No payments webhook reported the payment; the re-read has to.
func TestRecheckZohoPayments_PaidPaymentRaisedInZohoReachesTheShop(t *testing.T) {
	core, repo, _ := recheckCore("739178000076963283", []entity.ApiPayment{
		{ZohoID: "739178000076963283", Name: "Payment #200107", Status: "Скасовано", Sum: 7965.45},
		{ZohoID: "739178000076999300", Status: "Скасовано", Sum: 7965.45},
		{ZohoID: "739178000076999753", Status: "Скасовано", Sum: 7857},
		{ZohoID: "739178000076999943", Status: "Оплачено", Sum: 7857},
	})

	core.recheckZohoPayments(repo.webhookRepo.orderId, "739178000076991192")

	want := paymentState{status: "capture", paymentId: "739178000076999943", amountMinor: 785700}
	if repo.state == nil || *repo.state != want {
		t.Fatalf("wf_payment_* = %+v, want %+v", repo.state, want)
	}
	if len(repo.tranzzoRepo.events) != 1 || !repo.tranzzoRepo.events[0].ZohoManaged {
		t.Errorf("events = %+v, want one zoho_managed task", repo.tranzzoRepo.events)
	}
}

// Only our own payment in Zoho: control never passed over, so the module still owns wf_payment_*.
func TestRecheckZohoPayments_OwnPaymentOnlyWritesNothing(t *testing.T) {
	core, repo, _ := recheckCore("PAY-OURS", []entity.ApiPayment{
		{ZohoID: "PAY-OURS", Status: "Оплачено", Sum: 100},
	})

	core.recheckZohoPayments(repo.webhookRepo.orderId, "739178000059413569")

	if repo.state != nil {
		t.Errorf("wf_payment_* written: %+v", repo.state)
	}
	if len(repo.tranzzoRepo.events) != 0 {
		t.Errorf("enqueued %d tasks, want 0", len(repo.tranzzoRepo.events))
	}
}

func TestRecheckZohoPayments_ZohoFailureWritesNothing(t *testing.T) {
	core, repo, z := recheckCore("PAY-OURS", nil)
	z.err = errors.New("zoho down")

	core.recheckZohoPayments(repo.webhookRepo.orderId, "739178000059413569")

	if repo.state != nil || len(repo.tranzzoRepo.events) != 0 {
		t.Errorf("state = %+v, events = %d", repo.state, len(repo.tranzzoRepo.events))
	}
}

// Every order webhook on a tranzzo shop asks for a re-read; a wfsync shop and dry-run never do.
func TestUpdateOrder_QueuesPaymentRecheck(t *testing.T) {
	tests := []struct {
		name   string
		source string
		dryRun bool
		want   int
	}{
		{"tranzzo", config.PaymentSourceTranzzo, false, 1},
		{"wfsync", config.PaymentSourceWfsync, false, 0},
		{"tranzzo dry-run", config.PaymentSourceTranzzo, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := tranzzoTestRepo()
			core := tranzzoCore(repo, tt.dryRun)
			core.site.PaymentSource = tt.source
			core.site.Payments = true
			core.paymentRechecks = make(chan paymentRecheck, 1)

			err := core.UpdateOrder(&entity.ApiOrder{
				ZohoID:       "739178000059413569",
				Status:       "Перевірка та збір",
				GrandTotal:   468.00,
				ModifiedTime: "2026-09-07T12:00:00+02:00",
				OrderedItems: []entity.ApiOrderedItem{
					{ZohoID: "Z1", Price: 52.8455, Total: 422.764, Quantity: 8},
				},
			})
			if err != nil {
				t.Fatalf("UpdateOrder() error = %v", err)
			}
			if got := len(core.paymentRechecks); got != tt.want {
				t.Errorf("rechecks queued = %d, want %d", got, tt.want)
			}
		})
	}
}
