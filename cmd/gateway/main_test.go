package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
	"github.com/onprs/workbuddy-free/internal/transport"
)

func TestProxyResolverResolvesStoredProxyID(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "proxy.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var proxyHits atomic.Int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxyServer.Close()

	name := "local-http-proxy"
	addr := proxyServer.URL
	saved, err := db.SaveProxy(context.Background(), "", &name, &addr)
	if err != nil {
		t.Fatal(err)
	}

	resolver := newProxyResolver(db, 5*time.Second)

	// 空值与 direct 均可解析
	if c, err := resolver(context.Background(), ""); err != nil || c == nil {
		t.Fatalf("empty proxyID failed: %v", err)
	}
	if c, err := resolver(context.Background(), "direct"); err != nil || c == nil {
		t.Fatalf("direct proxyID failed: %v", err)
	}
	// 不存在的代理 ID 应报错
	if _, err := resolver(context.Background(), "px_missing"); err == nil {
		t.Fatal("expected missing proxy ID to fail")
	}

	// 验证通过 provider.Client + ResolveHTTP 实际经由已保存代理 ID 转发请求
	client := provider.New(5 * time.Second)
	client.ResolveHTTP = resolver
	httpClient, err := client.ResolveHTTP(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("ResolveHTTP(%q) error = %v", saved.ID, err)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/", nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("proxied HTTP request failed: %v", err)
	}
	_ = resp.Body.Close()
	if proxyHits.Load() != 1 {
		t.Fatalf("expected 1 proxy hit, got %d", proxyHits.Load())
	}

	// 验证 provider.Client.TestProxy 通过 transport.WithProxy 走代理 ID 不报 invalid proxy URL
	ctx := transport.WithProxy(context.Background(), saved.ID)
	client.Bases["intl"] = "https://example.invalid"
	// Proxy server handles non-CONNECT only for HTTP; verifying httpClient(ctx) resolves proxyID cleanly
	// by checking TestProxy against an HTTP proxy returns a proxy-stage error rather than "invalid proxy URL".
	if _, testErr := client.TestProxy(ctx); testErr != nil && testErr.Error() == "invalid proxy URL" {
		t.Fatalf("TestProxy failed to resolve proxy ID: %v", testErr)
	}
}
