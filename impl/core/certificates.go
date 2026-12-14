package core

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/lib/sl"
	"zohoclient/internal/services"
)

// CertificateRepository is the certificate sync's view of the shop database
// (oc_customer_certificate, read only, and this service's own zoho_certificate* tables).
type CertificateRepository interface {
	GetCertificatesToSync(limit int) ([]*entity.Certificate, error)
	CertificateUploadedFiles(certificateID int64) (map[string]bool, error)
	RecordCertificateFile(certificateID int64, file, contactID, attachmentID string) error
	SaveCertificateContact(certificateID int64, contactID string) error
	MarkCertificateSynced(certificateID int64, modified time.Time, syncErr string) error
	SetCertificateZohoState(certificateID int64, contactID, status, reason string) error
}

// CertificateZoho is what the certificate sync needs from Zoho.
type CertificateZoho interface {
	UpsertContact(contact *entity.ClientDetails) (string, error)
	UpdateContact(id string, fields map[string]any) error
	UploadContactAttachment(id, name string, content []byte) (string, error)
}

// CertificateQueue carries certificate statuses to the shop in the notify_queue collection.
type CertificateQueue interface {
	InsertNotifyJob(job *entity.NotifyJob) (bool, error)
	DueNotifyJobs(now time.Time, limit int) ([]*entity.NotifyJob, error)
	SaveNotifyJob(job *entity.NotifyJob) error
	// DropPendingCertificateJobs gives up the certificate's jobs still waiting except keep, so a
	// retried older status cannot land after a newer one.
	DropPendingCertificateJobs(certificateID int64, keep string) error
}

const certificateMaxAttempts = 30

// certificateReasonLimit is the length of the contact's reason field (textarea, 2000).
const certificateReasonLimit = 2000

// fileToken is how the shop names a stored file; anything else is not a file it wrote.
var fileToken = regexp.MustCompile(`^[a-zA-Z0-9]+$`)

// SetCertificateSync enables the certificate sync: the poller (shop → Zoho contact) and the
// status webhook (Zoho → shop, through the notify queue).
func (c *Core) SetCertificateSync(repo CertificateRepository, zoho CertificateZoho, queue CertificateQueue,
	notifier SiteNotifier, settings *config.CertificateSettings) {
	c.certRepo = repo
	c.certZoho = zoho
	c.certQueue = queue
	c.certNotifier = notifier
	c.certs = settings
	if c.readFile == nil {
		c.readFile = os.ReadFile
	}
	if c.notifyKick == nil {
		c.notifyKick = make(chan struct{}, 1)
	}
}

func (c *Core) certificatesEnabled() bool {
	return c.certs != nil && c.certRepo != nil && c.certZoho != nil && c.certQueue != nil && c.certNotifier != nil
}

// permanentError fails identically on every attempt until the row changes on the shop.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func permanent(format string, a ...any) error {
	return permanentError{fmt.Errorf(format, a...)}
}

// certificatePlan is what one row needs in Zoho.
type certificatePlan struct {
	// Fields to write on the contact; nil writes nothing.
	Fields map[string]any
	Status string
	Reason string
	// Upload are the files not yet attached.
	Upload []entity.CertificateFile
}

// planCertificate decides what a row due for sync needs. The contact's fields belong to the
// latest certificate of a customer, and are written only when they differ from what the contact
// holds as far as this service knows: the shop's echo of a status a manager set in Zoho is not
// pushed back. Files already attached are never attached again.
//
// loc is the shop's timezone: OpenCart sets the session time_zone to it, so a DATETIME holds that
// wall clock, while parseTime reads it as UTC.
func planCertificate(row *entity.Certificate, uploaded map[string]bool, s *config.CertificateSettings, loc *time.Location) (certificatePlan, error) {
	if row.FilesErr != nil {
		return certificatePlan{}, permanent("files: %v", row.FilesErr)
	}
	label, ok := s.StatusLabel(row.Status)
	if !ok {
		return certificatePlan{}, permanent("status %d: %w", row.Status, entity.ErrUnknownCertificateStatus)
	}
	plan := certificatePlan{Status: label, Reason: truncateRunes(strings.TrimSpace(row.AdminComment), certificateReasonLimit)}

	for _, f := range row.Files {
		if !fileToken.MatchString(f.File) {
			return certificatePlan{}, permanent("file %q: not a token the shop writes", f.File)
		}
		if !uploaded[f.File] {
			plan.Upload = append(plan.Upload, f)
		}
	}

	if !row.Latest || (row.ZohoStatus == plan.Status && row.ZohoReason == plan.Reason) {
		return plan, nil
	}
	fields := map[string]any{s.Fields.Status: plan.Status}
	if s.Fields.Reason != "" {
		fields[s.Fields.Reason] = plan.Reason
	}
	if s.Fields.Date != "" {
		fields[s.Fields.Date] = wallClock(row.DateAdded, loc).Format(time.RFC3339)
	}
	if s.Fields.CertificateID != "" {
		fields[s.Fields.CertificateID] = row.CertificateID
	}
	if s.Fields.SiteCustomerID != "" && row.CustomerID > 0 {
		fields[s.Fields.SiteCustomerID] = row.CustomerID
	}
	plan.Fields = fields
	return plan, nil
}

// certificateContactDetails is who the certificate belongs to: the account's data when there is
// one, otherwise what the guest typed into the upload form.
func certificateContactDetails(row *entity.Certificate) *entity.ClientDetails {
	d := &entity.ClientDetails{Email: row.Email, Phone: row.Telephone}
	d.FirstName, d.LastName = splitName(row.Name)
	if row.CustomerID > 0 && (row.CustomerEmail != "" || row.CustomerTelephone != "") {
		d = &entity.ClientDetails{
			FirstName: row.CustomerFirstName,
			LastName:  row.CustomerLastName,
			Email:     row.CustomerEmail,
			Phone:     row.CustomerTelephone,
		}
	}
	d.TrimSpaces()
	// A new contact needs a Last_Name; a lone name goes there.
	if d.LastName == "" {
		d.FirstName, d.LastName = "", d.FirstName
	}
	return d
}

// wallClock re-reads the digits of a DATETIME scanned as UTC in the shop's timezone.
func wallClock(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func splitName(name string) (first, last string) {
	parts := strings.Fields(name)
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return parts[0], ""
	default:
		return parts[0], strings.Join(parts[1:], " ")
	}
}

// usableZohoID: placeholders like "[ERR]" are not record ids.
func usableZohoID(id string) bool {
	return id != "" && !strings.HasPrefix(id, "[")
}

// ProcessCertificates pushes new and changed certificates to the customers' Zoho contacts.
func (c *Core) ProcessCertificates() {
	log := c.log.With(sl.Module("certificates"))

	rows, err := c.certRepo.GetCertificatesToSync(c.certs.BatchLimit)
	if err != nil {
		log.With(sl.Err(err)).Error("fetch certificates")
		return
	}
	if len(rows) == 0 {
		return
	}
	log.Info("processing certificates", slog.Int("count", len(rows)))

	for _, row := range rows {
		select {
		case <-c.stopCh:
			return
		default:
		}
		rlog := log.With(
			slog.Int64("certificate_id", row.CertificateID),
			slog.Int64("customer_id", row.CustomerID),
		)
		err := c.syncCertificate(rlog, row)
		var perm permanentError
		switch {
		case err == nil:
			if err = c.certRepo.MarkCertificateSynced(row.CertificateID, row.DateModified, ""); err != nil {
				rlog.With(sl.Err(err)).Error("certificate synced but not marked, it will be sent again")
			}
		case errors.As(err, &perm):
			rlog.With(sl.Err(err)).Error("certificate not synced: fix the data on the shop, the row is retried once it changes")
			if err = c.certRepo.MarkCertificateSynced(row.CertificateID, row.DateModified, err.Error()); err != nil {
				rlog.With(sl.Err(err)).Error("certificate failure not recorded")
			}
		default:
			rlog.With(sl.Err(err)).Warn("certificate not synced, will retry")
		}
	}
}

func (c *Core) syncCertificate(log *slog.Logger, row *entity.Certificate) error {
	uploaded, err := c.certRepo.CertificateUploadedFiles(row.CertificateID)
	if err != nil {
		return err
	}
	var loc *time.Location
	if c.site != nil {
		loc = c.site.Location
	}
	plan, err := planCertificate(row, uploaded, c.certs, loc)
	if err != nil {
		return err
	}
	if plan.Fields == nil && len(plan.Upload) == 0 {
		log.Debug("certificate unchanged in Zoho terms")
		return nil
	}

	contactID, err := c.certificateContact(row)
	if err != nil {
		return err
	}
	log = log.With(slog.String("contact_id", contactID))

	for _, f := range plan.Upload {
		path := filepath.Join(c.certs.FilesDir, strconv.FormatInt(row.CustomerID, 10), f.File)
		content, err := c.readFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return permanent("file %s (%s) not found", f.File, f.Name)
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", f.File, err)
		}
		name := f.Name
		if strings.TrimSpace(name) == "" {
			name = f.File
		}
		attachmentID, err := c.certZoho.UploadContactAttachment(contactID, name, content)
		if err != nil {
			return fmt.Errorf("attach %s: %w", name, err)
		}
		if err = c.certRepo.RecordCertificateFile(row.CertificateID, f.File, contactID, attachmentID); err != nil {
			// The file is in Zoho; the next attempt will not know and attach it again.
			log.With(sl.Err(err), slog.String("file", name)).Error("attachment uploaded but not recorded")
			return err
		}
		log.With(slog.String("file", name), slog.String("attachment_id", attachmentID)).Info("certificate file attached")
	}

	if plan.Fields != nil {
		if err = c.certZoho.UpdateContact(contactID, plan.Fields); err != nil {
			if errors.Is(err, services.ErrContactInvalidData) {
				return permanentError{err}
			}
			return fmt.Errorf("update contact: %w", err)
		}
		if err = c.certRepo.SetCertificateZohoState(row.CertificateID, contactID, plan.Status, plan.Reason); err != nil {
			log.With(sl.Err(err)).Warn("contact updated, state not recorded: it will be written again")
		}
		log.With(slog.String("status", plan.Status)).Info("certificate written to contact")
	}
	return nil
}

// certificateContact finds the contact: the one the certificate already went to, the customer's
// own, or an upsert by email/phone (which matches an existing contact rather than creating one).
func (c *Core) certificateContact(row *entity.Certificate) (string, error) {
	if usableZohoID(row.ContactID) {
		return row.ContactID, nil
	}
	if usableZohoID(row.CustomerZohoID) {
		if err := c.certRepo.SaveCertificateContact(row.CertificateID, row.CustomerZohoID); err != nil {
			return "", err
		}
		return row.CustomerZohoID, nil
	}
	details := certificateContactDetails(row)
	if details.Email == "" && entity.UsablePhone(details.Phone) == "" {
		return "", permanent("no email or phone to find the contact by")
	}
	id, err := c.certZoho.UpsertContact(details)
	if err != nil {
		if errors.Is(err, services.ErrContactInvalidData) {
			return "", permanentError{err}
		}
		return "", fmt.Errorf("upsert contact: %w", err)
	}
	if id == "" {
		return "", fmt.Errorf("upsert contact: empty id")
	}
	if err = c.certRepo.SaveCertificateContact(row.CertificateID, id); err != nil {
		return "", err
	}
	return id, nil
}

// UpdateCertificateStatus takes a manager's verdict from Zoho and queues it for the shop.
func (c *Core) UpdateCertificateStatus(u *entity.CertificateStatusUpdate) error {
	if !c.certificatesEnabled() {
		return fmt.Errorf("certificate sync is off")
	}
	status, err := c.certs.StatusByLabel(u.Status)
	if err != nil {
		return err
	}
	label, _ := c.certs.StatusLabel(status)
	log := c.log.With(
		sl.Module("certificates"),
		slog.Int64("certificate_id", u.CertificateID),
		slog.String("contact_id", u.ContactID),
		slog.Int64("customer_id", u.CustomerID),
		slog.String("status", label),
	)
	if c.dryRun {
		log.Info("DRY RUN: certificate status not sent to the shop")
		return nil
	}

	ver := u.ModifiedTime
	if ver == "" {
		ver = time.Now().UTC().Format("20060102T150405.000000000Z")
	}
	key := fmt.Sprintf("zoho-cert-%d-%s", u.CertificateID, ver)
	reason := truncateRunes(u.Reason, certificateReasonLimit)
	req := entity.CertificateStatusRequest{CertificateID: u.CertificateID, Status: status, AdminComment: reason}
	job, err := entity.NewCertificateJob(key, req, u.ContactID, time.Now())
	if err != nil {
		return err
	}
	// Insert first: a redelivery of the same change carries the same key and must leave the job it
	// already queued alone.
	inserted, err := c.certQueue.InsertNotifyJob(job)
	if err != nil {
		return fmt.Errorf("queue certificate status: %w", err)
	}
	if !inserted {
		log.With(slog.String("key", key)).Debug("certificate status already queued")
		return nil
	}
	if err = c.certQueue.DropPendingCertificateJobs(u.CertificateID, key); err != nil {
		log.With(sl.Err(err)).Warn("older pending certificate statuses not dropped")
	}
	if err = c.certRepo.SetCertificateZohoState(u.CertificateID, u.ContactID, label, reason); err != nil {
		log.With(sl.Err(err)).Warn("certificate state not recorded: the shop's update will be written back to Zoho")
	}
	log.With(slog.String("key", key)).Info("certificate status queued for the shop")
	select {
	case c.notifyKick <- struct{}{}:
	default:
	}
	return nil
}

// classifyCertificate: the shop answers 200 "updated" once the row holds the status; 422 means
// the request is wrong (no such certificate) and a repeat cannot help.
func classifyCertificate(resp *entity.NotifyResponse, transportErr error) notifyOutcome {
	if transportErr != nil || resp == nil {
		return notifyRetry
	}
	switch code := resp.HTTPCode; {
	case code == 200 && resp.Status == "updated":
		return notifyDone
	case code == 200, code == 401, code == 403, code == 404, code == 409, code >= 500:
		return notifyRetry
	default:
		return notifyFail
	}
}

func (c *Core) processCertificateJob(job *entity.NotifyJob) {
	log := c.log.With(
		sl.Module("certificates.notify"),
		slog.Int64("certificate_id", job.CertificateID),
		slog.String("contact_id", job.ZohoID),
		slog.String("key", job.Key),
	)
	job.Attempts++
	resp, err := c.certNotifier.Notify([]byte(job.Body))
	outcome := classifyCertificate(resp, err)

	now := time.Now()
	job.UpdatedAt = now
	if err != nil {
		job.LastHTTP, job.LastStatus, job.LastError = 0, "", err.Error()
	} else {
		job.LastHTTP, job.LastStatus, job.LastError = resp.HTTPCode, resp.Status, resp.Error
		if resp.ErrorCode != "" {
			job.LastError = fmt.Sprintf("%s %s: %s", resp.ErrorCode, resp.Field, resp.Error)
		}
	}
	if outcome == notifyRetry && job.Attempts >= certificateMaxAttempts {
		outcome = notifyFail
	}
	log = log.With(
		slog.Int("http", job.LastHTTP),
		slog.Int("attempt", job.Attempts),
		slog.String("outcome", outcome.String()),
	)
	if job.LastError != "" {
		log = log.With(slog.String("error", job.LastError))
	}

	switch outcome {
	case notifyDone:
		job.State = entity.NotifyDone
		log.Info("certificate status applied on the shop")
	case notifyRetry:
		job.NextAt = now.Add(notifyBackoff(job.Attempts))
		log.With(slog.Time("next_at", job.NextAt)).Warn("certificate status not applied, will retry")
	default:
		job.State = entity.NotifyFailed
		log.Error("certificate status given up: the shop still shows the old status")
	}
	if err := c.certQueue.SaveNotifyJob(job); err != nil {
		log.With(sl.Err(err)).Error("certificate job state not saved, it will be sent again")
	}
}
