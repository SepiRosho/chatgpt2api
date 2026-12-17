package service

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// When ChatGPT refuses to draw, it answers with text instead of an image. That text is
// either a content-policy refusal (same for every account) or a quota refusal for this
// account, e.g. "你的套餐目前额度不足，暂时无法创建图像，不过 20:10 后 会有更多额度可用。"
// Quota refusals can happen even while /backend-api/conversation/init still reports
// image_gen quota left, so the account is blocked locally until the time ChatGPT names.

// upstreamTimezone matches the "timezone" we send to ChatGPT (Asia/Shanghai, UTC+8), so
// times in its replies are in this zone.
var upstreamTimezone = time.FixedZone("UTC+8", 8*60*60)

// defaultQuotaBlock is used when a quota refusal names no time.
const defaultQuotaBlock = time.Hour

var (
	policyHints = []string{"policy", "policies", "guideline", "violat", "not allowed to", "政策", "违反", "违规", "准则", "不允许"}
	quotaHints  = []string{
		"额度不足", "额度已用", "额度用完", "用完了", "更多额度", "达到上限", "已达上限", "达到限制", "生成上限",
		"limit", "quota", "you've reached", "you have reached", "hit the", "more available", "try again after", "try again at", "usage cap",
	}
	clockPattern = regexp.MustCompile(`(?i)\b(\d{1,2}):(\d{2})\s*(am|pm)?`)
)

// isQuotaRefusal reports whether a text-only reply is a per-account quota refusal
// rather than a content-policy refusal.
func isQuotaRefusal(text string) bool {
	lower := strings.ToLower(text)
	for _, hint := range policyHints {
		if strings.Contains(lower, hint) {
			return false
		}
	}
	for _, hint := range quotaHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}

// quotaResetTime returns when the refusal says more quota is available: the next
// occurrence of the HH:MM it mentions (in ChatGPT's timezone), or now+1h if none.
func quotaResetTime(text string, now time.Time) time.Time {
	match := clockPattern.FindStringSubmatch(text)
	if match == nil {
		return now.Add(defaultQuotaBlock)
	}
	hour, _ := strconv.Atoi(match[1])
	minute, _ := strconv.Atoi(match[2])
	switch strings.ToLower(match[3]) {
	case "pm":
		if hour < 12 {
			hour += 12
		}
	case "am":
		if hour == 12 {
			hour = 0
		}
	}
	if hour > 23 || minute > 59 {
		return now.Add(defaultQuotaBlock)
	}
	local := now.In(upstreamTimezone)
	reset := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, upstreamTimezone)
	if !reset.After(local) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset.UTC()
}
