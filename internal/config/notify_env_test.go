package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ilyakaznacheev/cleanenv"
)

// NOTIFY_API_KEY in the environment overrides notify.key from the file.
func TestNotifyAPIKeyEnvOverridesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	yml := "env: test\nnotify:\n  enabled: true\n  url: https://x/notify\n  key: from-file\n"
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
}
