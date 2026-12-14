package sql

import (
	"database/sql"
	"fmt"
	"time"
	"zohoclient/entity"
)

// The certificate sync keeps its own state in two tables of its own, so the shop's
// oc_customer_certificate (whose DDL lives on the shop's side) is only ever read, except by the
// shop's api/notify/certificate.
//   - zoho_certificate: one row per certificate pushed to Zoho — the contact it went to, the
//     date_modified of the row as last synced, and what the contact holds as far as we know.
//   - zoho_certificate_file: one row per file attached to the contact, so a repeat never attaches
//     it twice.
func (s *MySql) ensureCertificateTables() error {
	stmts := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %szoho_certificate (
			certificate_id  INT NOT NULL,
			contact_id      VARCHAR(64) NOT NULL DEFAULT '',
			synced_modified DATETIME NULL,
			zoho_status     VARCHAR(64) NOT NULL DEFAULT '',
			zoho_reason     TEXT NULL,
			error           TEXT NULL,
			date_synced     DATETIME NULL,
			PRIMARY KEY (certificate_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`, s.prefix),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %szoho_certificate_file (
			certificate_id INT NOT NULL,
			file           VARCHAR(128) NOT NULL,
			contact_id     VARCHAR(64) NOT NULL DEFAULT '',
			attachment_id  VARCHAR(64) NOT NULL DEFAULT '',
			date_added     DATETIME NOT NULL,
			PRIMARY KEY (certificate_id, file)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`, s.prefix),
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("create certificate table: %w", err)
		}
	}
	return nil
}

// GetCertificatesToSync returns certificates never synced, or changed on the shop since they last
// were (date_modified moved), oldest first.
func (s *MySql) GetCertificatesToSync(limit int) ([]*entity.Certificate, error) {
	customerZohoID := "''"
	if s.site.CustomerSync {
		customerZohoID = "IFNULL(c.zoho_id, '')"
	}
	// latest: a newer upload of the same account, or for a guest of the same phone, owns the
	// contact's fields.
	query := fmt.Sprintf(`
		SELECT cc.certificate_id, cc.customer_id, cc.name, cc.email, cc.telephone, IFNULL(cc.files, ''),
		       cc.status, IFNULL(cc.admin_comment, ''), cc.date_added, IFNULL(cc.date_modified, cc.date_added),
		       %s, IFNULL(c.firstname, ''), IFNULL(c.lastname, ''), IFNULL(c.email, ''), IFNULL(c.telephone, ''),
		       NOT EXISTS (SELECT 1 FROM %scustomer_certificate n
		                    WHERE n.certificate_id > cc.certificate_id
		                      AND ((cc.customer_id > 0 AND n.customer_id = cc.customer_id)
		                        OR (cc.customer_id = 0 AND cc.phone_key <> '' AND n.phone_key = cc.phone_key))) AS latest,
		       zc.certificate_id IS NOT NULL, IFNULL(zc.contact_id, ''), IFNULL(zc.zoho_status, ''), IFNULL(zc.zoho_reason, '')
		  FROM %scustomer_certificate cc
		  LEFT JOIN %scustomer c ON c.customer_id = cc.customer_id
		  LEFT JOIN %szoho_certificate zc ON zc.certificate_id = cc.certificate_id
		 WHERE zc.certificate_id IS NULL OR zc.synced_modified IS NULL
		    OR IFNULL(cc.date_modified, cc.date_added) > zc.synced_modified
		 ORDER BY IFNULL(cc.date_modified, cc.date_added), cc.certificate_id
		 LIMIT ?`,
		customerZohoID, s.prefix, s.prefix, s.prefix, s.prefix)

	rows, err := s.db.Query(query, limit)
	if err != nil {
		return nil, fmt.Errorf("query certificates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*entity.Certificate
	for rows.Next() {
		var (
			c     entity.Certificate
			files string
		)
		if err = rows.Scan(&c.CertificateID, &c.CustomerID, &c.Name, &c.Email, &c.Telephone, &files,
			&c.Status, &c.AdminComment, &c.DateAdded, &c.DateModified,
			&c.CustomerZohoID, &c.CustomerFirstName, &c.CustomerLastName, &c.CustomerEmail, &c.CustomerTelephone,
			&c.Latest, &c.Synced, &c.ContactID, &c.ZohoStatus, &c.ZohoReason); err != nil {
			return nil, fmt.Errorf("scan certificate: %w", err)
		}
		// A files column that cannot be read is reported by the caller as the row's own error,
		// not as a failure of the whole batch.
		c.Files, c.FilesErr = entity.ParseCertificateFiles(files)
		out = append(out, &c)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate certificates: %w", err)
	}
	return out, nil
}

// CertificateUploadedFiles returns the file tokens of a certificate already attached in Zoho.
func (s *MySql) CertificateUploadedFiles(certificateID int64) (map[string]bool, error) {
	rows, err := s.db.Query(fmt.Sprintf(
		`SELECT file FROM %szoho_certificate_file WHERE certificate_id = ?`, s.prefix), certificateID)
	if err != nil {
		return nil, fmt.Errorf("query certificate files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]bool{}
	for rows.Next() {
		var f string
		if err = rows.Scan(&f); err != nil {
			return nil, fmt.Errorf("scan certificate file: %w", err)
		}
		out[f] = true
	}
	return out, rows.Err()
}

// RecordCertificateFile remembers that a file of a certificate is attached to a contact.
func (s *MySql) RecordCertificateFile(certificateID int64, file, contactID, attachmentID string) error {
	_, err := s.db.Exec(fmt.Sprintf(
		`INSERT INTO %szoho_certificate_file (certificate_id, file, contact_id, attachment_id, date_added)
		 VALUES (?, ?, ?, ?, NOW())
		 ON DUPLICATE KEY UPDATE contact_id = VALUES(contact_id), attachment_id = VALUES(attachment_id)`,
		s.prefix), certificateID, file, contactID, attachmentID)
	if err != nil {
		return fmt.Errorf("record certificate file: %w", err)
	}
	return nil
}

// SaveCertificateContact records the contact a certificate goes to, before anything is attached,
// so a retry after a partial failure reuses it.
func (s *MySql) SaveCertificateContact(certificateID int64, contactID string) error {
	_, err := s.db.Exec(fmt.Sprintf(
		`INSERT INTO %szoho_certificate (certificate_id, contact_id) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE contact_id = VALUES(contact_id)`,
		s.prefix), certificateID, contactID)
	if err != nil {
		return fmt.Errorf("save certificate contact: %w", err)
	}
	return nil
}

// MarkCertificateSynced records that the row as of modified is in Zoho; syncErr is a permanent
// failure (empty on success), which also stops the row being retried until it changes again.
func (s *MySql) MarkCertificateSynced(certificateID int64, modified time.Time, syncErr string) error {
	var errVal sql.NullString
	if syncErr != "" {
		errVal = sql.NullString{String: syncErr, Valid: true}
	}
	_, err := s.db.Exec(fmt.Sprintf(
		`INSERT INTO %szoho_certificate (certificate_id, synced_modified, error, date_synced) VALUES (?, ?, ?, NOW())
		 ON DUPLICATE KEY UPDATE synced_modified = VALUES(synced_modified), error = VALUES(error), date_synced = NOW()`,
		s.prefix), certificateID, modified, errVal)
	if err != nil {
		return fmt.Errorf("mark certificate synced: %w", err)
	}
	return nil
}

// SetCertificateZohoState records what the contact holds for this certificate: written after a
// push, and by the webhook when a manager changes it in Zoho, so the shop's echo of that change
// is not pushed back.
func (s *MySql) SetCertificateZohoState(certificateID int64, contactID, status, reason string) error {
	_, err := s.db.Exec(fmt.Sprintf(
		`INSERT INTO %szoho_certificate (certificate_id, contact_id, zoho_status, zoho_reason) VALUES (?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE contact_id = IF(VALUES(contact_id) = '', contact_id, VALUES(contact_id)),
		                         zoho_status = VALUES(zoho_status), zoho_reason = VALUES(zoho_reason)`,
		s.prefix), certificateID, contactID, status, reason)
	if err != nil {
		return fmt.Errorf("set certificate zoho state: %w", err)
	}
	return nil
}
