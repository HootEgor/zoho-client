package config

import (
	"fmt"
	"strings"
	"time"
	"zohoclient/entity"
)

// CertificateFields are the API names of the Zoho Contacts fields the certificate sync writes.
// An empty name is not written.
type CertificateFields struct {
	SiteCustomerID string
	Status         string
	Reason         string
	Date           string
	CertificateID  string
}

// CertificateSettings is the resolved certificates section.
type CertificateSettings struct {
	FilesDir     string
	PollInterval time.Duration
	BatchLimit   int
	SiteURL      string
	Fields       CertificateFields
	// labels: site status -> Zoho picklist value.
	labels map[int]string
}

// CertificateSettings resolves the certificates section. It returns nil, nil when the feature is
// off, so nothing downstream has to look at a half-filled section.
func (c *Config) CertificateSettings() (*CertificateSettings, error) {
	cs := c.Certificates
	if !cs.Enabled {
		return nil, nil
	}
	s := &CertificateSettings{
		FilesDir:     strings.TrimSpace(cs.FilesDir),
		PollInterval: time.Duration(cs.PollInterval) * time.Second,
		BatchLimit:   cs.BatchLimit,
		SiteURL:      strings.TrimSpace(cs.SiteURL),
		Fields: CertificateFields{
			SiteCustomerID: strings.TrimSpace(cs.Fields.SiteCustomerID),
			Status:         strings.TrimSpace(cs.Fields.Status),
			Reason:         strings.TrimSpace(cs.Fields.Reason),
			Date:           strings.TrimSpace(cs.Fields.Date),
			CertificateID:  strings.TrimSpace(cs.Fields.CertificateID),
		},
		labels: map[int]string{
			entity.CertificatePending:  orDefault(cs.Statuses.Pending, "Очікує перевірки"),
			entity.CertificateApproved: orDefault(cs.Statuses.Approved, "Підтверджений"),
			entity.CertificateRejected: orDefault(cs.Statuses.Rejected, "Відхилений / Потрібне уточнення"),
		},
	}
	if s.PollInterval <= 0 {
		s.PollInterval = 2 * time.Minute
	}
	if s.BatchLimit <= 0 {
		s.BatchLimit = 50
	}
	if s.FilesDir == "" {
		return nil, fmt.Errorf("certificates.files_dir must be set")
	}
	if s.SiteURL == "" {
		return nil, fmt.Errorf("certificates.site_url must be set")
	}
	if s.Fields.Status == "" {
		return nil, fmt.Errorf("certificates.fields.status must be set")
	}
	seen := map[string]bool{}
	for _, l := range s.labels {
		key := strings.ToLower(l)
		if seen[key] {
			return nil, fmt.Errorf("certificates.statuses: %q is used for two statuses", l)
		}
		seen[key] = true
	}
	return s, nil
}

func orDefault(v, def string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return def
}

// StatusLabel returns the Zoho picklist value for a site certificate status.
func (s *CertificateSettings) StatusLabel(status int) (string, bool) {
	l, ok := s.labels[status]
	return l, ok
}

// StatusByLabel resolves a Zoho picklist value to the site status, ignoring case and outer spaces.
func (s *CertificateSettings) StatusByLabel(label string) (int, error) {
	want := strings.ToLower(strings.TrimSpace(label))
	for status, l := range s.labels {
		if strings.ToLower(l) == want {
			return status, nil
		}
	}
	return 0, fmt.Errorf("%w: %q", entity.ErrUnknownCertificateStatus, label)
}
