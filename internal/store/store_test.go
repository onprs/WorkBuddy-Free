package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprs/workbuddy-free/internal/credential"
)

func TestEncryptedAccountAndSingleAccountBoundary(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{7}, 32)
	s, err := Open(filepath.Join(dir, "gateway.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := credential.Credential{ID: "cn:one", Region: "cn", UID: "one", AccessToken: "secret-access-token-1", RefreshToken: "secret-refresh-token-1", Enabled: true}
	if err := s.SaveAccount(first); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.ListAccounts()
	if err != nil || len(loaded) != 1 || loaded[0].AccessToken != first.AccessToken {
		t.Fatalf("load account = %#v, %v", loaded, err)
	}
	if err := s.SaveAccount(credential.Credential{ID: "cn:two", Region: "cn", UID: "two", AccessToken: "secret-access-token-2", Enabled: true}); err != nil {
		t.Fatalf("second account save: %v", err)
	}
	accounts, err := s.ListAccounts()
	if err != nil || len(accounts) != 2 {
		t.Fatalf("multi-account list = %#v, %v", accounts, err)
	}
	dbBytes, err := os.ReadFile(filepath.Join(dir, "gateway.db"))
	if err == nil && bytes.Contains(dbBytes, []byte(first.AccessToken)) {
		t.Fatal("database contains plaintext access token")
	}
	if err := s.DeleteAccount(first.ID); err != nil {
		t.Fatal(err)
	}
	accounts, err = s.ListAccounts()
	if err != nil || len(accounts) != 1 || accounts[0].ID != "cn:two" {
		t.Fatalf("after delete = %#v, %v", accounts, err)
	}
}

func TestRefreshUpdateDoesNotOverwriteReimportedCredentialOrResurrectDeletedOne(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "gateway.db"), bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	original := credential.Credential{ID: "cn:user", Region: "cn", UID: "user", AccessToken: "original-access", RefreshToken: "original-refresh", DeviceToken: "v3:stored-device-token", Note: "keep this note", Enabled: true}
	if err := s.SaveAccount(original); err != nil {
		t.Fatal(err)
	}
	reimported := original
	reimported.AccessToken = "newly-imported-access"
	reimported.RefreshToken = "newly-imported-refresh"
	reimported.DeviceToken = ""
	if err := s.SaveAccount(reimported); err != nil {
		t.Fatal(err)
	}
	staleRefresh := original
	staleRefresh.AccessToken = "refreshed-from-old-token"
	current, err := s.UpdateAccountCredential(original, staleRefresh)
	if err != nil || current.AccessToken != reimported.AccessToken || current.RefreshToken != reimported.RefreshToken {
		t.Fatalf("stale refresh overwrote reimported credential: %#v, %v", current, err)
	}
	if current.Note != original.Note {
		t.Fatalf("account note was lost: %#v", current)
	}
	if current.DeviceToken != original.DeviceToken {
		t.Fatalf("stored device token was lost on reimport: %#v", current)
	}
	if err := s.DeleteAccount(original.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountCredential(reimported, staleRefresh); err == nil {
		t.Fatal("refresh recreated a deleted account")
	}
}

func TestAPIKeyIsOneTimeAndRevocable(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "gateway.db"), bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	meta, key, err := s.CreateAPIKey("test")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ValidAPIKey(key); err != nil || !ok {
		t.Fatalf("valid key not accepted: %v, %v", ok, err)
	}
	if strings.Contains(meta.Prefix, key[len(meta.Prefix):]) {
		t.Fatal("key metadata contains key suffix")
	}
	keys, err := s.ListAPIKeys()
	if err != nil || len(keys) != 1 || keys[0].Prefix != meta.Prefix {
		t.Fatalf("key list = %#v, %v", keys, err)
	}
	if err := s.SetAPIKeyEnabled(meta.ID, false); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ValidAPIKey(key); err != nil || ok {
		t.Fatalf("disabled key accepted: %v, %v", ok, err)
	}
	if err := s.SetAPIKeyEnabled(meta.ID, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ValidAPIKey(key); err != nil || !ok {
		t.Fatalf("re-enabled key rejected: %v, %v", ok, err)
	}
	if err := s.DeleteAPIKey(meta.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ValidAPIKey(key); err != nil || ok {
		t.Fatalf("deleted key accepted: %v, %v", ok, err)
	}
}
