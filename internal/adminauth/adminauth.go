package adminauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/onprs/workbuddy-free/internal/store"
)

const (
	cookieName  = "workbuddy_admin"
	sessionTTL  = 12 * time.Hour
	maxSessions = 128
	maxBody     = 4096
	bcryptCost  = 12
)

type Service struct {
	db              *store.Store
	bootstrapHash   [32]byte
	bootstrapSet    bool
	authRequired    bool
	secureCookie    bool
	trustedProxies  []netip.Prefix
	persistSessions bool
	mu              sync.Mutex
	sessions        map[[32]byte]time.Time
	attempts        map[string]attempt
	work            chan struct{}
	confirmFailures attempt
}

type Options struct {
	Bootstrap       string
	SecureCookie    bool
	AuthRequired    bool
	TrustedProxies  []netip.Prefix
	PersistSessions bool
}

type attempt struct {
	count int
	until time.Time
}

func New(db *store.Store, bootstrap string, secureCookie bool) *Service {
	return NewWithOptions(db, bootstrap, secureCookie, true)
}

func NewWithOptions(db *store.Store, bootstrap string, secureCookie, authRequired bool) *Service {
	return NewWithConfig(db, Options{
		Bootstrap:    bootstrap,
		SecureCookie: secureCookie,
		AuthRequired: authRequired,
	})
}

func NewWithConfig(db *store.Store, opts Options) *Service {
	var trusted []netip.Prefix
	if len(opts.TrustedProxies) > 0 {
		trusted = append([]netip.Prefix(nil), opts.TrustedProxies...)
	}
	s := &Service{
		db:              db,
		bootstrapHash:   sha256.Sum256([]byte(opts.Bootstrap)),
		bootstrapSet:    opts.Bootstrap != "",
		authRequired:    opts.AuthRequired,
		secureCookie:    opts.SecureCookie,
		trustedProxies:  trusted,
		persistSessions: opts.PersistSessions && db != nil,
		sessions:        make(map[[32]byte]time.Time),
		attempts:        make(map[string]attempt),
		work:            make(chan struct{}, 2),
	}
	if s.persistSessions {
		now := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = db.PruneExpiredAdminSessions(ctx, now)
		if loaded, err := db.ListActiveAdminSessions(ctx, now); err == nil {
			for k, exp := range loaded {
				if len(s.sessions) >= maxSessions {
					break
				}
				s.sessions[k] = exp
			}
		}
		cancel()
	}
	return s
}

func (s *Service) AuthRequired() bool { return s.authRequired }

func (s *Service) Initialized(ctx context.Context) (bool, error) {
	if !s.authRequired {
		return true, nil
	}
	return s.db.AdminInitialized(ctx)
}

func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path != "/admin/session" && r.URL.Path != "/admin/session/setup" && r.URL.Path != "/admin/session/login" {
			s.fail(w, http.StatusNotFound, "not_found")
			return
		}
		if !s.authRequired && r.Method == http.MethodGet && r.URL.Path == "/admin/session" {
			s.write(w, http.StatusOK, map[string]bool{"initialized": true, "authenticated": true, "auth_required": false})
			return
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Path != "/admin/session" {
				s.fail(w, http.StatusNotFound, "not_found")
				return
			}
			initialized, err := s.Initialized(r.Context())
			if err != nil {
				s.fail(w, http.StatusInternalServerError, "unavailable")
				return
			}
			s.write(w, http.StatusOK, map[string]bool{"initialized": initialized, "authenticated": s.Authorized(r), "auth_required": s.authRequired})
		case http.MethodDelete:
			if !s.sameOrigin(r) {
				s.fail(w, http.StatusForbidden, "forbidden")
				return
			}
			if c, err := r.Cookie(cookieName); err == nil {
				s.remove(c.Value)
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.isHTTPS(r), SameSite: http.SameSiteStrictMode})
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			if !s.sameOrigin(r) {
				s.fail(w, http.StatusForbidden, "forbidden")
				return
			}
			ip := s.clientIP(r)
			if !s.allow(ip) {
				s.fail(w, http.StatusTooManyRequests, "rate_limited")
				return
			}
			var in struct {
				Token    string `json:"token"`
				Password string `json:"password"`
			}
			reader := http.MaxBytesReader(w, r.Body, maxBody)
			dec := json.NewDecoder(reader)
			if dec.Decode(&in) != nil || in.Password == "" {
				s.fail(w, http.StatusBadRequest, "invalid_request")
				return
			}
			var extra any
			if dec.Decode(&extra) != io.EOF {
				s.fail(w, http.StatusBadRequest, "invalid_request")
				return
			}
			switch r.URL.Path {
			case "/admin/session/setup":
				s.setup(w, r, ip, in.Token, in.Password)
			case "/admin/session/login":
				s.login(w, r, ip, in.Password)
			default:
				s.fail(w, http.StatusNotFound, "not_found")
			}
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			s.fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		}
	})
}

func (s *Service) setup(w http.ResponseWriter, r *http.Request, ip, token, password string) {
	if len(password) < 12 || len(password) > 72 {
		s.fail(w, http.StatusBadRequest, "invalid_request")
		return
	}
	initialized, err := s.Initialized(r.Context())
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "unavailable")
		return
	}
	if initialized {
		s.fail(w, http.StatusConflict, "already_initialized")
		return
	}
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], s.bootstrapHash[:]) != 1 || token == "" {
		s.failed(ip)
		s.fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !s.acquire(r.Context()) {
		s.fail(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	defer s.release()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "unavailable")
		return
	}
	s.clearAttempt(ip)
	if err = s.db.InitializeAdmin(r.Context(), hash); err != nil {
		s.fail(w, http.StatusConflict, "already_initialized")
		return
	}
	s.issue(w, r)
}

func (s *Service) login(w http.ResponseWriter, r *http.Request, ip, password string) {
	if len(password) > 72 || !s.acquire(r.Context()) {
		s.fail(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	defer s.release()
	hash, initialized, err := s.db.AdminPasswordHash(r.Context())
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "unavailable")
		return
	}
	if !initialized || bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		s.failed(ip)
		s.fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s.clearAttempt(ip)
	s.issue(w, r)
}

func (s *Service) Authorized(r *http.Request) bool {
	if !s.authRequired {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions && !s.sameOrigin(r) {
			return false
		}
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return false
	}
	key := sha256.Sum256([]byte(c.Value))
	now := time.Now()
	s.mu.Lock()
	expires, ok := s.sessions[key]
	if !ok || !now.Before(expires) {
		delete(s.sessions, key)
		s.mu.Unlock()
		if ok && s.persistSessions {
			_ = s.db.DeleteAdminSession(r.Context(), key)
		}
		return false
	}
	s.mu.Unlock()
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions && !s.sameOrigin(r) {
		return false
	}
	return true
}

func (s *Service) ConfirmPassword(ctx context.Context, password string) bool {
	if len(password) > 72 || !s.confirmAllowed() || !s.acquire(ctx) {
		return false
	}
	defer s.release()
	if ctx.Err() != nil {
		return false
	}
	hash, ok, err := s.db.AdminPasswordHash(ctx)
	if ctx.Err() != nil {
		return false
	}
	if err != nil || !ok || bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		s.confirmFailed()
		return false
	}
	return true
}

func (s *Service) issue(w http.ResponseWriter, r *http.Request) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.fail(w, http.StatusInternalServerError, "unavailable")
		return
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(value))
	now := time.Now()
	expires := now.Add(sessionTTL)
	s.mu.Lock()
	for k, exp := range s.sessions {
		if !now.Before(exp) {
			delete(s.sessions, k)
		}
	}
	if len(s.sessions) >= maxSessions {
		s.mu.Unlock()
		s.fail(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.sessions[key] = expires
	s.mu.Unlock()
	if s.persistSessions {
		_ = s.db.PruneExpiredAdminSessions(r.Context(), now)
		if err := s.db.SaveAdminSession(r.Context(), key, expires); err != nil {
			s.mu.Lock()
			delete(s.sessions, key)
			s.mu.Unlock()
			s.fail(w, http.StatusInternalServerError, "unavailable")
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", Expires: expires, MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, Secure: s.isHTTPS(r), SameSite: http.SameSiteStrictMode})
	s.write(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Service) isTrustedProxy(r *http.Request) bool {
	if len(s.trustedProxies) == 0 {
		return false
	}
	addr, ok := parsePeerAddr(r.RemoteAddr)
	if !ok {
		return false
	}
	return s.addrTrusted(addr)
}

func (s *Service) addrTrusted(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, prefix := range s.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func parsePeerAddr(remote string) (netip.Addr, bool) {
	host := strings.TrimSpace(remote)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func (s *Service) isHTTPS(r *http.Request) bool {
	if s.secureCookie || r.TLS != nil {
		return true
	}
	if !s.isTrustedProxy(r) {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = proto[:idx]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func (s *Service) sameOrigin(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	scheme := "http"
	if s.isHTTPS(r) {
		scheme = "https"
	}
	return strings.EqualFold(origin, scheme+"://"+r.Host)
}

func (s *Service) clientIP(r *http.Request) string {
	remote := clientIP(r)
	if !s.isTrustedProxy(r) {
		return remote
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		if addr, err := netip.ParseAddr(cf); err == nil {
			return addr.Unmap().String()
		}
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		var fallback string
		for i := len(parts) - 1; i >= 0; i-- {
			addr, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
			if err != nil {
				continue
			}
			addr = addr.Unmap()
			fallback = addr.String()
			if !s.addrTrusted(addr) {
				return addr.String()
			}
		}
		if fallback != "" {
			return fallback
		}
	}
	return remote
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
func (s *Service) allow(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[ip]
	now := time.Now()
	if ok && !a.until.IsZero() && !now.Before(a.until) {
		delete(s.attempts, ip)
		return true
	}
	return a.count < 10
}
func (s *Service) failed(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	a, exists := s.attempts[ip]
	if exists && !a.until.IsZero() && !now.Before(a.until) {
		a = attempt{}
	}
	if a.count == 0 {
		a.until = now.Add(time.Minute)
	}
	if a.count < 10 {
		a.count++
	}
	if exists || len(s.attempts) < 1024 {
		s.attempts[ip] = a
	}
}
func (s *Service) clearAttempt(ip string) { s.mu.Lock(); delete(s.attempts, ip); s.mu.Unlock() }
func (s *Service) acquire(ctx context.Context) bool {
	select {
	case s.work <- struct{}{}:
		if ctx.Err() != nil {
			s.release()
			return false
		}
		return true
	case <-ctx.Done():
		return false
	default:
		return false
	}
}
func (s *Service) release() { <-s.work }
func (s *Service) remove(value string) {
	key := sha256.Sum256([]byte(value))
	s.mu.Lock()
	delete(s.sessions, key)
	s.mu.Unlock()
	if s.persistSessions {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.db.DeleteAdminSession(ctx, key)
		cancel()
	}
}
func (s *Service) bootstrapEmpty() bool { return !s.bootstrapSet }

func (s *Service) confirmAllowed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	a := s.confirmFailures
	if !a.until.IsZero() && !now.Before(a.until) {
		s.confirmFailures = attempt{}
		return true
	}
	return a.count < 10
}

func (s *Service) confirmFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	a := s.confirmFailures
	if !a.until.IsZero() && !now.Before(a.until) {
		a = attempt{}
	}
	if a.count == 0 {
		a.until = now.Add(time.Minute)
	}
	if a.count < 10 {
		a.count++
	}
	s.confirmFailures = a
}

func (s *Service) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func (s *Service) fail(w http.ResponseWriter, status int, code string) {
	messages := map[string]string{
		"not_found": "未找到请求的资源", "forbidden": "请求来源不安全",
		"rate_limited": "请求过于频繁，请稍后再试", "invalid_request": "请求内容无效",
		"unauthorized": "凭据无效", "unavailable": "服务暂时不可用",
		"already_initialized": "管理员已完成初始化", "method_not_allowed": "不支持此请求方法",
	}
	message := messages[code]
	if message == "" {
		message = "请求失败"
	}
	s.write(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
