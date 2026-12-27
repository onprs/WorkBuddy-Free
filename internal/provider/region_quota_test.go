package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

func TestQuotaReadOnlySummaryForBothRegions(t *testing.T) {
	for _, region := range []string{"cn", "intl"} {
		t.Run(region, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/billing/meter/get-user-resource-summary" || r.Method != http.MethodPost {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Domain") != "verified.example" {
					t.Errorf("auth headers missing")
				}
				if strings.TrimSpace(readTestBody(r)) != "{}" {
					t.Error("unexpected quota request body")
				}
				if region == "intl" && r.Header.Get("X-IDE-Type") != "WorkBuddy" {
					t.Error("international profile headers missing")
				}
				fmt.Fprint(w, `{"code":0,"data":{"Packages":[{"PackageName":"Standard","CycleRemainCapacity":"12.5","CycleTotalCapacity":"30","CapacityUnit":"credits"}]}}`)
			}))
			defer server.Close()
			client := New(time.Second)
			client.HTTP = server.Client()
			client.Bases[region] = server.URL
			q, err := client.Quota(context.Background(), credential.Credential{Region: region, Domain: "verified.example", AccessToken: "test-token"})
			if err != nil || q.Remaining == nil || *q.Remaining != 12.5 || q.Total == nil || *q.Total != 30 || q.Unit != "credits" || q.Plan != "Standard" {
				t.Fatalf("quota = %#v, err = %v", q, err)
			}
		})
	}
}

func TestQuotaRejectsMixedUnits(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"Packages":[{"CycleRemainCapacity":5,"CycleTotalCapacity":10,"CapacityUnit":"token"},{"CycleRemainCapacity":2,"CycleTotalCapacity":4,"CapacityUnit":"request"}]}}`)
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	quota, err := client.Quota(context.Background(), credential.Credential{Region: "cn", UID: "user", AccessToken: "token"})
	if !errors.Is(err, ErrQuotaUnsupported) || quota.Remaining != nil {
		t.Fatalf("quota=%#v err=%v", quota, err)
	}
}

func TestCredentialRequestsDoNotFollowRedirects(t *testing.T) {
	called := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/config" {
			http.Redirect(w, r, "/credential-target", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/credential-target" {
			called = true
		}
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	_, err := client.Models(context.Background(), credential.Credential{Region: "cn", AccessToken: "sensitive-token"})
	if err == nil {
		t.Fatal("redirected model request unexpectedly succeeded")
	}
	if called {
		t.Fatal("credential-bearing request followed redirect")
	}
}

func readTestBody(r *http.Request) string {
	data, _ := io.ReadAll(r.Body)
	return string(data)
}

func TestInternationalOAuthStateUsesProfileAndCookies(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("platform") != "workbuddy-ai" {
			t.Errorf("platform = %q", r.URL.Query().Get("platform"))
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "WorkBuddy AI") {
			t.Errorf("UA = %q", r.Header.Get("User-Agent"))
		}
		http.SetCookie(w, &http.Cookie{Name: "oauth_session", Value: "session", Path: "/"})
		fmt.Fprint(w, `{"code":0,"data":{"state":"state-a","authUrl":"https://login.example/authorize"}}`)
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	login, err := client.StartLogin(context.Background(), "intl")
	if err != nil || login.Region != "intl" {
		t.Fatalf("login = %#v, err = %v", login, err)
	}
	parsed, _ := url.Parse(server.URL)
	if got := client.logins[login.ID].client.Jar.Cookies(parsed); len(got) != 1 || got[0].Name != "oauth_session" {
		t.Fatalf("OAuth cookies = %#v", got)
	}
}
