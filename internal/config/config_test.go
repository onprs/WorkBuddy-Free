package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadCreatesPrivateStableSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WG_ADMIN_ADDR", "127.0.0.1:18080")
	t.Setenv("WG_API_ADDR", "127.0.0.1:18081")
	t.Setenv("WG_DATA_DIR", dir)
	t.Setenv("WG_ADMIN_KEY", "")
	t.Setenv("WG_API_KEY", "")
	t.Setenv("WG_MASTER_KEY", "")
	first, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	second, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if first.AdminKey != second.AdminKey || len(first.MasterKey) != 32 || string(first.MasterKey) != string(second.MasterKey) {
		t.Fatal("generated secrets are not stable across starts")
	}
	for _, name := range []string{"admin.key", "master.key"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode = %v, %v", name, info, err)
		}
	}
}

func TestLoadReadsAndValidatesIntlDeviceToken(t *testing.T) {
	t.Setenv("WG_ADMIN_ADDR", "127.0.0.1:18080")
	t.Setenv("WG_API_ADDR", "127.0.0.1:18081")
	t.Setenv("WG_DATA_DIR", t.TempDir())
	t.Setenv("WG_ADMIN_KEY", "")
	t.Setenv("WG_API_KEY", "")
	t.Setenv("WG_MASTER_KEY", "")
	t.Setenv("WG_INTL_DEVICE_TOKEN", " v3:env-token ")
	t.Setenv("WG_INTL_DEVICE_TOKEN_FILE", "/tmp/device-token.txt")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntlDeviceToken != "v3:env-token" || cfg.IntlDeviceTokenFile != "/tmp/device-token.txt" {
		t.Fatalf("device token config = %q / %q", cfg.IntlDeviceToken, cfg.IntlDeviceTokenFile)
	}
	t.Setenv("WG_INTL_DEVICE_TOKEN", "v3:bad\ntoken")
	if _, err := Load(); err == nil {
		t.Fatal("invalid intl device token accepted")
	}
}

func TestLoadRejectsSharedAdminAndModelKey(t *testing.T) {
	t.Setenv("WG_ADMIN_ADDR", "127.0.0.1:18080")
	t.Setenv("WG_API_ADDR", "127.0.0.1:18081")
	t.Setenv("WG_DATA_DIR", t.TempDir())
	shared := "0123456789abcdef0123456789abcdef"
	t.Setenv("WG_ADMIN_KEY", shared)
	t.Setenv("WG_API_KEY", shared)
	if _, err := Load(); err == nil {
		t.Fatal("management and model API accepted the same secret")
	}
}

func TestLoadRejectsShortAdminKeyAndBadMasterKey(t *testing.T) {
	t.Setenv("WG_ADMIN_ADDR", "127.0.0.1:18080")
	t.Setenv("WG_API_ADDR", "127.0.0.1:18081")
	t.Setenv("WG_DATA_DIR", t.TempDir())
	t.Setenv("WG_ADMIN_KEY", "short")
	if _, err := Load(); err == nil {
		t.Fatal("short administrator key accepted")
	}
	t.Setenv("WG_ADMIN_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv("WG_MASTER_KEY", "bad")
	if _, err := Load(); err == nil {
		t.Fatal("invalid master key accepted")
	}
}

func TestLoadTrustedProxiesPersistSessionsAndShutdownDefault(t *testing.T) {
	t.Setenv("WG_ADMIN_ADDR", "127.0.0.1:18080")
	t.Setenv("WG_API_ADDR", "127.0.0.1:18081")
	t.Setenv("WG_DATA_DIR", t.TempDir())
	t.Setenv("WG_ADMIN_KEY", "")
	t.Setenv("WG_API_KEY", "")
	t.Setenv("WG_MASTER_KEY", "")
	t.Setenv("WG_TRUSTED_PROXIES", "127.0.0.1, ::1, 172.16.0.0/12")
	t.Setenv("WG_ADMIN_PERSIST_SESSIONS", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownTimeout != 30*time.Second || cfg.AdminPersistSessions || len(cfg.TrustedProxies) != 3 {
		t.Fatalf("unexpected loaded config: shutdown=%v persist=%v proxies=%v", cfg.ShutdownTimeout, cfg.AdminPersistSessions, cfg.TrustedProxies)
	}
	t.Setenv("WG_TRUSTED_PROXIES", "not-an-ip")
	if _, err := Load(); err == nil {
		t.Fatal("invalid WG_TRUSTED_PROXIES accepted")
	}
}
