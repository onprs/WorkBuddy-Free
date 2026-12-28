package store

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

func TestCheckinSlotPersistenceAndExhaustedRecovery(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "checkin.db"), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	acc := credential.Credential{ID: "cn:u1", Region: "cn", UID: "u1", AccessToken: "tok", Enabled: true}
	if err := s.SaveAccount(acc); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountHealth(t.Context(), acc.ID, "Exhausted", "upstream_quota_exhausted", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	remain := 100.0
	if err := s.SaveQuota(t.Context(), AccountState{AccountID: acc.ID, Plan: "体验版", QuotaRemaining: &remain, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}
	states, err := s.AccountStates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if states[acc.ID].Status != "Active" || states[acc.ID].ReadyAt != 0 {
		t.Fatalf("status = %q ready_at = %d, want Active/0 after positive quota sync", states[acc.ID].Status, states[acc.ID].ReadyAt)
	}

	if err := s.SaveAccountCheckin(t.Context(), AccountCheckin{
		AccountID: acc.ID, PlanDay: "2026-12-28", Status: "pending", FirstAt: 1000, RetryAt: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	ok, err := s.ClaimCheckinSlot(t.Context(), acc.ID, "2026-12-28", 1, 1000)
	if err != nil || !ok {
		t.Fatalf("first ClaimCheckinSlot = %t, %v", ok, err)
	}
	ok2, err := s.ClaimCheckinSlot(t.Context(), acc.ID, "2026-12-28", 1, 1001)
	if err != nil || ok2 {
		t.Fatalf("duplicate ClaimCheckinSlot should fail: %t, %v", ok2, err)
	}
	if err := s.RecoverInterruptedCheckins(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccountCheckin(t.Context(), acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" || got.Attempts != 1 || got.RetryEnd {
		t.Fatalf("unexpected recovered checkin: %+v", got)
	}
}

func TestSettingsCheckinValidation(t *testing.T) {
	def := DefaultSettings()
	if err := def.Validate(); err != nil {
		t.Fatalf("default settings invalid: %v", err)
	}
	bad := def
	bad.CheckinWindowStart = "10:00"
	bad.CheckinWindowEnd = "09:00"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected inverted checkin window to fail")
	}
	bad2 := def
	bad2.CheckinWindowStart = "invalid"
	if err := bad2.Validate(); err == nil {
		t.Fatal("expected bad clock format to fail")
	}
	for _, strategy := range []string{"round_robin", "least_connections", "expiry_first", "quota_weighted"} {
		s := def
		s.Strategy = strategy
		if err := s.Validate(); err != nil {
			t.Fatalf("valid strategy %q rejected: %v", strategy, err)
		}
	}
	badStrat := def
	badStrat.Strategy = "unknown"
	if err := badStrat.Validate(); err == nil {
		t.Fatal("expected invalid strategy to fail")
	}
	for _, mode := range []string{"failover", "strict"} {
		s := def
		s.StickyMode = mode
		if err := s.Validate(); err != nil {
			t.Fatalf("valid sticky mode %q rejected: %v", mode, err)
		}
	}
	badSticky := def
	badSticky.StickyMode = "random"
	if err := badSticky.Validate(); err == nil {
		t.Fatal("expected invalid sticky mode to fail")
	}
}

func TestSaveQuotaMarksExhaustedOnZeroAndPreservesInvalid(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "quota_exhaust.db"), bytes.Repeat([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()

	active := credential.Credential{ID: "cn:q-active", Region: "cn", UID: "q-active", AccessToken: "tok1", Enabled: true}
	invalid := credential.Credential{ID: "cn:q-invalid", Region: "cn", UID: "q-invalid", AccessToken: "tok2", Enabled: true}
	if err := s.SaveAccount(active); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccount(invalid); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountHealth(ctx, invalid.ID, "Invalid", "upstream_unauthorized", time.Time{}); err != nil {
		t.Fatal(err)
	}

	zero := 0.0
	if err := s.SaveQuota(ctx, AccountState{AccountID: active.ID, Plan: "free", QuotaRemaining: &zero, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveQuota(ctx, AccountState{AccountID: invalid.ID, Plan: "free", QuotaRemaining: &zero, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}

	states, err := s.AccountStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if states[active.ID].Status != "Exhausted" || states[active.ID].LastError != "upstream_quota_exhausted" || states[active.ID].ReadyAt != 0 {
		t.Fatalf("active account with 0 quota = %+v, want Exhausted", states[active.ID])
	}
	if states[invalid.ID].Status != "Invalid" {
		t.Fatalf("invalid account was overwritten by SaveQuota: %+v", states[invalid.ID])
	}

	positive := 50.0
	if err := s.SaveQuota(ctx, AccountState{AccountID: active.ID, Plan: "free", QuotaRemaining: &positive, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}
	states, err = s.AccountStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if states[active.ID].Status != "Active" || states[active.ID].LastError != "" {
		t.Fatalf("recovered account = %+v, want Active", states[active.ID])
	}
}
