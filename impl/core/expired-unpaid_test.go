package core

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/database/sql"
)

const day = 24 * time.Hour

type fakeExpiryRepo struct {
	orders     []sql.UnpaidProformaOrder
	err        error
	paidArg    []int
	everPaid   map[int64]bool
	historyErr error
}

func (r *fakeExpiryRepo) UnpaidProformaOrders(_ []string, _, paid []int) ([]sql.UnpaidProformaOrder, error) {
	r.paidArg = paid
	return r.orders, r.err
}

func (r *fakeExpiryRepo) OrderEverInStatus(orderID int64, statuses []int) (bool, error) {
	if r.historyErr != nil {
		return false, r.historyErr
	}
	return len(statuses) > 0 && r.everPaid[orderID], nil
}

// 5 stays awaiting here on purpose: it is the status orders 18461 and 18524 returned to after 17.
func expirySettings(mode string) *config.ExpiredUnpaidSettings {
	return &config.ExpiredUnpaidSettings{
		Mode:             mode,
		PaymentCodes:     []string{"filterit.0"},
		After:            7 * day,
		AwaitingStatuses: []int{1, 2, 5, 19},
		PaidStatuses:     []int{17},
		Interval:         time.Hour,
	}
}

func unpaid(id int64, age time.Duration) sql.UnpaidProformaOrder {
	return sql.UnpaidProformaOrder{OrderID: id, ZohoID: "Z", StatusID: 2, PaymentCode: "filterit.0", Age: age}
}

func TestExpirySkip(t *testing.T) {
	site := plTestSite(t)
	s := expirySettings(config.ExpiredUnpaidOn)
	with := func(f func(*sql.UnpaidProformaOrder)) sql.UnpaidProformaOrder {
		o := unpaid(1, 8*day)
		f(&o)
		return o
	}
	tests := []struct {
		name string
		o    sql.UnpaidProformaOrder
		want bool // candidate
	}{
		{"just under 7 days", unpaid(1, 7*day-time.Second), false},
		{"exactly 7 days", unpaid(1, 7*day), true},
		{"over 7 days", unpaid(1, 30*day), true},
		{"proforma letter just sent", unpaid(1, 0), false},
		{"paid: moved to 17 by a manager", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 17 }), false},
		{"shipped", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 3 }), false},
		{"already canceled", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 7 }), false},
		{"accepted, still unpaid", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 5 }), true},
		{"invoice issued, still unpaid", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 19 }), true},
		{"paid by card: wf held", with(func(o *sql.UnpaidProformaOrder) { o.WfPaymentStatus = "requires_capture" }), false},
		{"paid by card: wf paid", with(func(o *sql.UnpaidProformaOrder) { o.WfPaymentStatus = "succeeded" }), false},
		{"abandoned card session does not count", with(func(o *sql.UnpaidProformaOrder) { o.WfPaymentStatus = "canceled" }), true},
		{"not a transfer: stripe", with(func(o *sql.UnpaidProformaOrder) { o.PaymentCode = "stripe" }), false},
		{"not a transfer: cod", with(func(o *sql.UnpaidProformaOrder) { o.PaymentCode = "cod" }), false},
		{"paid once, back in 5 (18461)", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 5; o.EverPaid = true }), false},
		{"paid once, back in 2", with(func(o *sql.UnpaidProformaOrder) { o.EverPaid = true }), false},
		{"never paid, in 5", with(func(o *sql.UnpaidProformaOrder) { o.StatusID = 5; o.EverPaid = false }), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			why := expirySkip(tt.o, s, site)
			if got := why == ""; got != tt.want {
				t.Errorf("candidate = %v (%q), want %v", got, why, tt.want)
			}
		})
	}
}

func expiryTestCore(t *testing.T, mode string, orders ...sql.UnpaidProformaOrder) (*Core, *fakeNotifyQueue, *webhookRepo, *fakeNotifier) {
	t.Helper()
	repo := webhookTestRepo()
	q := newFakeNotifyQueue()
	n := &fakeNotifier{resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent"}}
	core := notifyTestCore(t, repo, q, n)
	core.SetExpiredUnpaid(&fakeExpiryRepo{orders: orders}, expirySettings(mode))
	return core, q, repo, n
}

func TestProcessExpiredUnpaid(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		dryRun   bool
		orders   []sql.UnpaidProformaOrder
		prior    map[string]string // key → state of a job already in the queue
		wantKeys []string
	}{
		{name: "due order queued", mode: config.ExpiredUnpaidOn,
			orders: []sql.UnpaidProformaOrder{unpaid(10, 8*day)}, wantKeys: []string{"timer-10-expired_unpaid"}},
		{name: "boundary: one second short is not queued", mode: config.ExpiredUnpaidOn,
			orders:   []sql.UnpaidProformaOrder{unpaid(10, 7*day-time.Second), unpaid(11, 7*day)},
			wantKeys: []string{"timer-11-expired_unpaid"}},
		{name: "dry-run mode queues nothing", mode: config.ExpiredUnpaidDryRun,
			orders: []sql.UnpaidProformaOrder{unpaid(10, 8*day)}},
		{name: "global dry_run queues nothing", mode: config.ExpiredUnpaidOn, dryRun: true,
			orders: []sql.UnpaidProformaOrder{unpaid(10, 8*day)}},
		{name: "already sent: not again", mode: config.ExpiredUnpaidOn,
			orders: []sql.UnpaidProformaOrder{unpaid(10, 8*day)},
			prior:  map[string]string{"timer-10-expired_unpaid": entity.NotifyDone}},
		{name: "given up: not again", mode: config.ExpiredUnpaidOn,
			orders: []sql.UnpaidProformaOrder{unpaid(10, 8*day)},
			prior:  map[string]string{"timer-10-expired_unpaid": entity.NotifyFailed}},
		{name: "paid status in history: not queued", mode: config.ExpiredUnpaidOn,
			orders: []sql.UnpaidProformaOrder{func() sql.UnpaidProformaOrder {
				o := unpaid(10, 8*day)
				o.EverPaid = true
				return o
			}(), unpaid(11, 8*day)},
			wantKeys: []string{"timer-11-expired_unpaid"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, q, _, _ := expiryTestCore(t, tt.mode, tt.orders...)
			core.dryRun = tt.dryRun
			for k, st := range tt.prior {
				q.jobs[k] = &entity.NotifyJob{Key: k, OrderID: 10, MailCode: entity.MailExpiredUnpaid, State: st}
			}
			core.ProcessExpiredUnpaid()

			var got []string
			for k, j := range q.jobs {
				if _, ok := tt.prior[k]; ok {
					if j.State != tt.prior[k] {
						t.Errorf("prior job %s changed to %s", k, j.State)
					}
					continue
				}
				got = append(got, k)
				var body entity.NotifyRequest
				if err := json.Unmarshal([]byte(j.Body), &body); err != nil {
					t.Fatal(err)
				}
				if body.MailCode != entity.MailExpiredUnpaid || body.OrderStatusID == nil || *body.OrderStatusID != 7 ||
					body.IdempotencyKey != k || j.FromStatus != 2 || j.ToStatus != 7 {
					t.Errorf("job %s: body %s from %d to %d", k, j.Body, j.FromStatus, j.ToStatus)
				}
			}
			if len(got) != len(tt.wantKeys) || (len(got) == 1 && got[0] != tt.wantKeys[0]) {
				t.Errorf("queued %v, want %v", got, tt.wantKeys)
			}
		})
	}
}

func TestProcessExpiredUnpaid_RepeatedTickQueuesOnce(t *testing.T) {
	core, q, _, _ := expiryTestCore(t, config.ExpiredUnpaidOn, unpaid(10, 8*day))
	for range 3 {
		core.ProcessExpiredUnpaid()
	}
	if len(q.jobs) != 1 {
		t.Fatalf("queued %d jobs over 3 ticks, want 1", len(q.jobs))
	}
}

func TestProcessExpiredUnpaid_PassesPaidStatuses(t *testing.T) {
	core, _, _, _ := expiryTestCore(t, config.ExpiredUnpaidOn)
	core.ProcessExpiredUnpaid()
	if got := core.expiryRepo.(*fakeExpiryRepo).paidArg; !slices.Equal(got, []int{17}) {
		t.Fatalf("paid statuses = %v, want [17]", got)
	}
}

func TestProcessExpiredUnpaid_ReadErrorQueuesNothing(t *testing.T) {
	core, q, _, _ := expiryTestCore(t, config.ExpiredUnpaidOn)
	core.expiryRepo = &fakeExpiryRepo{err: errors.New("no column")}
	core.ProcessExpiredUnpaid()
	if len(q.jobs) != 0 {
		t.Fatalf("queued %d jobs", len(q.jobs))
	}
}

// The worker re-checks the order before every attempt, and never cancels without the letter.
func TestProcessNotifyJob_ExpiredUnpaid(t *testing.T) {
	tests := []struct {
		name       string
		current    int
		everPaid   bool
		historyErr error
		resp       *entity.NotifyResponse
		wantCalls  int
		wantState  string
		wantDirect bool
	}{
		{name: "still unpaid: sent", current: 2,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent"}, wantCalls: 1, wantState: entity.NotifyDone},
		{name: "paid meanwhile: dropped unsent", current: 17, wantState: entity.NotifyFailed},
		{name: "paid meanwhile, back in an awaiting status: dropped unsent", current: 5, everPaid: true,
			wantState: entity.NotifyFailed},
		{name: "history unreadable: dropped unsent", current: 2, historyErr: errors.New("mysql down"),
			wantState: entity.NotifyFailed},
		{name: "given up: order not canceled directly", current: 2,
			resp: &entity.NotifyResponse{HTTPCode: 422}, wantCalls: 1, wantState: entity.NotifyFailed},
		{name: "duplicate: order not canceled directly", current: 2,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate"}, wantCalls: 1, wantState: entity.NotifyDone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, q, repo, n := expiryTestCore(t, config.ExpiredUnpaidOn, unpaid(1, 8*day))
			n.resp = tt.resp
			repo.order.StatusId = tt.current
			core.ProcessExpiredUnpaid()
			// History is written after the enqueue: the payment lands while the job waits.
			fr := core.expiryRepo.(*fakeExpiryRepo)
			fr.everPaid = map[int64]bool{1: tt.everPaid}
			fr.historyErr = tt.historyErr
			core.processNotifyQueue()

			job := onlyJob(t, q)
			if n.calls != tt.wantCalls {
				t.Errorf("notifier calls = %d, want %d", n.calls, tt.wantCalls)
			}
			if job.State != tt.wantState {
				t.Errorf("state = %q, want %q (%s)", job.State, tt.wantState, job.LastError)
			}
			if repo.statusCalls != 0 {
				t.Errorf("status written directly: %d", repo.lastStatusId)
			}
		})
	}
}
