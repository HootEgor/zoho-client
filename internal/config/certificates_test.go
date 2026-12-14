package config

import (
	"errors"
	"testing"
	"zohoclient/entity"
)

func TestCertificateSettings(t *testing.T) {
	base := func() *Config {
		c := &Config{}
		c.Certificates.Enabled = true
		c.Certificates.FilesDir = "/x"
		c.Certificates.SiteURL = "https://shop/index.php?route=api/notify/certificate"
		c.Certificates.Fields.Status = "Certificate_Status"
		return c
	}
	tests := []struct {
		name    string
		mod     func(*Config)
		wantNil bool
		wantErr bool
	}{
		{name: "off", mod: func(c *Config) { c.Certificates.Enabled = false }, wantNil: true},
		{name: "minimal", mod: func(*Config) {}},
		{name: "no status field", mod: func(c *Config) { c.Certificates.Fields.Status = "" }, wantErr: true},
		{name: "no files dir", mod: func(c *Config) { c.Certificates.FilesDir = " " }, wantErr: true},
		{name: "no site url", mod: func(c *Config) { c.Certificates.SiteURL = "" }, wantErr: true},
		{name: "one label for two statuses", mod: func(c *Config) { c.Certificates.Statuses.Approved = "очікує перевірки" }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mod(c)
			s, err := c.CertificateSettings()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && (s == nil) != tt.wantNil {
				t.Fatalf("settings = %v, wantNil %v", s, tt.wantNil)
			}
		})
	}
}

func TestCertificateSettings_StatusByLabel(t *testing.T) {
	c := &Config{}
	c.Certificates.Enabled = true
	c.Certificates.FilesDir, c.Certificates.SiteURL, c.Certificates.Fields.Status = "/x", "u", "S"
	c.Certificates.Statuses.Rejected = "Відхилений / Потрібне уточнення"
	s, err := c.CertificateSettings()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		label   string
		want    int
		wantErr bool
	}{
		{"Очікує перевірки", entity.CertificatePending, false},
		{" підтверджений ", entity.CertificateApproved, false},
		{"Відхилений / Потрібне уточнення", entity.CertificateRejected, false},
		{"Відхилений", 0, true},
		{"Не завантажений", 0, true},
		{"", 0, true},
	}
	for _, tt := range tests {
		got, err := s.StatusByLabel(tt.label)
		if tt.wantErr {
			if !errors.Is(err, entity.ErrUnknownCertificateStatus) {
				t.Errorf("StatusByLabel(%q) err = %v, want ErrUnknownCertificateStatus", tt.label, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("StatusByLabel(%q) = %d, %v; want %d", tt.label, got, err, tt.want)
		}
	}
}
