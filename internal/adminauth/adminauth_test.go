package adminauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/store"
)

func testService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"), bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db, "setup-secret", false)
}
func request(s *Service, method, path, body string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://example.test"+path, bytes.NewBufferString(body))
	r.RemoteAddr = "192.0.2.1:1234"
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func setupBody(token string) string {
	b, _ := json.Marshal(map[string]string{"token": token, "password": "correct horse battery"})
	return string(b)
}
func cookieFrom(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	t.Fatal("session cookie missing")
	return nil
}

func TestSetupTokenIsSingleUseAndIssuesSession(t *testing.T) {
	s := testService(t)
	w := request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test")
	if w.Code != http.StatusOK {
		t.Fatalf("setup status=%d", w.Code)
	}
	c := cookieFrom(t, w)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(c)
	if !s.Authorized(r) {
		t.Fatal("setup did not establish a session")
	}
	w = request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test")
	if w.Code != http.StatusConflict {
		t.Fatalf("second setup status = %d", w.Code)
	}
}

func TestConcurrentInitializationHasSingleWinner(t *testing.T) {
	s := testService(t)
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test").Code
		}()
	}
	wg.Wait()
	close(statuses)
	ok, conflict := 0, 0
	for status := range statuses {
		if status == http.StatusOK {
			ok++
		}
		if status == http.StatusConflict {
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("setup statuses: success=%d conflict=%d", ok, conflict)
	}
}

func TestCookieCSRFLogoutAndExpiry(t *testing.T) {
	s := testService(t)
	c := cookieFrom(t, request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test"))
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unsafe cookie attributes: %#v", c)
	}
	if w := request(s, http.MethodPost, "/admin/session/login", `{"password":"wrong password"}`, nil, "https://evil.test"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site status=%d", w.Code)
	}
	if w := request(s, http.MethodDelete, "/admin/session", "", c, "http://example.test"); w.Code != http.StatusNoContent {
		t.Fatalf("logout status=%d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(c)
	if s.Authorized(r) {
		t.Fatal("logged-out session remained valid")
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	s.sessions[key] = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if s.Authorized(r) {
		t.Fatal("expired session remained valid")
	}
}

func TestFailedAttemptsBlockTenthAndUseRemoteAddress(t *testing.T) {
	s := testService(t)
	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/setup", bytes.NewBufferString(setupBody("wrong")))
		r.RemoteAddr = "192.0.2.9:1000"
		r.Header.Set("X-Forwarded-For", "198.51.100.9")
		r.Header.Set("Origin", "http://example.test")
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status=%d", i+1, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/setup", bytes.NewBufferString(setupBody("setup-secret")))
	r.RemoteAddr = "192.0.2.9:1000"
	r.Header.Set("Origin", "http://example.test")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked status=%d", w.Code)
	}
}

func TestEmptyBootstrapCannotInitialize(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "empty-bootstrap.db"), bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "", false)
	w := request(s, http.MethodPost, "/admin/session/setup", setupBody(""), nil, "http://example.test")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("empty bootstrap status=%d", w.Code)
	}
}

func TestConfirmPasswordCancellationAndGlobalLimit(t *testing.T) {
	s := testService(t)
	request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.ConfirmPassword(ctx, "incorrect password") {
		t.Fatal("canceled confirmation succeeded")
	}
	if !s.ConfirmPassword(context.Background(), "correct horse battery") {
		t.Fatal("canceled request consumed global failure budget")
	}
	for i := 0; i < 10; i++ {
		if s.ConfirmPassword(context.Background(), "incorrect password") {
			t.Fatal("incorrect password succeeded")
		}
	}
	if s.ConfirmPassword(context.Background(), "correct horse battery") {
		t.Fatal("global failure limiter did not block")
	}
}

func TestDeleteSessionPathMustBeExact(t *testing.T) {
	s := testService(t)
	w := request(s, http.MethodDelete, "/admin/session/extra", "", nil, "http://example.test")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected route status=%d", w.Code)
	}
}

func TestPasswordFailureAndSuccessfulLogin(t *testing.T) {
	s := testService(t)
	request(s, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test")
	bad := request(s, http.MethodPost, "/admin/session/login", `{"password":"incorrect password"}`, nil, "http://example.test")
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("bad password status=%d", bad.Code)
	}
	good := request(s, http.MethodPost, "/admin/session/login", `{"password":"correct horse battery"}`, nil, "http://example.test")
	if good.Code != http.StatusOK {
		t.Fatalf("login status=%d", good.Code)
	}
}

func TestOptionalAuthSkipsLoginWhileEnforcingSameOrigin(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "optional.db"), bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewWithOptions(db, "", false, false)

	w := request(s, http.MethodGet, "/admin/session", "", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("session status=%d", w.Code)
	}
	var payload map[string]bool
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload["authenticated"] || !payload["initialized"] || payload["auth_required"] {
		t.Fatalf("unexpected optional auth session: %+v", payload)
	}
	getReq := httptest.NewRequest(http.MethodGet, "http://example.test/admin/api/accounts", nil)
	if !s.Authorized(getReq) {
		t.Fatal("GET should be authorized without login in optional mode")
	}
	crossPost := httptest.NewRequest(http.MethodPost, "http://example.test/admin/api/accounts/batch", nil)
	crossPost.Header.Set("Origin", "https://evil.test")
	if s.Authorized(crossPost) {
		t.Fatal("cross-origin write should still be blocked")
	}
}

func TestTrustedProxiesForwardedProtoAndPerClientRateLimit(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "proxy-auth.db"), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewWithConfig(db, Options{
		Bootstrap:       "setup-secret",
		SecureCookie:    false,
		AuthRequired:    true,
		TrustedProxies:  []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
		PersistSessions: false,
	})

	// 不可信来源伪造 X-Forwarded-Proto: https 必须被拒绝
	untrusted := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/setup", bytes.NewBufferString(setupBody("setup-secret")))
	untrusted.RemoteAddr = "198.51.100.5:4000"
	untrusted.Header.Set("X-Forwarded-Proto", "https")
	untrusted.Header.Set("Origin", "https://example.test")
	wUntrusted := httptest.NewRecorder()
	s.Handler().ServeHTTP(wUntrusted, untrusted)
	if wUntrusted.Code != http.StatusForbidden {
		t.Fatalf("untrusted X-Forwarded-Proto accepted: status=%d", wUntrusted.Code)
	}

	// 可信反代携带 X-Forwarded-Proto: https 应通过同源校验并签发 Secure Cookie
	trusted := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/setup", bytes.NewBufferString(setupBody("setup-secret")))
	trusted.RemoteAddr = "10.0.0.2:4000"
	trusted.Header.Set("X-Forwarded-Proto", "https")
	trusted.Header.Set("Origin", "https://example.test")
	wTrusted := httptest.NewRecorder()
	s.Handler().ServeHTTP(wTrusted, trusted)
	if wTrusted.Code != http.StatusOK {
		t.Fatalf("trusted proxy setup status=%d body=%s", wTrusted.Code, wTrusted.Body.String())
	}
	c := cookieFrom(t, wTrusted)
	if !c.Secure {
		t.Fatal("expected Secure cookie behind trusted HTTPS proxy")
	}

	// 同一代理 IP 下不同真实客户端（CF-Connecting-IP / X-Forwarded-For）独立限流
	for i := range 10 {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/login", bytes.NewBufferString(`{"password":"wrong password"}`))
		req.RemoteAddr = "10.0.0.2:5000"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.10, 10.0.0.9")
		req.Header.Set("Origin", "https://example.test")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status=%d", i+1, w.Code)
		}
	}
	// 客户端 203.0.113.10 被限流（即使伪造最左端 XFF 也无法绕过）
	blocked := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/login", bytes.NewBufferString(`{"password":"correct horse battery"}`))
	blocked.RemoteAddr = "10.0.0.2:5001"
	blocked.Header.Set("X-Forwarded-Proto", "https")
	blocked.Header.Set("X-Forwarded-For", "9.9.9.9, 203.0.113.10")
	blocked.Header.Set("Origin", "https://example.test")
	wBlocked := httptest.NewRecorder()
	s.Handler().ServeHTTP(wBlocked, blocked)
	if wBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed leftmost XFF bypassed rate limit: status=%d", wBlocked.Code)
	}
	// 另一位真实用户（CF-Connecting-IP）不受影响
	other := httptest.NewRequest(http.MethodPost, "http://example.test/admin/session/login", bytes.NewBufferString(`{"password":"correct horse battery"}`))
	other.RemoteAddr = "10.0.0.2:5002"
	other.Header.Set("X-Forwarded-Proto", "https")
	other.Header.Set("CF-Connecting-IP", "203.0.113.20")
	other.Header.Set("Origin", "https://example.test")
	wOther := httptest.NewRecorder()
	s.Handler().ServeHTTP(wOther, other)
	if wOther.Code != http.StatusOK {
		t.Fatalf("other client behind trusted proxy was blocked: status=%d", wOther.Code)
	}
}

func TestPersistentAdminSessionsSurviveRestartAndPruneExpired(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "persist.db"), bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s1 := NewWithConfig(db, Options{Bootstrap: "setup-secret", AuthRequired: true, PersistSessions: true})
	c := cookieFrom(t, request(s1, http.MethodPost, "/admin/session/setup", setupBody("setup-secret"), nil, "http://example.test"))

	// 写入一条已过期会话，重启后应自动清理
	expiredHash := sha256.Sum256([]byte("expired-token"))
	if err := db.SaveAdminSession(context.Background(), expiredHash, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 模拟容器重启：基于同一个 SQLite 创建新 Service
	s2 := NewWithConfig(db, Options{Bootstrap: "setup-secret", AuthRequired: true, PersistSessions: true})
	req := httptest.NewRequest(http.MethodGet, "http://example.test/admin/api/accounts", nil)
	req.AddCookie(c)
	if !s2.Authorized(req) {
		t.Fatal("persisted admin session was lost after restart")
	}
	active, err := db.ListActiveAdminSessions(context.Background(), time.Now())
	if err != nil || len(active) != 1 {
		t.Fatalf("expected 1 active persisted session after pruning, got %d err=%v", len(active), err)
	}

	// 登出后持久化记录同步删除，再次重启也不再有效
	wOut := request(s2, http.MethodDelete, "/admin/session", "", c, "http://example.test")
	if wOut.Code != http.StatusNoContent {
		t.Fatalf("logout status=%d", wOut.Code)
	}
	s3 := NewWithConfig(db, Options{Bootstrap: "setup-secret", AuthRequired: true, PersistSessions: true})
	if s3.Authorized(req) {
		t.Fatal("logged-out session resurrected after restart")
	}
}
