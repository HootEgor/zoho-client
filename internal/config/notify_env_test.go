package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ilyakaznacheev/cleanenv"
)

// The notify key is read from NOTIFY_API_KEY only: a key written into the file is ignored.
func TestNotifyAPIKeyFromEnvOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	yml := "env: test\nnotify:\n  enabled: true\n  url: https://x/notify\n  api_key: from-file\n"
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTIFY_API_KEY", "from-env")
	var c Config
	if err := cleanenv.ReadConfig(path, &c); err != nil {
		t.Fatal(err)
	}
	if c.Notify.APIKey != "from-env" || c.Notify.AcceptedStatus != 5 || c.Notify.MaxAttempts != 30 {
		t.Errorf("notify = %+v", c.Notify)
	}

	t.Setenv("NOTIFY_API_KEY", "")
	var d Config
	if err := cleanenv.ReadConfig(path, &d); err != nil {
		t.Fatal(err)
	}
	if d.Notify.APIKey != "" {
		t.Errorf("api_key from file = %q, want ignored", d.Notify.APIKey)
	}
}
