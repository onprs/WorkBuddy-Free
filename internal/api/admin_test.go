package api

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func TestAdminAccountsListMergesStateWithoutCredentials(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/admin.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil { t.Fatal(err) }
	defer db.Close()
	account := credential.Credential{ID:"acct-test", Region:"cn", AccessToken:"admin-test-access-secret", RefreshToken:"admin-test-refresh-secret", DeviceToken:"v3:admin-device-secret-token", Enabled:true}
	if err := db.SaveAccount(account); err != nil { t.Fatal(err) }
	if err := db.MigrateRequestLogs(t.Context()); err != nil { t.Fatal(err) }
	client := provider.New(time.Second)
	gateway := gate.New(db, client, slog.New(slog.NewTextHandler(io.Discard,nil)))
	server := &Server{Store:db, Gateway:gateway, Provider:client}
	req := httptest.NewRequest("GET","/admin/api/accounts",nil)
	response := httptest.NewRecorder()
	server.adminRoute(response,req)
	if response.Code != 200 { t.Fatalf("status=%d body=%s",response.Code,response.Body.String()) }
	body := response.Body.String()
	if strings.Contains(body,account.AccessToken) || strings.Contains(body,account.RefreshToken) || strings.Contains(body,account.DeviceToken) { t.Fatal("account list exposed credential material") }
	for _, required := range []string{`"id":"acct-test"`,`"status":"Active"`,`"requests":0`,`"concurrency":0`} {
		if !strings.Contains(body,required) { t.Fatalf("response missing %s: %s",required,body) }
	}
}

func TestAdminSettingsPatchMergesFields(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/settings.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil { t.Fatal(err) }
	defer db.Close()
	client := provider.New(time.Second)
	gateway := gate.New(db,client,slog.New(slog.NewTextHandler(io.Discard,nil)))
	if err := gateway.LoadConfiguration(t.Context()); err != nil { t.Fatal(err) }
	server := &Server{Store:db,Gateway:gateway,Provider:client}
	req := httptest.NewRequest("PATCH","/admin/api/settings",strings.NewReader(`{"account_concurrency":7}`))
	req.Header.Set("Content-Type","application/json")
	response:=httptest.NewRecorder();server.adminRoute(response,req)
	if response.Code!=200 {t.Fatalf("status=%d body=%s",response.Code,response.Body.String())}
	settings:=gateway.Settings()
	if settings.AccountConcurrency!=7 || settings.GlobalConcurrency!=store.DefaultSettings().GlobalConcurrency {t.Fatalf("settings were not merged: %+v",settings)}
}
