package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

func certTestSettings(t *testing.T) *config.CertificateSettings {
	t.Helper()
	cfg := &config.Config{}
	cfg.Certificates.Enabled = true
	cfg.Certificates.FilesDir = "/upload/certificates"
	cfg.Certificates.SiteURL = "https://shop/index.php?route=api/notify/certificate"
	cfg.Certificates.Fields.SiteCustomerID = "Site_Customer_ID"
	cfg.Certificates.Fields.Status = "Certificate_Status"
	cfg.Certificates.Fields.Reason = "Certificate_Reason"
	cfg.Certificates.Fields.Date = "Certificate_Date"
	cfg.Certificates.Fields.CertificateID = "Certificate_ID"
	s, err := cfg.CertificateSettings()
	if err != nil {
		t.Fatalf("CertificateSettings() = %v", err)
	}
	return s
}

// certAdded is a DATETIME as parseTime reads it: the shop's wall clock labelled UTC.
var certAdded = time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)

var warsaw, _ = time.LoadLocation("Europe/Warsaw")

func certRow(mod ...func(*entity.Certificate)) *entity.Certificate {
	r := &entity.Certificate{
		CertificateID: 7,
		CustomerID:    45,
		Name:          "Anna Kowalska",
		Email:         "anna@example.com",
		Telephone:     "+44 7700 900123",
		Files: []entity.CertificateFile{
			{Name: "diploma.pdf", File: "a1b2c3", Size: 100},
			{Name: "licence.jpg", File: "d4e5f6", Size: 200},
		},
		Status:       entity.CertificatePending,
		DateAdded:    certAdded,
		DateModified: certAdded,
		Latest:       true,
	}
	for _, m := range mod {
		m(r)
	}
	return r
}

// TestPlanCertificate pins which rows write the contact's fields and which files go to Zoho.
func TestPlanCertificate(t *testing.T) {
	s := certTestSettings(t)
	allFields := map[string]any{
		"Certificate_Status": "Очікує перевірки",
		"Certificate_Reason": "",
		"Certificate_Date":   "2026-12-10T09:30:00+01:00",
		"Certificate_ID":     int64(7),
		"Site_Customer_ID":   int64(45),
	}

	tests := []struct {
		name       string
		row        *entity.Certificate
		uploaded   map[string]bool
		wantFields map[string]any
		wantUpload []string
		wantErr    error
		permanent  bool
	}{
		{
			name:       "new upload: fields and every file",
			row:        certRow(),
			wantFields: allFields,
			wantUpload: []string{"a1b2c3", "d4e5f6"},
		},
		{
			name: "guest: no site customer id",
			row:  certRow(func(r *entity.Certificate) { r.CustomerID = 0 }),
			wantFields: map[string]any{
				"Certificate_Status": "Очікує перевірки",
				"Certificate_Reason": "",
				"Certificate_Date":   "2026-12-10T09:30:00+01:00",
				"Certificate_ID":     int64(7),
			},
			wantUpload: []string{"a1b2c3", "d4e5f6"},
		},
		{
			name: "repeat of a synced row: nothing",
			row: certRow(func(r *entity.Certificate) {
				r.Synced, r.ZohoStatus = true, "Очікує перевірки"
			}),
			uploaded: map[string]bool{"a1b2c3": true, "d4e5f6": true},
		},
		{
			name:       "one file attached before a failure: only the other",
			row:        certRow(func(r *entity.Certificate) { r.Synced, r.ZohoStatus = true, "Очікує перевірки" }),
			uploaded:   map[string]bool{"a1b2c3": true},
			wantUpload: []string{"d4e5f6"},
		},
		{
			name: "rejected in the shop admin: status and reason pushed",
			row: certRow(func(r *entity.Certificate) {
				r.Synced, r.ZohoStatus = true, "Очікує перевірки"
				r.Status, r.AdminComment = entity.CertificateRejected, "  нечитабельний скан "
			}),
			uploaded: map[string]bool{"a1b2c3": true, "d4e5f6": true},
			wantFields: map[string]any{
				"Certificate_Status": "Відхилений / Потрібне уточнення",
				"Certificate_Reason": "нечитабельний скан",
				"Certificate_Date":   "2026-12-10T09:30:00+01:00",
				"Certificate_ID":     int64(7),
				"Site_Customer_ID":   int64(45),
			},
		},
		{
			name: "shop echoes a verdict set in Zoho: not written back",
			row: certRow(func(r *entity.Certificate) {
				r.Synced, r.ZohoStatus, r.ZohoReason = true, "Відхилений / Потрібне уточнення", "прострочений"
				r.Status, r.AdminComment = entity.CertificateRejected, "прострочений"
			}),
			uploaded: map[string]bool{"a1b2c3": true, "d4e5f6": true},
		},
		{
			name:       "older certificate of the customer: files only",
			row:        certRow(func(r *entity.Certificate) { r.Latest = false }),
			wantUpload: []string{"a1b2c3", "d4e5f6"},
		},
		{
			name: "reason longer than the Zoho field: cut to 2000",
			row: certRow(func(r *entity.Certificate) {
				r.Synced, r.ZohoStatus = true, "Очікує перевірки"
				r.Status, r.AdminComment = entity.CertificateRejected, strings.Repeat("я", 2100)
			}),
			uploaded: map[string]bool{"a1b2c3": true, "d4e5f6": true},
			wantFields: map[string]any{
				"Certificate_Status": "Відхилений / Потрібне уточнення",
				"Certificate_Reason": strings.Repeat("я", 2000),
				"Certificate_Date":   "2026-12-10T09:30:00+01:00",
				"Certificate_ID":     int64(7),
				"Site_Customer_ID":   int64(45),
			},
		},
		{
			name:      "unknown status",
			row:       certRow(func(r *entity.Certificate) { r.Status = 9 }),
			wantErr:   entity.ErrUnknownCertificateStatus,
			permanent: true,
		},
		{
			name: "file token the shop never writes",
			row: certRow(func(r *entity.Certificate) {
				r.Files = []entity.CertificateFile{{Name: "x.pdf", File: "../../etc/passwd"}}
			}),
			permanent: true,
		},
		{
			name:      "files column unreadable",
			row:       certRow(func(r *entity.Certificate) { r.FilesErr = errors.New("bad json") }),
			permanent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planCertificate(tt.row, tt.uploaded, s, warsaw)
			if tt.permanent || tt.wantErr != nil {
				var perm permanentError
				if !errors.As(err, &perm) {
					t.Fatalf("err = %v, want a permanent error", err)
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("planCertificate() = %v", err)
			}
			if !reflect.DeepEqual(plan.Fields, tt.wantFields) {
				t.Errorf("fields = %v, want %v", plan.Fields, tt.wantFields)
			}
			var got []string
			for _, f := range plan.Upload {
				got = append(got, f.File)
			}
			if !reflect.DeepEqual(got, tt.wantUpload) {
				t.Errorf("upload = %v, want %v", got, tt.wantUpload)
			}
		})
	}
}

type fakeCertRepo struct {
	rows     []*entity.Certificate
	uploaded map[int64]map[string]bool
	contacts map[int64]string
	synced   map[int64]string // certificate_id -> error recorded
	state    map[int64][2]string
}

func newFakeCertRepo(rows ...*entity.Certificate) *fakeCertRepo {
	return &fakeCertRepo{
		rows:     rows,
		uploaded: map[int64]map[string]bool{},
		contacts: map[int64]string{},
		synced:   map[int64]string{},
		state:    map[int64][2]string{},
	}
}

// GetCertificatesToSync hands out every row with what the store now knows about it, as the
// query's joins would.
func (f *fakeCertRepo) GetCertificatesToSync(int) ([]*entity.Certificate, error) {
	var out []*entity.Certificate
	for _, r := range f.rows {
		c := *r
		c.ContactID = f.contacts[c.CertificateID]
		if st, ok := f.state[c.CertificateID]; ok {
			c.Synced, c.ZohoStatus, c.ZohoReason = true, st[0], st[1]
		}
		out = append(out, &c)
	}
	return out, nil
}

func (f *fakeCertRepo) CertificateUploadedFiles(id int64) (map[string]bool, error) {
	out := map[string]bool{}
	for k := range f.uploaded[id] {
		out[k] = true
	}
	return out, nil
}

func (f *fakeCertRepo) RecordCertificateFile(id int64, file, _, _ string) error {
	if f.uploaded[id] == nil {
		f.uploaded[id] = map[string]bool{}
	}
	f.uploaded[id][file] = true
	return nil
}

func (f *fakeCertRepo) SaveCertificateContact(id int64, contact string) error {
	f.contacts[id] = contact
	return nil
}

func (f *fakeCertRepo) MarkCertificateSynced(id int64, _ time.Time, syncErr string) error {
	f.synced[id] = syncErr
	return nil
}

func (f *fakeCertRepo) SetCertificateZohoState(id int64, contact, status, reason string) error {
	if contact != "" {
		f.contacts[id] = contact
	}
	f.state[id] = [2]string{status, reason}
	return nil
}

type fakeCertZoho struct {
	upserts     int
	upserted    entity.ClientDetails
	updates     []map[string]any
	attachments []string // contact/name
	failOn      string   // file name whose upload fails once
}

func (z *fakeCertZoho) UpsertContact(d *entity.ClientDetails) (string, error) {
	z.upserts++
	z.upserted = *d
	return "C-1", nil
}

func (z *fakeCertZoho) UpdateContact(id string, fields map[string]any) error {
	z.updates = append(z.updates, fields)
	return nil
}

func (z *fakeCertZoho) UploadContactAttachment(id, name string, _ []byte) (string, error) {
	if name == z.failOn {
		z.failOn = ""
		return "", errors.New("zoho 500")
	}
	z.attachments = append(z.attachments, id+"/"+name)
	return fmt.Sprintf("A-%d", len(z.attachments)), nil
}

type fakeCertQueue struct {
	fakeNotifyQueue
	dropped []int64
}

func (q *fakeCertQueue) DropPendingCertificateJobs(id int64, keep string) error {
	q.dropped = append(q.dropped, id)
	for _, j := range q.jobs {
		if j.CertificateID == id && j.State == entity.NotifyPending && j.Key != keep {
			j.State = entity.NotifyFailed
		}
	}
	return nil
}

func certTestCore(t *testing.T, repo *fakeCertRepo, z *fakeCertZoho, q *fakeCertQueue, n *fakeNotifier) *Core {
	t.Helper()
	c := &Core{
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		stopCh: make(chan struct{}),
	}
	if q == nil {
		q = &fakeCertQueue{fakeNotifyQueue: *newFakeNotifyQueue()}
	}
	if n == nil {
		n = &fakeNotifier{}
	}
	c.SetCertificateSync(repo, z, q, n, certTestSettings(t))
	c.readFile = func(name string) ([]byte, error) {
		if name == "/upload/certificates/45/missing" {
			return nil, os.ErrNotExist
		}
		return []byte("content of " + name), nil
	}
	return c
}

// TestProcessCertificates_NoDuplicateAttachments: a row picked up again — a repeat tick, a status
// change, a retry after a failed upload — never attaches a file twice.
func TestProcessCertificates_NoDuplicateAttachments(t *testing.T) {
	row := certRow()
	repo := newFakeCertRepo(row)
	z := &fakeCertZoho{failOn: "licence.jpg"}
	c := certTestCore(t, repo, z, nil, nil)

	// 1st pass: the second upload fails, the row stays unsynced.
	c.ProcessCertificates()
	if _, ok := repo.synced[7]; ok {
		t.Fatalf("row marked synced after a failed upload")
	}
	// 2nd pass: only the file that failed; 3rd: nothing at all.
	c.ProcessCertificates()
	c.ProcessCertificates()
	// The shop admin rejects it: the status goes to Zoho, the files do not again.
	row.Status, row.AdminComment = entity.CertificateRejected, "не той документ"
	c.ProcessCertificates()

	want := []string{"C-1/diploma.pdf", "C-1/licence.jpg"}
	sort.Strings(z.attachments)
	if !reflect.DeepEqual(z.attachments, want) {
		t.Errorf("attachments = %v, want %v", z.attachments, want)
	}
	if z.upserts != 1 {
		t.Errorf("contact upserted %d times, want 1: a retry must reuse the contact found first", z.upserts)
	}
	if len(z.updates) != 2 {
		t.Fatalf("contact updated %d times, want 2 (upload, rejection)", len(z.updates))
	}
	if got := z.updates[1]["Certificate_Status"]; got != "Відхилений / Потрібне уточнення" {
		t.Errorf("second update status = %v, want Відхилений", got)
	}
	if errText, ok := repo.synced[7]; !ok || errText != "" {
		t.Errorf("synced = %q, %v; want marked without error", errText, ok)
	}
}

func TestProcessCertificates_ContactLookup(t *testing.T) {
	tests := []struct {
		name        string
		row         *entity.Certificate
		wantUpserts int
		wantContact string
		wantDetails entity.ClientDetails
		wantErrMark bool
	}{
		{
			name:        "customer already in Zoho: its contact, no upsert",
			row:         certRow(func(r *entity.Certificate) { r.CustomerZohoID = "Z-45" }),
			wantContact: "Z-45",
		},
		{
			name: "customer placeholder is not an id: upsert with the account's data",
			row: certRow(func(r *entity.Certificate) {
				r.CustomerZohoID = "[ERR]"
				r.CustomerFirstName, r.CustomerLastName, r.CustomerEmail = "Anna", "K", "a@acc.com"
			}),
			wantUpserts: 1,
			wantContact: "C-1",
			wantDetails: entity.ClientDetails{FirstName: "Anna", LastName: "K", Email: "a@acc.com"},
		},
		{
			name:        "guest: upsert with the form's data",
			row:         certRow(func(r *entity.Certificate) { r.CustomerID = 0; r.Name = "Jan" }),
			wantUpserts: 1,
			wantContact: "C-1",
			wantDetails: entity.ClientDetails{LastName: "Jan", Email: "anna@example.com", Phone: "+44 7700 900123"},
		},
		{
			name:        "no email nor phone: marked failed, not retried",
			row:         certRow(func(r *entity.Certificate) { r.CustomerID, r.Email, r.Telephone = 0, "", "" }),
			wantErrMark: true,
		},
		{
			name:        "file gone from disk: marked failed",
			row:         certRow(func(r *entity.Certificate) { r.Files = []entity.CertificateFile{{Name: "x.pdf", File: "missing"}} }),
			wantUpserts: 1,
			wantContact: "C-1",
			wantDetails: entity.ClientDetails{FirstName: "Anna", LastName: "Kowalska", Email: "anna@example.com", Phone: "+44 7700 900123"},
			wantErrMark: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFakeCertRepo(tt.row)
			z := &fakeCertZoho{}
			certTestCore(t, repo, z, nil, nil).ProcessCertificates()

			if z.upserts != tt.wantUpserts {
				t.Errorf("upserts = %d, want %d", z.upserts, tt.wantUpserts)
			}
			if tt.wantUpserts > 0 && z.upserted != tt.wantDetails {
				t.Errorf("upserted %+v, want %+v", z.upserted, tt.wantDetails)
			}
			if repo.contacts[7] != tt.wantContact {
				t.Errorf("contact = %q, want %q", repo.contacts[7], tt.wantContact)
			}
			if got := repo.synced[7] != ""; got != tt.wantErrMark {
				t.Errorf("error recorded = %v (%q), want %v", got, repo.synced[7], tt.wantErrMark)
			}
		})
	}
}

func TestUpdateCertificateStatus(t *testing.T) {
	tests := []struct {
		name       string
		update     entity.CertificateStatusUpdate
		dryRun     bool
		wantErr    error
		wantBody   string
		wantKey    string
		wantStatus string
	}{
		{
			name:       "approved",
			update:     entity.CertificateStatusUpdate{ContactID: "739178000064455061", CertificateID: 7, Status: "Підтверджений", ModifiedTime: "2026-12-14T15:00:00+01:00"},
			wantBody:   `{"certificate_id":7,"status":1,"admin_comment":""}`,
			wantKey:    "zoho-cert-7-2026-12-14T15:00:00+01:00",
			wantStatus: "Підтверджений",
		},
		{
			name:       "rejected with a reason, label in another case",
			update:     entity.CertificateStatusUpdate{ContactID: "C", CertificateID: 8, Status: "відхилений / потрібне уточнення", Reason: "нечитабельний скан", ModifiedTime: "t1"},
			wantBody:   `{"certificate_id":8,"status":2,"admin_comment":"нечитабельний скан"}`,
			wantKey:    "zoho-cert-8-t1",
			wantStatus: "Відхилений / Потрібне уточнення",
		},
		{
			name:       "back to pending",
			update:     entity.CertificateStatusUpdate{CertificateID: 9, Status: "Очікує перевірки", ModifiedTime: "t2"},
			wantBody:   `{"certificate_id":9,"status":0,"admin_comment":""}`,
			wantKey:    "zoho-cert-9-t2",
			wantStatus: "Очікує перевірки",
		},
		{
			name:    "unknown status",
			update:  entity.CertificateStatusUpdate{CertificateID: 7, Status: "Не завантажений"},
			wantErr: entity.ErrUnknownCertificateStatus,
		},
		{
			name:   "dry run queues nothing",
			update: entity.CertificateStatusUpdate{CertificateID: 7, Status: "Підтверджений"},
			dryRun: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFakeCertRepo()
			q := &fakeCertQueue{fakeNotifyQueue: *newFakeNotifyQueue()}
			c := certTestCore(t, repo, &fakeCertZoho{}, q, nil)
			c.dryRun = tt.dryRun

			err := c.UpdateCertificateStatus(&tt.update)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if len(q.jobs) != 0 {
					t.Fatalf("queued %d job(s) for a rejected update", len(q.jobs))
				}
				return
			}
			if err != nil {
				t.Fatalf("UpdateCertificateStatus() = %v", err)
			}
			if tt.wantBody == "" {
				if len(q.jobs) != 0 || len(repo.state) != 0 {
					t.Fatalf("dry run queued %d job(s), recorded %d state(s)", len(q.jobs), len(repo.state))
				}
				return
			}
			job := onlyJob(t, &q.fakeNotifyQueue)
			if job.Body != tt.wantBody || job.Key != tt.wantKey || job.Kind != entity.NotifyKindCertificate {
				t.Errorf("job = %s %s %s, want %s %s", job.Kind, job.Key, job.Body, tt.wantKey, tt.wantBody)
			}
			if got := repo.state[tt.update.CertificateID][0]; got != tt.wantStatus {
				t.Errorf("recorded zoho status = %q, want %q", got, tt.wantStatus)
			}
		})
	}
}

// TestUpdateCertificateStatus_RedeliveryKeepsTheJob: Zoho redelivers a webhook it timed out on; the
// job the first delivery queued must survive.
func TestUpdateCertificateStatus_RedeliveryKeepsTheJob(t *testing.T) {
	q := &fakeCertQueue{fakeNotifyQueue: *newFakeNotifyQueue()}
	c := certTestCore(t, newFakeCertRepo(), &fakeCertZoho{}, q, nil)
	u := entity.CertificateStatusUpdate{CertificateID: 7, Status: "Підтверджений", ModifiedTime: "t"}
	for range 2 {
		if err := c.UpdateCertificateStatus(&u); err != nil {
			t.Fatal(err)
		}
	}
	if job := onlyJob(t, &q.fakeNotifyQueue); job.State != entity.NotifyPending {
		t.Errorf("state = %s after a redelivery, want pending", job.State)
	}
}

// TestUpdateCertificateStatus_NewerWins: a second verdict gives up the first one still waiting.
func TestUpdateCertificateStatus_NewerWins(t *testing.T) {
	q := &fakeCertQueue{fakeNotifyQueue: *newFakeNotifyQueue()}
	c := certTestCore(t, newFakeCertRepo(), &fakeCertZoho{}, q, nil)
	for i, st := range []string{"Відхилений / Потрібне уточнення", "Підтверджений"} {
		u := entity.CertificateStatusUpdate{CertificateID: 7, Status: st, ModifiedTime: fmt.Sprint("t", i)}
		if err := c.UpdateCertificateStatus(&u); err != nil {
			t.Fatal(err)
		}
	}
	pending := 0
	for _, j := range q.jobs {
		if j.State == entity.NotifyPending {
			pending++
			if j.Key != "zoho-cert-7-t1" {
				t.Errorf("pending job %s, want the newer one", j.Key)
			}
		}
	}
	if pending != 1 {
		t.Errorf("%d pending jobs, want 1", pending)
	}
}

func TestProcessCertificateJob(t *testing.T) {
	tests := []struct {
		name      string
		resp      *entity.NotifyResponse
		err       error
		wantState string
	}{
		{"updated", &entity.NotifyResponse{HTTPCode: 200, Status: "updated"}, nil, entity.NotifyDone},
		{"network", nil, errors.New("dial tcp: refused"), entity.NotifyPending},
		{"shop down", &entity.NotifyResponse{HTTPCode: 503}, nil, entity.NotifyPending},
		{"ip not whitelisted yet", &entity.NotifyResponse{HTTPCode: 403}, nil, entity.NotifyPending},
		{"no such certificate", &entity.NotifyResponse{HTTPCode: 422, ErrorCode: "certificate_not_found"}, nil, entity.NotifyFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeCertQueue{fakeNotifyQueue: *newFakeNotifyQueue()}
			n := &fakeNotifier{resp: tt.resp, err: tt.err}
			c := certTestCore(t, newFakeCertRepo(), &fakeCertZoho{}, q, n)
			if err := c.UpdateCertificateStatus(&entity.CertificateStatusUpdate{CertificateID: 7, Status: "Підтверджений", ModifiedTime: "t"}); err != nil {
				t.Fatal(err)
			}
			c.processNotifyQueue()

			job := onlyJob(t, &q.fakeNotifyQueue)
			if job.State != tt.wantState {
				t.Errorf("state = %s, want %s (last error %q)", job.State, tt.wantState, job.LastError)
			}
			var body entity.CertificateStatusRequest
			if err := json.Unmarshal([]byte(n.body), &body); err != nil || body.Status != entity.CertificateApproved {
				t.Errorf("sent %q", n.body)
			}
		})
	}
}
