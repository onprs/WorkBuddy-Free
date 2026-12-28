package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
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

func TestSnapshotCachesAvoidRepeatedQueriesAndInvalidateOnWrite(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cache.db"), bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()

	acc := credential.Credential{ID: "cn:cache1", Region: "cn", UID: "cache1", AccessToken: "tok-1", RefreshToken: "rt-1", Enabled: true}
	if err := s.SaveAccount(acc); err != nil {
		t.Fatal(err)
	}
	meta, secret, err := s.CreateAPIKey("hotpath")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccountCheckin(ctx, AccountCheckin{AccountID: acc.ID, PlanDay: "2026-12-29", Status: "pending"}); err != nil {
		t.Fatal(err)
	}

	// 首次读取加载快照
	accounts, states, err := s.AccountSnapshot(ctx)
	if err != nil || len(accounts) != 1 || states[acc.ID].Status != "Active" {
		t.Fatalf("first AccountSnapshot = %d %#v %v", len(accounts), states, err)
	}
	if _, err := s.GetAccount(acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListAccounts(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AccountStates(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.accountLoads.Load(); got != 1 {
		t.Fatalf("expected 1 SQLite account snapshot load across repeated hot-path reads, got %d", got)
	}

	// 修改返回结果不应污染内部缓存
	accounts[0].Note = "mutated-outside"
	states[acc.ID] = AccountState{AccountID: acc.ID, Status: "Invalid"}
	accounts2, states2, err := s.AccountSnapshot(ctx)
	if err != nil || accounts2[0].Note != "" || states2[acc.ID].Status != "Active" {
		t.Fatalf("caller mutation polluted account cache: %#v %#v", accounts2, states2)
	}
	if got := s.accountLoads.Load(); got != 1 {
		t.Fatalf("expected still 1 account load, got %d", got)
	}

	// 签到缓存多次读取 0 次查库
	if _, err := s.AccountCheckins(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAccountCheckin(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	if got := s.checkinLoads.Load(); got != 1 {
		t.Fatalf("expected 1 checkin load, got %d", got)
	}

	// API Key 校验多次读取 0 次查库
	for range 5 {
		id, ok, err := s.AuthenticatedAPIKey(secret)
		if err != nil || !ok || id != meta.ID {
			t.Fatalf("AuthenticatedAPIKey = %q %v %v", id, ok, err)
		}
	}
	if got := s.apiKeyLoads.Load(); got != 1 {
		t.Fatalf("expected 1 api_key load across 5 auth checks, got %d", got)
	}

	// 写操作必须立即失效对应缓存
	disabled := false
	if err := s.PatchAccount(ctx, acc.ID, AccountPatch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	gotAcc, err := s.GetAccount(acc.ID)
	if err != nil || gotAcc.Enabled {
		t.Fatalf("PatchAccount did not invalidate cache: %#v %v", gotAcc, err)
	}
	if s.accountLoads.Load() != 2 {
		t.Fatalf("expected account cache reload after PatchAccount, loads=%d", s.accountLoads.Load())
	}

	if err := s.SetAPIKeyEnabled(meta.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.AuthenticatedAPIKey(secret); err != nil || ok {
		t.Fatalf("disabled key still accepted by cache: ok=%v err=%v", ok, err)
	}
	if s.apiKeyLoads.Load() != 2 {
		t.Fatalf("expected api_key cache reload after SetAPIKeyEnabled, loads=%d", s.apiKeyLoads.Load())
	}
}

func TestAccountGroupTagsAndAPIKeyScopeIsolationAndV3Migration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "scope.db")
	key := bytes.Repeat([]byte{4}, 32)
	s, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cnFree := credential.Credential{ID: "cn:free1", Region: "cn", UID: "free1", AccessToken: "tok-1", Group: "free", Tags: []string{"personal", "cn-pool"}, Enabled: true}
	intlPro := credential.Credential{ID: "intl:pro1", Region: "intl", UID: "pro1", AccessToken: "tok-2", Group: "pro", Tags: []string{"paid"}, Enabled: true}
	if err := s.SaveAccount(cnFree); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccount(intlPro); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetAccount(cnFree.ID)
	if err != nil || got.Group != "free" || len(got.Tags) != 2 || got.Tags[0] != "personal" {
		t.Fatalf("saved group/tags = %#v err=%v", got, err)
	}
	// 外部修改返回的 Tags 不应污染内存缓存
	got.Tags[0] = "tampered"
	got2, _ := s.GetAccount(cnFree.ID)
	if got2.Tags[0] != "personal" {
		t.Fatalf("Tags slice mutation polluted cache: %#v", got2.Tags)
	}

	// PatchAccount 更新分组和标签
	newGroup := "vip"
	newTags := []string{"enterprise", "Enterprise", "high"}
	if err := s.PatchAccount(ctx, cnFree.ID, AccountPatch{Group: &newGroup, Tags: &newTags}); err != nil {
		t.Fatal(err)
	}
	got3, err := s.GetAccount(cnFree.ID)
	if err != nil || got3.Group != "vip" || len(got3.Tags) != 2 {
		t.Fatalf("patched account = %#v err=%v", got3, err)
	}

	// 创建带区域/分组限制的 API Key
	k, _, err := s.CreateAPIKeyWithScope("cn-vip", APIKeyScope{AllowedRegions: []string{"CN", "cn"}, AllowedGroups: []string{"VIP"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(k.AllowedRegions) != 1 || k.AllowedRegions[0] != "cn" || len(k.AllowedGroups) != 1 || k.AllowedGroups[0] != "VIP" {
		t.Fatalf("normalized key scope = %#v", k)
	}
	scope := s.APIKeyScope(k.ID)
	if !scope.Allows(got3) || scope.Allows(intlPro) {
		t.Fatalf("scope.Allows mismatch: cn=%v intl=%v", scope.Allows(got3), scope.Allows(intlPro))
	}
	// PatchAPIKey 改为仅允许 paid 标签，验证缓存失效
	emptyRegions := []string{}
	paidGroups := []string{"paid"}
	if err := s.PatchAPIKey(ctx, k.ID, APIKeyPatch{AllowedRegions: &emptyRegions, AllowedGroups: &paidGroups}); err != nil {
		t.Fatal(err)
	}
	scopeAfter := s.APIKeyScope(k.ID)
	if scopeAfter.Allows(got3) || !scopeAfter.Allows(intlPro) {
		t.Fatalf("patched scope.Allows mismatch: cn=%v intl=%v", scopeAfter.Allows(got3), scopeAfter.Allows(intlPro))
	}
	if _, _, err := s.CreateAPIKeyWithScope("bad", APIKeyScope{AllowedRegions: []string{"eu"}}); err == nil {
		t.Fatal("expected invalid region to fail")
	}

	// 验证从 v3 旧库升级到 v4 时自动补齐 4 个新列并保留原有数据
	v3Path := filepath.Join(t.TempDir(), "v3.db")
	rawDB, err := sql.Open("sqlite", v3Path)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := credential.Seal(key, []byte(`{"id":"cn:legacy","region":"cn","uid":"legacy","access_token":"legacy-tok","enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
CREATE TABLE accounts (id TEXT PRIMARY KEY, region TEXT NOT NULL, uid TEXT NOT NULL DEFAULT '', domain TEXT NOT NULL DEFAULT '', nickname TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1, proxy_id TEXT NOT NULL DEFAULT '', sealed_credential BLOB NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE api_keys (id TEXT PRIMARY KEY, prefix TEXT NOT NULL, key_hash BLOB NOT NULL UNIQUE, note TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL);
INSERT INTO accounts(id,region,uid,enabled,sealed_credential,created_at,updated_at) VALUES('cn:legacy','cn','legacy',1,?,1,1);
PRAGMA user_version=3;`, sealed); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	migrated, err := Open(v3Path, key)
	if err != nil {
		t.Fatalf("v3->v4 migration failed: %v", err)
	}
	defer migrated.Close()
	legacyAcc, err := migrated.GetAccount("cn:legacy")
	if err != nil || legacyAcc.AccessToken != "legacy-tok" || legacyAcc.Group != "" || len(legacyAcc.Tags) != 0 {
		t.Fatalf("migrated account = %#v err=%v", legacyAcc, err)
	}
}

func TestProxySnapshotCacheAndInvalidation(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "proxies.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	name := "tokyo"
	url1 := "http://user:pass@127.0.0.1:8080"
	saved, err := s.SaveProxy(ctx, "", &name, &url1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProxy(ctx, saved.ID); err != nil {
		t.Fatal(err)
	}
	if s.proxyLoads.Load() != 1 {
		t.Fatalf("proxyLoads = %d, want 1", s.proxyLoads.Load())
	}
	for range 5 {
		got, err := s.GetProxy(ctx, saved.ID)
		if err != nil || got.URL != url1 {
			t.Fatalf("cached GetProxy = %#v err=%v", got, err)
		}
		if _, err := s.ListProxies(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s.proxyLoads.Load() != 1 {
		t.Fatalf("expected 0 extra SQLite proxy loads, got %d", s.proxyLoads.Load())
	}

	url2 := "socks5h://127.0.0.1:1080"
	if _, err := s.SaveProxy(ctx, saved.ID, &name, &url2); err != nil {
		t.Fatal(err)
	}
	got2, err := s.GetProxy(ctx, saved.ID)
	if err != nil || got2.URL != url2 {
		t.Fatalf("updated GetProxy = %#v err=%v", got2, err)
	}
	if s.proxyLoads.Load() != 2 {
		t.Fatalf("proxyLoads after update = %d, want 2", s.proxyLoads.Load())
	}

	if err := s.DeleteProxy(ctx, saved.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProxy(ctx, saved.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows after delete, got %v", err)
	}
}
