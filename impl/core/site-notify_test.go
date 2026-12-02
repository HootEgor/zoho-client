package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

func plTestSite(t *testing.T) *config.SiteSettings {
	t.Helper()
	cfg := &config.Config{}
	cfg.Zoho.OrderStatusMap = map[int]string{
		1: "Нове", 2: "Опрацювання замовлення", 3: "Відправлено", 5: "Перевірка та збір", 7: "Відмінено",
		28: "Доукомплектація",
	}
	site, err := cfg.SiteSettings()
	if err != nil {
		t.Fatalf("SiteSettings() = %v", err)
	}
	return site
}

type fakeNotifyQueue struct {
	jobs      map[string]*entity.NotifyJob
	insertErr error
	saved     int
}

func newFakeNotifyQueue() *fakeNotifyQueue {
	return &fakeNotifyQueue{jobs: map[string]*entity.NotifyJob{}}
}

func (q *fakeNotifyQueue) InsertNotifyJob(job *entity.NotifyJob) (bool, error) {
	if q.insertErr != nil {
		return false, q.insertErr
	}
	if _, ok := q.jobs[job.Key]; ok {
		return false, nil
	}
	q.jobs[job.Key] = job
	return true, nil
}

func (q *fakeNotifyQueue) NotifyJobHandled(orderID int64, mailCode string) (bool, error) {
	for _, j := range q.jobs {
		if j.OrderID == orderID && j.MailCode == mailCode && j.State != entity.NotifyFailed {
			return true, nil
		}
	}
	return false, nil
}

func (q *fakeNotifyQueue) DueNotifyJobs(now time.Time, _ int) ([]*entity.NotifyJob, error) {
	var out []*entity.NotifyJob
	for _, j := range q.jobs {
		if j.State == entity.NotifyPending && !j.NextAt.After(now) {
			out = append(out, j)
		}
	}
	return out, nil
}

func (q *fakeNotifyQueue) SaveNotifyJob(job *entity.NotifyJob) error {
	q.saved++
	q.jobs[job.Key] = job
	return nil
}

func (q *fakeNotifyQueue) SupersedeNotifyJobs(orderID int64, status int) error {
	for _, j := range q.jobs {
		if j.OrderID == orderID && j.State == entity.NotifyPending {
			j.LatestStatus = status
		}
	}
	return nil
}

func (q *fakeNotifyQueue) NotifyJobLatestStatus(key string) (int, error) {
	return q.jobs[key].LatestStatus, nil
}

type fakeNotifier struct {
	resp  *entity.NotifyResponse
	err   error
	calls int
	body  string
}

func (n *fakeNotifier) Notify(body []byte) (*entity.NotifyResponse, error) {
	n.calls++
	n.body = string(body)
	return n.resp, n.err
}

func notifyTestCore(t *testing.T, repo *webhookRepo, q *fakeNotifyQueue, n *fakeNotifier) *Core {
	t.Helper()
	core := webhookTestCore(repo, false)
	core.site = plTestSite(t)
	core.SetSiteNotifier(n, q, NotifySettings{AcceptedStatus: 5, MaxAttempts: 3})
	return core
}

func onlyJob(t *testing.T, q *fakeNotifyQueue) *entity.NotifyJob {
	t.Helper()
	if len(q.jobs) != 1 {
		t.Fatalf("queued %d job(s), want 1", len(q.jobs))
	}
	for _, j := range q.jobs {
		return j
	}
	return nil
}

// TestUpdateOrder_NotifyTriggers pins the trigger matrix (T9360ed54) on the webhook side: which
// status changes go to the shop as a letter and which are still written directly.
func TestUpdateOrder_NotifyTriggers(t *testing.T) {
	unchanged := []entity.ApiOrderedItem{{ZohoID: "Z1", Price: 52.8455, Total: 422.764, Quantity: 8}}
	changed := []entity.ApiOrderedItem{{ZohoID: "Z1", Price: 52.8455, Total: 475.61, Quantity: 9}}
	const modified = "2026-12-02T12:30:05+01:00"

	tests := []struct {
		name        string
		fromStatus  int
		status      string
		reason      string
		items       []entity.ApiOrderedItem
		created     time.Time
		since       time.Time
		preQueued   string // mail code already handled for the order
		insertErr   error
		wantMail    string
		wantReason  string
		wantDirect  int64 // status written directly; 0 = none
		wantTx      bool
		wantTxState int64
	}{
		{name: "entry into 5 sends letter 2", fromStatus: 2, status: "Перевірка та збір", items: unchanged,
			wantMail: entity.MailAccepted},
		{name: "order already in 5 (set by 1C) still sends letter 2", fromStatus: 5, status: "Перевірка та збір",
			items: unchanged, wantMail: entity.MailAccepted},
		{name: "letter 2 already handled: nothing queued, nothing written", fromStatus: 5, status: "Перевірка та збір",
			items: unchanged, preQueued: entity.MailAccepted},
		{name: "letter 2 handled, re-entry into 5 is a direct write", fromStatus: 3, status: "Перевірка та збір",
			items: unchanged, preQueued: entity.MailAccepted, wantDirect: 5},
		{name: "cancel with reason sends letter 3", fromStatus: 5, status: "Відмінено", reason: "неможливість доставки",
			items: unchanged, wantMail: entity.MailRejected, wantReason: entity.RejectDeliveryImpossible},
		{name: "cancel without reason is a direct write", fromStatus: 5, status: "Відмінено", items: unchanged,
			wantDirect: 7},
		{name: "cancel with unset picklist is a direct write", fromStatus: 5, status: "Відмінено", reason: "-None-",
			items: unchanged, wantDirect: 7},
		{name: "cancel with «інше» has no note: direct write", fromStatus: 5, status: "Відмінено", reason: "інше",
			items: unchanged, wantDirect: 7},
		{name: "already canceled: no letter, no write", fromStatus: 7, status: "Відмінено", reason: "немає товару",
			items: unchanged},
		{name: "restock stays a direct write until its fields exist", fromStatus: 5, status: "Доукомплектація",
			items: unchanged, wantDirect: 28},
		{name: "shipped is a direct write", fromStatus: 5, status: "Відправлено", items: unchanged, wantDirect: 3},
		{name: "order placed before since gets no letter", fromStatus: 2, status: "Перевірка та збір", items: unchanged,
			created: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			wantDirect: 5},
		{name: "queue down: status written directly", fromStatus: 2, status: "Перевірка та збір", items: unchanged,
			insertErr: errors.New("mongo down"), wantDirect: 5},
		{name: "changed items: transaction leaves the status to the shop", fromStatus: 5, status: "Відмінено",
			reason: "немає товару", items: changed, wantMail: entity.MailRejected, wantReason: entity.RejectOutOfStock,
			wantTx: true, wantTxState: 0},
		{name: "changed items without a letter: transaction writes the status", fromStatus: 5, status: "Відправлено",
			items: changed, wantTx: true, wantTxState: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := webhookTestRepo()
			repo.order.StatusId = tt.fromStatus
			repo.order.Created = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
			if !tt.created.IsZero() {
				repo.order.Created = tt.created
			}
			q := newFakeNotifyQueue()
			q.insertErr = tt.insertErr
			if tt.preQueued != "" {
				q.jobs["old"] = &entity.NotifyJob{Key: "old", OrderID: repo.orderId, MailCode: tt.preQueued, State: entity.NotifyDone}
			}
			core := notifyTestCore(t, repo, q, &fakeNotifier{})
			core.notifySettings.Since = tt.since

			err := core.UpdateOrder(&entity.ApiOrder{
				ZohoID: "739178000059413569", Status: tt.status, DeclineReason: tt.reason,
				GrandTotal: 468.00, OrderedItems: tt.items, ModifiedTime: modified,
			})
			if err != nil {
				t.Fatalf("UpdateOrder() error = %v", err)
			}
			if tt.preQueued != "" {
				delete(q.jobs, "old")
			}

			if tt.wantMail == "" {
				if len(q.jobs) != 0 {
					t.Errorf("queued %d job(s), want none", len(q.jobs))
				}
			} else {
				job := onlyJob(t, q)
				if job.MailCode != tt.wantMail {
					t.Errorf("mail_code = %q, want %q", job.MailCode, tt.wantMail)
				}
				wantKey := "zoho-739178000059413569-" + tt.wantMail + "-20261202T113005Z"
				if job.Key != wantKey {
					t.Errorf("idempotency key = %q, want %q", job.Key, wantKey)
				}
				if job.FromStatus != tt.fromStatus {
					t.Errorf("from_status = %d, want %d", job.FromStatus, tt.fromStatus)
				}
				if tt.wantReason != "" && !strings.Contains(job.Body, `"rejection_reason":"`+tt.wantReason+`"`) {
					t.Errorf("body %s lacks rejection_reason %q", job.Body, tt.wantReason)
				}
			}

			if tt.wantTx {
				if repo.txCalls != 1 || repo.statusCalls != 0 {
					t.Fatalf("tx=%d status=%d, want the transaction path only", repo.txCalls, repo.statusCalls)
				}
				if repo.lastTx.NewStatusID != tt.wantTxState {
					t.Errorf("NewStatusID = %d, want %d", repo.lastTx.NewStatusID, tt.wantTxState)
				}
				return
			}
			if tt.wantDirect == 0 {
				if repo.statusCalls != 0 {
					t.Errorf("ChangeOrderStatus called %d time(s), want 0", repo.statusCalls)
				}
				return
			}
			if repo.statusCalls != 1 || repo.lastStatusId != tt.wantDirect {
				t.Errorf("ChangeOrderStatus calls=%d status=%d, want 1 call to %d", repo.statusCalls, repo.lastStatusId, tt.wantDirect)
			}
		})
	}
}

// A repeated webhook carries the same Modified_Time, so it must yield the same idempotency key:
// that is what lets the shop answer it with duplicate instead of a second letter.
func TestPlanNotify_KeyIsDeterministic(t *testing.T) {
	repo := webhookTestRepo()
	core := notifyTestCore(t, repo, newFakeNotifyQueue(), &fakeNotifier{})
	order := &entity.ApiOrder{ZohoID: "739178000059413569", Status: "Перевірка та збір"}
	mod := time.Date(2026, 12, 2, 11, 30, 5, 0, time.UTC)

	tests := []struct {
		name     string
		modified time.Time
		want     string
	}{
		{"with Modified_Time", mod, "zoho-739178000059413569-accepted-20261202T113005Z"},
		{"without Modified_Time", time.Time{}, "zoho-739178000059413569-accepted-s5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := core.planNotify(core.log, order, repo.orderId, repo.order, 2, 5, tt.modified)
			b := core.planNotify(core.log, order, repo.orderId, repo.order, 2, 5, tt.modified)
			if a == nil || b == nil {
				t.Fatal("planNotify() = nil, want letter 2")
			}
			if a.IdempotencyKey != tt.want || b.IdempotencyKey != tt.want {
				t.Errorf("keys %q, %q, want %q", a.IdempotencyKey, b.IdempotencyKey, tt.want)
			}
		})
	}
}

// A key whose job was given up cannot be queued again; the status must then be written directly.
func TestEnqueueNotify_FailedKeyFallsBackToDirectWrite(t *testing.T) {
	repo := webhookTestRepo()
	repo.order.StatusId = 2
	q := newFakeNotifyQueue()
	q.jobs["zoho-739178000059413569-accepted-s5"] = &entity.NotifyJob{
		Key: "zoho-739178000059413569-accepted-s5", OrderID: repo.orderId, MailCode: entity.MailAccepted, State: entity.NotifyFailed,
	}
	core := notifyTestCore(t, repo, q, &fakeNotifier{})
	err := core.UpdateOrder(&entity.ApiOrder{
		ZohoID: "739178000059413569", Status: "Перевірка та збір", GrandTotal: 468.00,
		OrderedItems: []entity.ApiOrderedItem{{ZohoID: "Z1", Price: 52.8455, Total: 422.764, Quantity: 8}},
	})
	if err != nil {
		t.Fatalf("UpdateOrder() error = %v", err)
	}
	if repo.statusCalls != 1 || repo.lastStatusId != 5 {
		t.Errorf("ChangeOrderStatus calls=%d status=%d, want 1 call to 5", repo.statusCalls, repo.lastStatusId)
	}
}

func TestClassifyNotify(t *testing.T) {
	tests := []struct {
		name string
		resp *entity.NotifyResponse
		err  error
		want notifyOutcome
	}{
		{"sent", &entity.NotifyResponse{HTTPCode: 200, Status: "sent", LogID: 5}, nil, notifyDone},
		{"duplicate", &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate"}, nil, notifyDone},
		{"200 without a known status", &entity.NotifyResponse{HTTPCode: 200}, nil, notifyRetry},
		{"network", nil, errors.New("dial tcp: refused"), notifyRetry},
		{"mail not sent", &entity.NotifyResponse{HTTPCode: 500, Status: "error"}, nil, notifyRetry},
		{"bad gateway", &entity.NotifyResponse{HTTPCode: 502}, nil, notifyRetry},
		{"in progress", &entity.NotifyResponse{HTTPCode: 409, Error: "in_progress"}, nil, notifyRetry},
		{"key reused", &entity.NotifyResponse{HTTPCode: 409, Error: "idempotency_key_reused"}, nil, notifyFail},
		{"invalid body", &entity.NotifyResponse{HTTPCode: 422, ErrorCode: "invalid_value", Field: "order_id"}, nil, notifyFail},
		{"bad key", &entity.NotifyResponse{HTTPCode: 401}, nil, notifyRetry},
		{"bad ip", &entity.NotifyResponse{HTTPCode: 403}, nil, notifyRetry},
		{"wrong url", &entity.NotifyResponse{HTTPCode: 404}, nil, notifyRetry},
		{"method", &entity.NotifyResponse{HTTPCode: 405}, nil, notifyFail},
		{"other 4xx", &entity.NotifyResponse{HTTPCode: 400}, nil, notifyFail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyNotify(tt.resp, tt.err); got != tt.want {
				t.Errorf("classifyNotify() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNotifyBackoff(t *testing.T) {
	for attempt, want := range map[int]time.Duration{
		1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 5: 16 * time.Minute, 6: 30 * time.Minute, 40: 30 * time.Minute,
	} {
		if got := notifyBackoff(attempt); got != want {
			t.Errorf("notifyBackoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}

// TestProcessNotifyJob covers what one answer does to the job and to the order's status. The job
// moves the order 2 → 5; current is the order's status read after the call.
func TestProcessNotifyJob(t *testing.T) {
	tests := []struct {
		name          string
		current       int
		attempts      int  // attempts made before this one
		latest        int  // status a later webhook recorded on the job
		statusWritten bool // ToStatus already written directly on an earlier attempt
		maxAttempts   int  // 0: 30
		resp          *entity.NotifyResponse
		err           error
		wantState     string
		wantRetry     bool
		wantDirect    int64 // 0: no direct write
		wantComment   string
	}{
		{name: "sent: shop applied the status", current: 5,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent", LogID: 41}, wantState: entity.NotifyDone},
		{name: "sent after a later webhook: its status restored", current: 5, latest: 3,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent", LogID: 41}, wantState: entity.NotifyDone,
			wantDirect: 3, wantComment: "Restored via API after a delayed letter"},
		{name: "sent after zoho went back to the old status: restored", current: 5, latest: 2,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent"}, wantState: entity.NotifyDone,
			wantDirect: 2, wantComment: "Restored via API after a delayed letter"},
		{name: "sent, later webhook repeated the same status", current: 5, latest: 5,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "sent"}, wantState: entity.NotifyDone},
		{name: "duplicate: shop left the status, written directly", current: 2,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate", LogID: 40}, wantState: entity.NotifyDone,
			wantDirect: 5, wantComment: "Updated via API"},
		{name: "duplicate when already there: nothing written", current: 5,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate"}, wantState: entity.NotifyDone},
		{name: "duplicate, order moved by someone else: left alone", current: 3,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate"}, wantState: entity.NotifyDone},
		{name: "duplicate after a later webhook already applied: nothing", current: 3, latest: 3,
			resp: &entity.NotifyResponse{HTTPCode: 200, Status: "duplicate"}, wantState: entity.NotifyDone},
		{name: "site down, first attempt: retried, status waits", current: 2, err: errors.New("timeout"),
			wantState: entity.NotifyPending, wantRetry: true},
		{name: "site down, third attempt: status written, letter keeps retrying", current: 2, attempts: 2,
			resp: &entity.NotifyResponse{HTTPCode: 503}, wantState: entity.NotifyPending, wantRetry: true,
			wantDirect: 5, wantComment: "Updated via API"},
		{name: "status already written early: not written again", current: 5, attempts: 3, statusWritten: true,
			err: errors.New("timeout"), wantState: entity.NotifyPending, wantRetry: true},
		{name: "mail failed: retried", current: 2, resp: &entity.NotifyResponse{HTTPCode: 500, Status: "error"},
			wantState: entity.NotifyPending, wantRetry: true},
		{name: "in progress: retried", current: 2, resp: &entity.NotifyResponse{HTTPCode: 409, Error: "in_progress"},
			wantState: entity.NotifyPending, wantRetry: true},
		{name: "wrong url: retried", current: 2, resp: &entity.NotifyResponse{HTTPCode: 404},
			wantState: entity.NotifyPending, wantRetry: true},
		{name: "key reused: given up, status written", current: 2,
			resp: &entity.NotifyResponse{HTTPCode: 409, Error: "idempotency_key_reused"}, wantState: entity.NotifyFailed,
			wantDirect: 5, wantComment: "Updated via API"},
		{name: "422: given up, status written", current: 2,
			resp:      &entity.NotifyResponse{HTTPCode: 422, ErrorCode: "required", Field: "order_status_id"},
			wantState: entity.NotifyFailed, wantDirect: 5, wantComment: "Updated via API"},
		{name: "attempts exhausted after an early write: nothing more", current: 5, attempts: 2, statusWritten: true, maxAttempts: 3,
			err: errors.New("timeout"), wantState: entity.NotifyFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := webhookTestRepo()
			repo.order.StatusId = tt.current
			q := newFakeNotifyQueue()
			n := &fakeNotifier{resp: tt.resp, err: tt.err}
			core := notifyTestCore(t, repo, q, n)
			core.notifySettings.MaxAttempts = tt.maxAttempts
			if tt.maxAttempts == 0 {
				core.notifySettings.MaxAttempts = 30
			}

			job, err := entity.NewNotifyJob(entity.NewAcceptedRequest("k1", repo.orderId, 5), "Z", 2, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			job.Attempts = tt.attempts
			job.LatestStatus = tt.latest
			job.StatusWritten = tt.statusWritten
			q.jobs[job.Key] = job

			core.processNotifyQueue()

			if n.calls != 1 || n.body != job.Body {
				t.Fatalf("notifier calls=%d body=%q, want the stored body once", n.calls, n.body)
			}
			got := q.jobs["k1"]
			if got.State != tt.wantState {
				t.Errorf("state = %q, want %q", got.State, tt.wantState)
			}
			if got.Attempts != tt.attempts+1 {
				t.Errorf("attempts = %d, want %d", got.Attempts, tt.attempts+1)
			}
			if tt.wantRetry && !got.NextAt.After(time.Now()) {
				t.Errorf("next_at %v not in the future", got.NextAt)
			}
			if q.saved != 1 {
				t.Errorf("job saved %d time(s), want 1", q.saved)
			}
			if tt.wantDirect == 0 {
				if repo.statusCalls != 0 {
					t.Errorf("ChangeOrderStatus called %d time(s) (status %d), want 0", repo.statusCalls, repo.lastStatusId)
				}
				return
			}
			if repo.statusCalls != 1 || repo.lastStatusId != tt.wantDirect || repo.lastComment != tt.wantComment {
				t.Errorf("ChangeOrderStatus calls=%d status=%d comment=%q, want %d %q",
					repo.statusCalls, repo.lastStatusId, repo.lastComment, tt.wantDirect, tt.wantComment)
			}
			if tt.wantComment == "Updated via API" && !got.StatusWritten {
				t.Error("status_written not recorded")
			}
		})
	}
}

// A webhook that arrives while a letter waits records its status on the pending job, whether it
// writes directly or queues a letter of its own.
func TestUpdateOrder_LaterWebhookSupersedesPendingLetter(t *testing.T) {
	tests := []struct {
		name       string
		status     string
		reason     string
		wantLatest int
		wantQueued int
	}{
		{"shipped while letter 2 waits", "Відправлено", "", 3, 1},
		{"zoho went back to the old status", "Опрацювання замовлення", "", 2, 1},
		{"refused while letter 2 waits: letter 3 queued too", "Відмінено", "санкційні обмеження", 7, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := webhookTestRepo()
			repo.order.StatusId = 2
			q := newFakeNotifyQueue()
			q.jobs["acc"] = &entity.NotifyJob{Key: "acc", OrderID: repo.orderId, MailCode: entity.MailAccepted,
				FromStatus: 2, ToStatus: 5, State: entity.NotifyPending}
			core := notifyTestCore(t, repo, q, &fakeNotifier{})

			err := core.UpdateOrder(&entity.ApiOrder{
				ZohoID: "739178000059413569", Status: tt.status, DeclineReason: tt.reason, GrandTotal: 468.00,
				OrderedItems: []entity.ApiOrderedItem{{ZohoID: "Z1", Price: 52.8455, Total: 422.764, Quantity: 8}},
			})
			if err != nil {
				t.Fatalf("UpdateOrder() error = %v", err)
			}
			if got := q.jobs["acc"].LatestStatus; got != tt.wantLatest {
				t.Errorf("pending letter latest_status = %d, want %d", got, tt.wantLatest)
			}
			if len(q.jobs) != tt.wantQueued {
				t.Errorf("%d job(s) in the queue, want %d", len(q.jobs), tt.wantQueued)
			}
		})
	}
}

// The stored body is what goes out; its JSON must be the shop's types.
func TestNewNotifyJobBody(t *testing.T) {
	job, err := entity.NewNotifyJob(entity.NewRejectedRequest("k", 18486, 7, entity.RejectOutOfStock, ""), "Z", 5, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(job.Body), &m); err != nil {
		t.Fatal(err)
	}
	if job.ToStatus != 7 || job.State != entity.NotifyPending {
		t.Errorf("to_status=%d state=%q", job.ToStatus, job.State)
	}
}
