package service

import (
	"context"
	"encoding/base64"
	"errors"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

// fakeToken builds an unsigned JWT carrying the email claim the service reads.
func fakeToken(email string) string {
	payload, _ := json.Marshal(map[string]any{"https://api.openai.com/profile": map[string]any{"email": email}, "exp": time.Now().Add(48 * time.Hour).Unix()})
	return "h." + base64.RawURLEncoding.EncodeToString(payload) + ".s"
}

func newPinTestPool(t *testing.T) (*AccountService, *repository.Repository) {
	t.Helper()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	accounts := NewAccountService(repo, NewProxyService(&config.Config{Image: config.ImageSettings{AccountConcurrency: 3}}))
	var items []repository.Account
	for _, spec := range []struct{ email, status string }{{"a@x.test", "正常"}, {"b@x.test", "正常"}, {"c@x.test", "禁用"}} {
		email := spec.email
		items = append(items, repository.Account{AccessToken: fakeToken(email), Email: &email, Type: "plus", Status: spec.status, Quota: 50, Remaining: 50, CreatedAt: "2026-12-20T00:00:00Z"})
	}
	if _, _, err := repo.SaveAccounts(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	return accounts, repo
}

func TestPinnedImageLeaseUsesOnlyThatAccount(t *testing.T) {
	accounts, _ := newPinTestPool(t)
	ctx := WithPinnedAccount(context.Background(), "b@x.test")
	for range 3 { // the least-recently-used account would be a@x.test without the pin
		lease, err := accounts.AcquireImageLease(ctx, []string{"web"}, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if lease.Email != "b@x.test" {
			t.Fatalf("lease went to %s, want the pinned b@x.test", lease.Email)
		}
	}
}

func TestPinnedTextTokenNeverRotates(t *testing.T) {
	accounts, _ := newPinTestPool(t)
	ctx := WithPinnedAccount(context.Background(), "b@x.test")
	token, err := accounts.TextTokenForModel(ctx, map[string]bool{}, nil, "auto")
	if err != nil || tokenEmail(token) != "b@x.test" {
		t.Fatalf("pinned token for %q, err %v; want b@x.test", tokenEmail(token), err)
	}
	// After the pinned account has been tried, there is no fallback to other accounts.
	if _, err := accounts.TextTokenForModel(ctx, map[string]bool{token: true}, nil, "auto"); err == nil || !strings.Contains(err.Error(), "no other account") {
		t.Fatalf("second attempt = %v, want a no-fallback error", err)
	}
	if _, err := accounts.TextTokenForModel(WithPinnedAccount(context.Background(), "c@x.test"), nil, nil, "auto"); err == nil || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("disabled pinned account = %v, want not usable", err)
	}
	if _, err := accounts.TextTokenForModel(WithPinnedAccount(context.Background(), "zz@x.test"), nil, nil, "auto"); err == nil || !strings.Contains(err.Error(), "not in the pool") {
		t.Fatalf("unknown pinned account = %v, want not in the pool", err)
	}
}

func TestPoolStatusCountsAndDetails(t *testing.T) {
	accounts, repo := newPinTestPool(t)
	cooldown := time.Now().Add(time.Hour).Unix()
	repo.UpdateAccount(context.Background(), "b@x.test", map[string]any{"image_cooldown_until": cooldown, "cooldown_reason": "生图额度不足"})

	summary, err := accounts.PoolStatus(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"active": 1, "cooling_down": 1, "daily_limit": 0, "invalid": 0, "disabled": 1}
	for code, n := range want {
		if summary.Counts[code] != n {
			t.Errorf("counts[%s] = %d, want %d (all: %v)", code, summary.Counts[code], n, summary.Counts)
		}
	}
	if summary.Total != 3 || len(summary.Accounts) != 3 {
		t.Fatalf("non-admin summary: total=%d accounts=%d", summary.Total, len(summary.Accounts))
	}
	for _, item := range summary.Accounts {
		if item.ID == 0 || item.Email != "" || item.Nickname != "" || item.CooldownReason != nil {
			t.Fatalf("non-admin entry must carry only id/type/status/cooldown_until: %+v", item)
		}
	}

	detailed, _ := accounts.PoolStatus(context.Background(), true)
	if len(detailed.Accounts) != 3 {
		t.Fatalf("accounts = %d, want 3", len(detailed.Accounts))
	}
	for _, item := range detailed.Accounts {
		if item.Email == "b@x.test" && (item.Status != "cooling_down" || item.CooldownKind != "image" || item.CooldownUntil == nil) {
			t.Fatalf("cooling account = %+v", item)
		}
	}
}

func TestResolveAccountPinRespectsKeyPlans(t *testing.T) {
	accounts, repo := newPinTestPool(t)
	ctx := context.Background()
	b, _ := repo.AccountByEmail(ctx, "b@x.test") // plan "plus"
	if email, err := accounts.ResolveAccountPin(ctx, Identity{ID: "k", Role: "user", Plans: []string{"plus"}}, b.ID); err != nil || email != "b@x.test" {
		t.Fatalf("plus key -> plus account = %q, %v", email, err)
	}
	var pinErr *PinError
	if _, err := accounts.ResolveAccountPin(ctx, Identity{ID: "k", Role: "user", Plans: []string{"free"}}, b.ID); !errors.As(err, &pinErr) || pinErr.Code != "account_not_allowed" {
		t.Fatalf("free-only key -> plus account = %v, want account_not_allowed", err)
	}
	if _, err := accounts.ResolveAccountPin(ctx, Identity{ID: "admin", Role: "admin"}, b.ID); err != nil {
		t.Fatalf("admin -> any account = %v", err)
	}
	if _, err := accounts.ResolveAccountPin(ctx, Identity{ID: "admin", Role: "admin"}, 99999); !errors.As(err, &pinErr) || pinErr.Code != "account_not_found" {
		t.Fatalf("unknown id = %v, want account_not_found", err)
	}
}
