package service

import (
	"testing"
	"time"
)

// A refusal received in production while the panel still showed 120 images left on every
// account. It must be classified as a per-account plan quota refusal (cooldown + retry on
// another account), never as a content-policy refusal, with the cooldown ending at 20:10
// in ChatGPT's timezone (Asia/Shanghai, UTC+8).
func TestRealPlanQuotaRefusalIsClassifiedAsQuota(t *testing.T) {
	const refusal = "你的套餐目前额度不足，暂时无法创建图像，不过 20:10 后 会有更多额度可用。想试试其他内容吗？"
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC) // 18:00 in UTC+8
	decision := ClassifyAssistantNoImageText(refusal, now)
	if decision.Kind != AssistantTextImageQuota {
		t.Fatalf("Kind = %v, want AssistantTextImageQuota (reason %q)", decision.Kind, decision.Reason)
	}
	// parseCooldownTarget adds a deliberate 60-second safety margin: 20:10 UTC+8 + 1 min.
	if want := time.Date(2026, 12, 18, 12, 11, 0, 0, time.UTC).Unix(); decision.CooldownUntil != want {
		t.Fatalf("CooldownUntil = %v, want %v (20:10 UTC+8 plus 1 min margin)", time.Unix(decision.CooldownUntil, 0).UTC(), time.Unix(want, 0).UTC())
	}
}
