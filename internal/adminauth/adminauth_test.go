package adminauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
