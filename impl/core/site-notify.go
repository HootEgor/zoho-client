package core

import (
	"fmt"
	"log/slog"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/lib/sl"
)

// SiteNotifier posts a prepared body to the shop's api/notify endpoint.
type SiteNotifier interface {
	Notify(body []byte) (*entity.NotifyResponse, error)
}

// NotifyQueue is the persistent queue of api/notify calls (Mongo notify_queue).
type NotifyQueue interface {
	InsertNotifyJob(job *entity.NotifyJob) (bool, error)
	NotifyJobHandled(orderID int64, mailCode string) (bool, error)
	DueNotifyJobs(now time.Time, limit int) ([]*entity.NotifyJob, error)
	SaveNotifyJob(job *entity.NotifyJob) error
	SupersedeNotifyJobs(orderID int64, status int) error
	NotifyJobLatestStatus(key string) (int, error)
}

// NotifySettings decides which status changes send a letter.
type NotifySettings struct {
	// Since: orders placed before it get no letter.
	Since time.Time
	// AcceptedStatus sends letter 2 on entry.
	AcceptedStatus int
	MaxAttempts    int
}

const (
	notifyWorkerInterval = 30 * time.Second
	notifyBatch          = 20
	notifyBackoffMax     = 30 * time.Minute
	// notifyEarlyWrite: after this many failed attempts (~7 min) the status is written directly so
	// the order does not wait for the shop; the letter keeps retrying.
	notifyEarlyWrite = 3
)

// SetSiteNotifier switches status changes that carry a letter over to the shop's endpoint.
func (c *Core) SetSiteNotifier(n SiteNotifier, q NotifyQueue, s NotifySettings) {
	if s.MaxAttempts <= 0 {
		s.MaxAttempts = 30
	}
	c.notifier = n
	c.notifyQueue = q
	c.notifySettings = s
	if c.notifyKick == nil {
		c.notifyKick = make(chan struct{}, 1)
	}
}

func (c *Core) notifyEnabled() bool {
	return c.notifier != nil && c.notifyQueue != nil
}

// planNotify returns the api/notify request an inbound status change calls for, or nil when the
// status is to be written straight to MySQL as before. The trigger matrix is T9360ed54:
//   - entry into AcceptedStatus («Перевірка та збір») → letter 2. Also when the order already sits
//     there: 1C moves it to 5 in OpenCart itself, so the webhook usually sees no transition; the
//     shop sends this letter once per order and answers a repeat with duplicate.
//   - entry into the canceled status with a DeclineReason → letter 3. A cancellation without one is
//     not a refusal to accept (the customer withdrew, a duplicate order) and sends nothing.
//
// «Доукомплектація» (letter 4) waits for Zoho fields carrying the offer type and term; letter 5
// belongs to the 7-day timer (expired-unpaid.go).
func (c *Core) planNotify(log *slog.Logger, order *entity.ApiOrder, orderId int64,
	params *entity.CheckoutParams, fromStatus, toStatus int, modified time.Time) *entity.NotifyRequest {
	if !c.notifyEnabled() {
		return nil
	}
	if !c.notifySettings.Since.IsZero() && params.Created.Before(c.notifySettings.Since) {
		return nil
	}

	key := func(code string) string {
		ver := "s" + fmt.Sprint(toStatus)
		if !modified.IsZero() {
			ver = modified.UTC().Format("20060102T150405Z")
		}
		return fmt.Sprintf("zoho-%s-%s-%s", order.ZohoID, code, ver)
	}

	var req *entity.NotifyRequest
	switch {
	case toStatus == c.notifySettings.AcceptedStatus:
		req = entity.NewAcceptedRequest(key(entity.MailAccepted), orderId, toStatus)
	case toStatus == c.site.StatusCanceled && fromStatus != toStatus:
		reason := order.Reason()
		if reason == "" {
			return nil
		}
		code, ok := entity.RejectionReasonCode(reason)
		if !ok {
			log.With(slog.String("decline_reason", reason)).
				Error("letter 3 not sent: DeclineReason has no rejection_reason code, status written directly")
			return nil
		}
		if code == entity.RejectOther {
			log.With(slog.String("decline_reason", reason)).
				Error("letter 3 not sent: reason «інше» needs a text Zoho does not carry, status written directly")
			return nil
		}
		req = entity.NewRejectedRequest(key(entity.MailRejected), orderId, toStatus, code, "")
	default:
		return nil
	}

	handled, err := c.notifyQueue.NotifyJobHandled(orderId, req.MailCode)
	if err != nil {
		log.With(sl.Err(err), slog.String("mail_code", req.MailCode)).
			Error("notify queue unavailable, status written directly without a letter")
		return nil
	}
	if handled {
		log.With(slog.String("mail_code", req.MailCode)).Debug("letter already queued or sent for this order")
		return nil
	}
	return req
}

// enqueueNotify stores the call and wakes the worker. false means it is not queued and the caller
// must write the status itself, so the order never stays behind Zoho.
func (c *Core) enqueueNotify(log *slog.Logger, req *entity.NotifyRequest, zohoID string, fromStatus int) bool {
	log = log.With(
		slog.String("mail_code", req.MailCode),
		slog.String("idempotency_key", req.IdempotencyKey),
	)
	job, err := entity.NewNotifyJob(req, zohoID, fromStatus, time.Now())
	if err != nil {
		log.With(sl.Err(err)).Error("letter not queued: invalid notify request, status written directly")
		return false
	}
	inserted, err := c.notifyQueue.InsertNotifyJob(job)
	if err != nil {
		log.With(sl.Err(err)).Error("letter not queued: notify queue unavailable, status written directly")
		return false
	}
	if !inserted {
		// planNotify skips orders with a pending or done job, so the key belongs to a job that was
		// given up: the shop will not take it again, the status is ours to write.
		log.Warn("letter not queued: this key was already given up, status written directly")
		return false
	}
	log.With(slog.Int("status_to", job.ToStatus)).Info("letter queued for the shop")
	select {
	case c.notifyKick <- struct{}{}:
	default:
	}
	return true
}

// startNotifyWorker runs the queue in one goroutine, so no job is ever sent twice concurrently.
// Order letters and certificate statuses share it.
func (c *Core) startNotifyWorker() {
	if (!c.notifyEnabled() && !c.certificatesEnabled()) || c.dryRun {
		return
	}
	go func() {
		ticker := time.NewTicker(notifyWorkerInterval)
		defer ticker.Stop()
		for {
			c.processNotifyQueue()
			select {
			case <-c.stopCh:
				return
			case <-ticker.C:
			case <-c.notifyKick:
			}
		}
	}()
}

func (c *Core) processNotifyQueue() {
	var queue interface {
		DueNotifyJobs(now time.Time, limit int) ([]*entity.NotifyJob, error)
	}
	switch {
	case c.notifyEnabled():
		queue = c.notifyQueue
	case c.certificatesEnabled():
		queue = c.certQueue
	default:
		return
	}
	jobs, err := queue.DueNotifyJobs(time.Now(), notifyBatch)
	if err != nil {
		c.log.With(sl.Err(err)).Warn("notify queue read failed")
		return
	}
	for _, job := range jobs {
		select {
		case <-c.stopCh:
			return
		default:
		}
		switch {
		case job.Kind == entity.NotifyKindCertificate:
			if c.certificatesEnabled() {
				c.processCertificateJob(job)
			}
		case c.notifyEnabled():
			c.processNotifyJob(job)
		}
	}
}

type notifyOutcome int

const (
	notifyDone notifyOutcome = iota
	notifyRetry
	notifyFail
)

func (o notifyOutcome) String() string {
	switch o {
	case notifyDone:
		return "done"
	case notifyRetry:
		return "retry"
	default:
		return "failed"
	}
}

// classifyNotify decides what an answer of the endpoint means for the job. A missing answer, a 5xx
// (the mail did not go out) and 409 in_progress are retried with the same key. 401/403 are
// retried too, like 404: a key, an IP list or a URL is fixed by configuration, and the event must
// survive that.
// 409 idempotency_key_reused, 422 and anything else mean the request itself is wrong; repeating it
// cannot help.
func classifyNotify(resp *entity.NotifyResponse, transportErr error) notifyOutcome {
	if transportErr != nil || resp == nil {
		return notifyRetry
	}
	switch code := resp.HTTPCode; {
	case code == 200:
		if resp.Status == "sent" || resp.Status == "duplicate" {
			return notifyDone
		}
		return notifyRetry
	case code == 409:
		if resp.Error == "in_progress" {
			return notifyRetry
		}
		return notifyFail
	case code == 401, code == 403, code == 404, code >= 500:
		return notifyRetry
	default:
		return notifyFail
	}
}

func notifyBackoff(attempt int) time.Duration {
	d := time.Minute
	for i := 1; i < attempt && d < notifyBackoffMax; i++ {
		d *= 2
	}
	return min(d, notifyBackoffMax)
}

func (c *Core) processNotifyJob(job *entity.NotifyJob) {
	log := c.log.With(
		sl.Module("core.notify"),
		slog.Int64("order_id", job.OrderID),
		slog.String("zoho_id", job.ZohoID),
		slog.String("mail_code", job.MailCode),
		slog.Int("status_to", job.ToStatus),
		slog.String("idempotency_key", job.Key),
	)

	if job.MailCode == entity.MailExpiredUnpaid {
		if why := c.expiredUnpaidStale(job); why != "" {
			job.State = entity.NotifyFailed
			job.LastError = "dropped: " + why
			job.UpdatedAt = time.Now()
			log.With(slog.String("reason", why)).Info("expired_unpaid dropped before sending")
			if err := c.notifyQueue.SaveNotifyJob(job); err != nil {
				log.With(sl.Err(err)).Error("notify job state not saved")
			}
			return
		}
	}

	job.Attempts++
	resp, err := c.notifier.Notify([]byte(job.Body))
	outcome := classifyNotify(resp, err)

	now := time.Now()
	job.UpdatedAt = now
	job.LastError = ""
	if err != nil {
		job.LastHTTP, job.LastStatus, job.LastError = 0, "", err.Error()
	} else {
		job.LastHTTP, job.LastStatus, job.LogID = resp.HTTPCode, resp.Status, resp.LogID
		job.LastError = resp.Error
		if resp.ErrorCode != "" {
			job.LastError = fmt.Sprintf("%s %s: %s", resp.ErrorCode, resp.Field, resp.Error)
		}
	}
	if outcome == notifyRetry && job.Attempts >= c.notifySettings.MaxAttempts {
		outcome = notifyFail
	}

	log = log.With(
		slog.Int("http", job.LastHTTP),
		slog.String("status", job.LastStatus),
		slog.Int64("log_id", job.LogID),
		slog.Int("attempt", job.Attempts),
		slog.String("outcome", outcome.String()),
	)
	if job.LastError != "" {
		log = log.With(slog.String("error", job.LastError))
	}

	// Read after the call: a webhook that arrived while it was in flight has recorded its status on
	// the job by now, and the shop has applied (or not) ToStatus.
	if latest, err := c.notifyQueue.NotifyJobLatestStatus(job.Key); err == nil {
		job.LatestStatus = latest
	}
	current := -1
	if _, params, err := c.repo.OrderSearchId(job.OrderID); err == nil && params != nil {
		current = params.StatusId
	}

	switch outcome {
	case notifyDone:
		job.State = entity.NotifyDone
		log.Info("site notify")
		c.reconcileNotifyStatus(log, job, current)
	case notifyRetry:
		job.NextAt = now.Add(notifyBackoff(job.Attempts))
		log.With(slog.Time("next_at", job.NextAt)).Warn("site notify failed, will retry")
		if job.Attempts >= notifyEarlyWrite {
			c.reconcileNotifyStatus(log, job, current)
		}
	default:
		job.State = entity.NotifyFailed
		log.Error("site notify given up: letter not sent")
		c.reconcileNotifyStatus(log, job, current)
	}

	if err := c.notifyQueue.SaveNotifyJob(job); err != nil {
		log.With(sl.Err(err)).Error("notify job state not saved, it will be sent again")
	}
}

// reconcileNotifyStatus keeps OpenCart's status where Zoho last put it. current is the order's
// status read after the call. A later webhook's status (LatestStatus) always wins over ToStatus.
//   - sent: the shop applied ToStatus; if a later webhook moved the order on, put that back.
//   - duplicate, given up, or still retrying: the shop did not touch the status. Write the later
//     webhook's status, or ToStatus if the order is still where it was when the event arrived.
func (c *Core) reconcileNotifyStatus(log *slog.Logger, job *entity.NotifyJob, current int) {
	if job.ToStatus <= 0 || current < 0 || c.dryRun {
		return
	}
	var target int
	var comment string
	sent := job.State == entity.NotifyDone && job.LastStatus == "sent"
	switch {
	case job.LatestStatus > 0 && job.LatestStatus != job.ToStatus:
		if current == job.LatestStatus {
			return
		}
		target, comment = job.LatestStatus, "Restored via API after a delayed letter"
	case sent || job.StatusWritten || job.LatestStatus == job.ToStatus:
		return
	case job.MailCode == entity.MailExpiredUnpaid:
		// The cancellation is the letter's own consequence: without the letter it is not made.
		return
	case current == job.FromStatus && current != job.ToStatus:
		target, comment = job.ToStatus, "Updated via API"
		job.StatusWritten = true
	default:
		return
	}
	if err := c.repo.ChangeOrderStatus(job.OrderID, int64(target), comment); err != nil {
		job.StatusWritten = false
		log.With(sl.Err(err), slog.Int("status_set", target)).Error("status not written after site notify")
		return
	}
	log.With(slog.Int("status_set", target)).Info("status written directly after site notify")
}

// supersedeNotify records a status a webhook resolved without a letter on the order's pending
// jobs, so a letter still in the queue cannot leave the order on an older status.
func (c *Core) supersedeNotify(log *slog.Logger, orderId int64, status int) {
	if !c.notifyEnabled() || c.dryRun {
		return
	}
	if err := c.notifyQueue.SupersedeNotifyJobs(orderId, status); err != nil {
		log.With(sl.Err(err)).Warn("notify queue: later status not recorded on pending letters")
	}
}
