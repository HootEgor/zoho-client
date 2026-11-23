package core

import (
	"fmt"
	"testing"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/database/sql"
)

type posRepo struct {
	fakeRepo
	pending  []sql.PendingPosOrder
	stored   map[int64]string
	modified map[int64]time.Time
}

func (r *posRepo) GetOrdersPendingPos() ([]sql.PendingPosOrder, error) { return r.pending, nil }

func (r *posRepo) SetOrderZohoPosId(orderId int64, posId string) error {
	if r.stored == nil {
		r.stored = map[int64]string{}
	}
	r.stored[orderId] = posId
	return nil
}

func (r *posRepo) SetOrderZohoModifiedTime(orderId int64, t time.Time) error {
	if r.modified == nil {
		r.modified = map[int64]time.Time{}
	}
	r.modified[orderId] = t
	return nil
}

type posZoho struct {
	fakeZoho
	fops       map[string]string
	findCalls  int
	findErr    error
	posUpdates map[string]entity.ZohoOrderPos
	created    entity.ZohoOrder
}

func (z *posZoho) FindFOPByCheckoutID(id string) (string, error) {
	z.findCalls++
	if z.findErr != nil {
		return "", z.findErr
	}
	return z.fops[id], nil
}

func (z *posZoho) UpdateOrderPos(id string, pos entity.ZohoOrderPos) (string, error) {
	if z.posUpdates == nil {
		z.posUpdates = map[string]entity.ZohoOrderPos{}
	}
	z.posUpdates[id] = pos
	return "2026-11-23T11:00:00+01:00", nil
}

func (z *posZoho) CreateOrder(o entity.ZohoOrder) (string, string, error) {
	z.created = o
	return z.fakeZoho.CreateOrder(o)
}

func uaSite(t *testing.T) *config.SiteSettings {
	t.Helper()
	on := true
	c := &config.Config{}
	c.Site.Features.CashRegister = &on
	c.Zoho.PaymentForms = map[string]string{
		"tranzzo_multi": "Онлайн оплата",
		"cod":           "Готівка (накладений платіж)",
	}
	site, err := c.SiteSettings()
	if err != nil {
		t.Fatalf("SiteSettings() = %v", err)
	}
	return site
}

const (
	checkoutBorodin = "39032e26-558c-4d06-910f-7f1d42724503"
	fopBorodin      = "739178000010052710"
)

// An order that already has its register when it is created carries posId, FOP and the payment
// form in the create itself, and is recorded so the pending pass leaves it alone.
func TestProcessOrder_SendsPosAndPaymentForm(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{fops: map[string]string{checkoutBorodin: fopBorodin}}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	order := pushableOrder()
	order.PaymentStatus = ""
	order.PaymentCode = "tranzzo_multi"
	order.PosID = checkoutBorodin

	if _, err := core.processOrder(order, "", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	got := zoho.created
	if got.PosID != checkoutBorodin {
		t.Errorf("posId = %q, want %q", got.PosID, checkoutBorodin)
	}
	if got.FOP == nil || got.FOP.ID != fopBorodin {
		t.Errorf("FOP = %+v, want id %s", got.FOP, fopBorodin)
	}
	if got.PaymentForm != "Онлайн оплата" {
		t.Errorf("payment form = %q, want Онлайн оплата", got.PaymentForm)
	}
	if repo.stored[order.OrderId] != checkoutBorodin {
		t.Errorf("zoho_pos_id stored = %q, want %q", repo.stored[order.OrderId], checkoutBorodin)
	}
}

// Cash on delivery has no register: the payment form goes out, posId and FOP stay off the payload.
func TestProcessOrder_CODHasFormWithoutPos(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	order := pushableOrder()
	order.PaymentStatus = ""
	order.PaymentCode = "cod"

	if _, err := core.processOrder(order, "", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	if zoho.created.PaymentForm != "Готівка (накладений платіж)" {
		t.Errorf("payment form = %q", zoho.created.PaymentForm)
	}
	if zoho.created.PosID != "" || zoho.created.FOP != nil {
		t.Errorf("posId = %q, FOP = %+v, want both empty", zoho.created.PosID, zoho.created.FOP)
	}
	if zoho.findCalls != 0 {
		t.Errorf("FOP lookups = %d, want 0", zoho.findCalls)
	}
	if _, ok := repo.stored[order.OrderId]; ok {
		t.Error("zoho_pos_id stored for an order without a register")
	}
}

// The register usually arrives after the order is in Zoho; the pending pass writes it there, and
// one FOP lookup serves every order on the same register.
func TestProcessPosUpdates(t *testing.T) {
	repo := &posRepo{
		pending: []sql.PendingPosOrder{
			{OrderId: 200039, ZohoId: "739178000073951497", PosId: checkoutBorodin},
			{OrderId: 200040, ZohoId: "739178000073970058", PosId: checkoutBorodin},
		},
	}
	zoho := &posZoho{fops: map[string]string{checkoutBorodin: fopBorodin}}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	core.ProcessPosUpdates()

	for _, o := range repo.pending {
		pos, ok := zoho.posUpdates[o.ZohoId]
		if !ok {
			t.Fatalf("order %d: no pos update sent", o.OrderId)
		}
		if pos.PosID != checkoutBorodin || pos.FOP == nil || pos.FOP.ID != fopBorodin {
			t.Errorf("order %d: sent %+v", o.OrderId, pos)
		}
		if repo.stored[o.OrderId] != checkoutBorodin {
			t.Errorf("order %d: zoho_pos_id = %q", o.OrderId, repo.stored[o.OrderId])
		}
		if repo.modified[o.OrderId].IsZero() {
			t.Errorf("order %d: zoho_modified_time not stored, the echo webhook would be applied", o.OrderId)
		}
	}
	if zoho.findCalls != 1 {
		t.Errorf("FOP lookups = %d, want 1 (cached)", zoho.findCalls)
	}
}

// A FOPs record that does not exist is final: posId goes out alone and is recorded as sent.
func TestProcessPosUpdates_FOPMissing(t *testing.T) {
	repo := &posRepo{pending: []sql.PendingPosOrder{{OrderId: 200039, ZohoId: "Z1", PosId: checkoutBorodin}}}
	zoho := &posZoho{}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	core.ProcessPosUpdates()

	if pos := zoho.posUpdates["Z1"]; pos.PosID != checkoutBorodin || pos.FOP != nil {
		t.Errorf("sent %+v, want posId without FOP", pos)
	}
	if repo.stored[200039] != checkoutBorodin {
		t.Errorf("zoho_pos_id = %q, want recorded", repo.stored[200039])
	}
}

// A lookup that failed is not a miss: nothing is recorded, so the next pass retries the FOP.
func TestProcessPosUpdates_FOPLookupFailsIsRetried(t *testing.T) {
	repo := &posRepo{pending: []sql.PendingPosOrder{{OrderId: 200039, ZohoId: "Z1", PosId: checkoutBorodin}}}
	zoho := &posZoho{findErr: fmt.Errorf("zoho down")}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	core.ProcessPosUpdates()

	if _, ok := repo.stored[200039]; ok {
		t.Error("zoho_pos_id recorded after a failed FOP lookup; the FOP would never be retried")
	}
	if len(core.fops) != 0 {
		t.Errorf("failed lookup cached: %v", core.fops)
	}
}

// On create a failed lookup still sends posId, but leaves the order to the pending pass.
func TestProcessOrder_FOPLookupFailsLeavesPosPending(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{findErr: fmt.Errorf("zoho down")}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	order := pushableOrder()
	order.PaymentStatus = ""
	order.PosID = checkoutBorodin

	if _, err := core.processOrder(order, "", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	if zoho.created.PosID != checkoutBorodin {
		t.Errorf("posId = %q, want it sent anyway", zoho.created.PosID)
	}
	if _, ok := repo.stored[order.OrderId]; ok {
		t.Error("zoho_pos_id recorded after a failed FOP lookup")
	}
}

// A re-push leaves «Форма оплати» to Zoho, as it does Status, but still carries posId.
func TestProcessOrder_UpdateKeepsZohoPaymentForm(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{fops: map[string]string{checkoutBorodin: fopBorodin}}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)

	order := pushableOrder()
	order.PaymentCode = "tranzzo_multi"
	order.PosID = checkoutBorodin

	if _, err := core.processOrder(order, "739178000073951497", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	if zoho.updatedOrder.PaymentForm != "" {
		t.Errorf("payment form = %q on update, want empty", zoho.updatedOrder.PaymentForm)
	}
	if zoho.updatedOrder.PosID != checkoutBorodin {
		t.Errorf("posId = %q on update", zoho.updatedOrder.PosID)
	}
}

type fakeAssigner struct {
	byOrder map[int64]*entity.RegisterAssignment
	err     error
	calls   []int64
}

func (f *fakeAssigner) AssignRegister(orderID int64) (*entity.RegisterAssignment, error) {
	f.calls = append(f.calls, orderID)
	if f.err != nil {
		return nil, f.err
	}
	return f.byOrder[orderID], nil
}

func (r *posRepo) GetOrdersPendingRegister() ([]sql.PendingPosOrder, error) { return r.pending, nil }

// Every payment method gets its register pinned before the create, and the merchant goes out as
// posId with the matching FOP — cash on delivery and bank transfer included, which the payment
// module never asks a register for.
func TestProcessOrder_AssignsRegisterForEveryPaymentMethod(t *testing.T) {
	const codMerchant, codFop = "LK=11", "739178000010052700"
	for _, tt := range []struct {
		code, method, merchant, fop string
	}{
		{"tranzzo_multi", "online", checkoutBorodin, fopBorodin},
		{"bank_transfer", "iban", checkoutBorodin, fopBorodin},
		{"cod", "cod", codMerchant, codFop},
	} {
		t.Run(tt.code, func(t *testing.T) {
			repo := &posRepo{}
			zoho := &posZoho{fops: map[string]string{checkoutBorodin: fopBorodin, codMerchant: codFop}}
			core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
			core.repo, core.zoho, core.site = repo, zoho, uaSite(t)
			assigner := &fakeAssigner{byOrder: map[int64]*entity.RegisterAssignment{
				16939: {OrderID: 16939, RegisterID: "reg-1", Merchant: tt.merchant, PaymentMethod: tt.method},
			}}
			core.SetRegisterAssigner(assigner)

			order := pushableOrder()
			order.PaymentStatus = ""
			order.PaymentCode = tt.code

			if _, err := core.processOrder(order, "", false); err != nil {
				t.Fatalf("processOrder() = %v", err)
			}
			if len(assigner.calls) != 1 {
				t.Fatalf("assign calls = %v, want one", assigner.calls)
			}
			if zoho.created.PosID != tt.merchant || zoho.created.FOP == nil || zoho.created.FOP.ID != tt.fop {
				t.Errorf("posId = %q FOP = %+v", zoho.created.PosID, zoho.created.FOP)
			}
			if repo.stored[order.OrderId] != tt.merchant {
				t.Errorf("zoho_pos_id = %q", repo.stored[order.OrderId])
			}
		})
	}
}

// A register already pinned (posId resolved from the database) is not asked for again.
func TestProcessOrder_PinnedRegisterNotReassigned(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{fops: map[string]string{checkoutBorodin: fopBorodin}}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)
	assigner := &fakeAssigner{}
	core.SetRegisterAssigner(assigner)

	order := pushableOrder()
	order.PaymentStatus = ""
	order.PosID = checkoutBorodin

	if _, err := core.processOrder(order, "", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	if len(assigner.calls) != 0 {
		t.Errorf("assign calls = %v, want none", assigner.calls)
	}
}

// ruleta refusing never holds the order back: it goes to Zoho without posId, nothing is recorded,
// and the failure is remembered so a repeat is not reported again.
func TestProcessOrder_AssignFailureDoesNotBlockSync(t *testing.T) {
	repo := &posRepo{}
	zoho := &posZoho{}
	core := pushTestCore(&repo.fakeRepo, &zoho.fakeZoho)
	core.repo, core.zoho, core.site = repo, zoho, uaSite(t)
	core.SetRegisterAssigner(&fakeAssigner{err: fmt.Errorf("ruleta: no cash register available")})

	order := pushableOrder()
	order.PaymentStatus = ""
	order.PaymentCode = "cod"

	zohoId, err := core.processOrder(order, "", false)
	if err != nil || zohoId == "" {
		t.Fatalf("processOrder() = %q, %v; want the order synced", zohoId, err)
	}
	if zoho.created.PosID != "" || zoho.created.FOP != nil {
		t.Errorf("posId = %q FOP = %+v, want none", zoho.created.PosID, zoho.created.FOP)
	}
	if _, ok := repo.stored[order.OrderId]; ok {
		t.Error("zoho_pos_id recorded without a register")
	}
	if core.assignFailed[order.OrderId] == "" {
		t.Error("failure not remembered for the retry pass")
	}
}

// Dry-run must not ask ruleta: assigning stamps the register onto the shop's order.
func TestProcessOrder_DryRunDoesNotAssign(t *testing.T) {
	repo := &posRepo{}
	core := pushTestCore(&repo.fakeRepo, &fakeZoho{})
	core.repo, core.site = repo, uaSite(t)
	core.zoho = &dryRunZoho{}
	core.dryRun = true
	assigner := &fakeAssigner{}
	core.SetRegisterAssigner(assigner)

	if _, err := core.processOrder(pushableOrder(), "", false); err != nil {
		t.Fatalf("processOrder() = %v", err)
	}
	if len(assigner.calls) != 0 {
		t.Errorf("assign calls = %v in dry run", assigner.calls)
	}
}

// Orders that went out without a register are asked for again on every pass until ruleta pins one;
// a success clears the remembered failure.
func TestProcessRegisterAssignments(t *testing.T) {
	repo := &posRepo{pending: []sql.PendingPosOrder{{OrderId: 200039, ZohoId: "Z1"}, {OrderId: 200040, ZohoId: "Z2"}}}
	core := pushTestCore(&repo.fakeRepo, &fakeZoho{})
	core.repo, core.site = repo, uaSite(t)
	assigner := &fakeAssigner{byOrder: map[int64]*entity.RegisterAssignment{
		200039: {OrderID: 200039, RegisterID: "reg-1", Merchant: checkoutBorodin, PaymentMethod: "online"},
		200040: {OrderID: 200040, RegisterID: "reg-2", Merchant: "LK=11", PaymentMethod: "cod"},
	}}
	core.SetRegisterAssigner(assigner)
	core.assignFailed = map[int64]string{200039: "ruleta: no cash register available"}

	core.ProcessRegisterAssignments()

	if len(assigner.calls) != 2 {
		t.Errorf("assign calls = %v, want both orders", assigner.calls)
	}
	if _, ok := core.assignFailed[200039]; ok {
		t.Error("failure not cleared after a successful assignment")
	}
}

// Without a ruleta client (shop 1, or UA with no url) nothing is queried.
func TestProcessRegisterAssignments_NoClient(t *testing.T) {
	repo := &posRepo{}
	core := pushTestCore(&repo.fakeRepo, &fakeZoho{})
	core.repo = &struct{ Repository }{} // any call panics
	core.ProcessRegisterAssignments()
}
