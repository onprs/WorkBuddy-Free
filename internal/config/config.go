package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

type Config struct {
	AdminAddr            string
	APIAddr              string
	DataDir              string
	AdminKey             string
	AdminKeyFile         string
	AdminAuthEnabled     bool
	AdminSecureCookie    bool
	AdminPersistSessions bool
	TrustedProxies       []netip.Prefix
	APIKey               string
	IntlDeviceToken      string
	IntlDeviceTokenFile  string
	MasterKey            []byte
	UpstreamTimeout      time.Duration
	ShutdownTimeout      time.Duration
}

func Load() (Config, error) {
	persistSessions := true
	if raw := strings.TrimSpace(os.Getenv("WG_ADMIN_PERSIST_SESSIONS")); raw != "" {
		if strings.EqualFold(raw, "false") || raw == "0" {
			persistSessions = false
		} else if !strings.EqualFold(raw, "true") && raw != "1" {
			return Config{}, errors.New("WG_ADMIN_PERSIST_SESSIONS must be true or false")
		}
	}
	trustedProxies, err := parseTrustedProxies(os.Getenv("WG_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, fmt.Errorf("WG_TRUSTED_PROXIES: %w", err)
	}
	c := Config{
		AdminAddr:            env("WG_ADMIN_ADDR", "127.0.0.1:8080"),
		APIAddr:              env("WG_API_ADDR", "127.0.0.1:8081"),
		DataDir:              env("WG_DATA_DIR", "./data"),
		APIKey:               strings.TrimSpace(os.Getenv("WG_API_KEY")),
		IntlDeviceToken:      strings.TrimSpace(os.Getenv("WG_INTL_DEVICE_TOKEN")),
		IntlDeviceTokenFile:  env("WG_INTL_DEVICE_TOKEN_FILE", ""),
		AdminAuthEnabled:     strings.EqualFold(strings.TrimSpace(os.Getenv("WG_ADMIN_AUTH")), "true"),
		AdminSecureCookie:    strings.EqualFold(strings.TrimSpace(os.Getenv("WG_ADMIN_COOKIE_SECURE")), "true"),
		AdminPersistSessions: persistSessions,
		TrustedProxies:       trustedProxies,
		UpstreamTimeout:      30 * time.Second,
		ShutdownTimeout:      30 * time.Second,
	}
	if err := validAddr(c.AdminAddr); err != nil {
		return Config{}, fmt.Errorf("WG_ADMIN_ADDR: %w", err)
	}
	if err := validAddr(c.APIAddr); err != nil {
		return Config{}, fmt.Errorf("WG_API_ADDR: %w", err)
	}
	if c.APIKey != "" && len(c.APIKey) < 32 {
		return Config{}, errors.New("WG_API_KEY must contain at least 32 bytes")
	}
	if value := os.Getenv("WG_UPSTREAM_TIMEOUT"); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Config{}, errors.New("WG_UPSTREAM_TIMEOUT must be a positive duration")
		}
		c.UpstreamTimeout = d
	}
	if value := os.Getenv("WG_SHUTDOWN_TIMEOUT"); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Config{}, errors.New("WG_SHUTDOWN_TIMEOUT must be a positive duration")
		}
		c.ShutdownTimeout = d
	}
	if err := os.MkdirAll(c.DataDir, 0700); err != nil {
		return Config{}, fmt.Errorf("create data directory: %w", err)
	}
	if err := os.Chmod(c.DataDir, 0700); err != nil {
		return Config{}, fmt.Errorf("secure data directory: %w", err)
	}
	c.AdminKey = strings.TrimSpace(os.Getenv("WG_ADMIN_KEY"))
	if c.AdminKey == "" {
		c.AdminKeyFile = filepath.Join(c.DataDir, "admin.key")
		key, err := loadOrCreateToken(c.AdminKeyFile)
		if err != nil {
			return Config{}, fmt.Errorf("load admin key: %w", err)
		}
		c.AdminKey = key
	}
	if len(c.AdminKey) < 32 {
		return Config{}, errors.New("WG_ADMIN_KEY must contain at least 32 bytes")
	}
	if c.APIKey != "" && c.APIKey == c.AdminKey {
		return Config{}, errors.New("WG_ADMIN_KEY and WG_API_KEY must be different secrets")
	}
	if c.IntlDeviceToken != "" {
		token, err := credential.NormalizeDeviceToken(c.IntlDeviceToken)
		if err != nil {
			return Config{}, fmt.Errorf("WG_INTL_DEVICE_TOKEN: %w", err)
		}
		c.IntlDeviceToken = token
	}
	master, err := masterKey(os.Getenv("WG_MASTER_KEY"), filepath.Join(c.DataDir, "master.key"))
	if err != nil {
		return Config{}, fmt.Errorf("load credential encryption key: %w", err)
	}
	c.MasterKey = master
	return c, nil
}

func env(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func validAddr(addr string) error {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return errors.New("must be a host:port address")
	}
	return nil
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(item); err == nil {
			out = append(out, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil {
			return nil, fmt.Errorf("invalid IP or CIDR %q", item)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

func loadOrCreateToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return "", errors.New("secret file must be a regular file with mode 0600")
		}
		token := strings.TrimSpace(string(raw))
		decoded, decodeErr := base64.RawURLEncoding.DecodeString(token)
		if decodeErr != nil || len(decoded) != 32 {
			return "", errors.New("secret file has an invalid format")
		}
		return token, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(secret)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return loadOrCreateToken(path)
	}
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(token); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return token, nil
}
func masterKey(value, path string) ([]byte, error) {
	if value != "" {
		key, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			key, err = base64.RawURLEncoding.DecodeString(value)
		}
		if err != nil || len(key) != 32 {
			return nil, errors.New("WG_MASTER_KEY must be Base64-encoded 32-byte key")
		}
		return key, nil
	}
	return loadOrCreateSecret(path)
}

func loadOrCreateSecret(path string) ([]byte, error) {
	if raw, err := os.ReadFile(path); err == nil {
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("secret file must be a regular file with mode 0600")
		}
		if len(raw) != 32 {
			return nil, errors.New("secret file has an invalid length")
		}
		return raw, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return loadOrCreateSecret(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(secret); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return secret, nil
}
