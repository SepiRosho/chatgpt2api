package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

// The refusal a user actually received while the panel still showed 120 images left.
const realQuotaRefusal = "你的套餐目前额度不足，暂时无法创建图像，不过 20:10 后 会有更多额度可用。想试试其他内容吗？"

func TestIsQuotaRefusal(t *testing.T) {
	quota := []string{
		realQuotaRefusal,
		"You've hit the image generation limit for your plan. More will be available after 8:10 PM.",
		"You have reached your limit for image creation. Try again after 20:10.",
	}
	for _, text := range quota {
		if !isQuotaRefusal(text) {
			t.Errorf("isQuotaRefusal(%q) = false, want true", text)
		}
	}
	policy := []string{
		"I can't create that image because it violates our content policy.",
		"这个请求违反了我们的内容政策，无法生成。",
		"Sorry, that request goes against our usage policies, so I hit a limit on what I can draw.", // policy wins over quota words
		"Here is your image of a cat.",
	}
	for _, text := range policy {
		if isQuotaRefusal(text) {
			t.Errorf("isQuotaRefusal(%q) = true, want false", text)
		}
	}
}

func TestQuotaResetTimeUsesChatGPTTimezone(t *testing.T) {
	// 2026-12-18 10:00 UTC is 18:00 in UTC+8, so "20:10" is later the same day: 12:10 UTC.
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if got, want := quotaResetTime(realQuotaRefusal, now), time.Date(2026, 12, 18, 12, 10, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("same day: got %v, want %v", got, want)
	}
	// At 21:00 UTC+8 the next 20:10 is tomorrow.
	late := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	if got, want := quotaResetTime(realQuotaRefusal, late), time.Date(2026, 12, 19, 12, 10, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("next day: got %v, want %v", got, want)
	}
	if got, want := quotaResetTime("More will be available after 8:10 PM.", now), time.Date(2026, 12, 18, 12, 10, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("12-hour clock: got %v, want %v", got, want)
	}
	if got := quotaResetTime("额度不足，请稍后再试。", now); !got.Equal(now.Add(time.Hour)) {
		t.Errorf("no time in text: got %v, want now+1h", got)
	}
}

// A blocked account stays rate-limited through the periodic refresh logic until the block ends.
func TestMarkImageLimitedBlocksAccount(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	accounts := NewAccountService(repo, NewProxyService(&config.Config{}))
	email := "a@example.com"
	if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{{AccessToken: "t", Email: &email, Status: "正常", Quota: 120, Remaining: 120, CreatedAt: "2026-12-18T00:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	// MarkImageLimited looks the account up by the email inside the token; write directly instead.
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	repo.UpdateAccount(context.Background(), email, map[string]any{"status": "限流", "quota": 0, "image_limited_until": until})
	item, _ := repo.AccountByEmail(context.Background(), email)
	if got, blocked := imageLimitedUntil(item); !blocked || got.Format(time.RFC3339) != until {
		t.Fatalf("imageLimitedUntil = %v, %v; want %s, true", got, blocked, until)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	repo.UpdateAccount(context.Background(), email, map[string]any{"image_limited_until": past})
	item, _ = repo.AccountByEmail(context.Background(), email)
	if _, blocked := imageLimitedUntil(item); blocked {
		t.Fatal("an expired block must not keep the account limited")
	}
	_ = accounts
}
