package service

import (
	"context"
	"github.com/basketikun/chatgpt2api/internal/muse"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// PoolAccountStatus is one account in GET /api/pool/status. Every key sees id, type, status and
// cooldown_until (enough to choose an account_id); the other fields are for the admin key only.
type PoolAccountStatus struct {
	ID             int64   `json:"id"`
	Email          string  `json:"email,omitempty"`
	Nickname       string  `json:"nickname,omitempty"`
	Type           string  `json:"type"`
	Status         string  `json:"status"` // active | cooling_down | daily_limit | invalid | disabled
	CooldownKind   string  `json:"cooldown_kind,omitempty"`
	CooldownUntil  *string `json:"cooldown_until,omitempty"`
	CooldownReason *string `json:"cooldown_reason,omitempty"`
	ImagesToday    int     `json:"images_today"`
	// Remaining is what the per-account daily cap still allows today; null when no cap is set.
	// (The stored upstream "remaining" is not exposed: ChatGPT keeps reporting the plan's nominal
	// value, so limits are tracked through cooldowns instead.)
	Remaining     *int    `json:"remaining"`
	ImageInflight int     `json:"image_inflight"`
	LastUsedAt    *string `json:"last_used_at,omitempty"`
	LastError     *string `json:"last_error,omitempty"`
}

// PoolStatus summarizes the account pool: totals per status and one entry per account (full
// details for the admin key). Statuses combine the stored status with runtime cooldowns.
type PoolStatus struct {
	Muse        map[string]any      `json:"muse,omitempty"`
	Total       int                 `json:"total"`
	Counts      map[string]int      `json:"counts"`
	ImagesToday int                 `json:"images_today"`
	DailyLimit  int                 `json:"daily_limit_per_account"`
	CheckedAt   string              `json:"checked_at"`
	Accounts    []PoolAccountStatus `json:"accounts,omitempty"`
}

// poolStatusCode maps the panel's (Chinese) effective status to a stable API code.
func poolStatusCode(item repository.Account, dailyLimit int, now time.Time) (string, string) {
	switch item.Status {
	case "禁用":
		return "disabled", ""
	case "异常":
		return "invalid", ""
	}
	_, kind := item.EffectiveStatus(dailyLimit, now)
	switch kind {
	case "":
		return "active", ""
	case "daily_limit":
		return "daily_limit", ""
	default:
		return "cooling_down", kind
	}
}

func (s *AccountService) PoolStatus(ctx context.Context, admin bool) (PoolStatus, error) {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return PoolStatus{}, err
	}
	now := time.Now().UTC()
	dailyLimit := s.DailyLimit()
	result := PoolStatus{
		Total:      len(items),
		Counts:     map[string]int{"active": 0, "cooling_down": 0, "daily_limit": 0, "invalid": 0, "disabled": 0},
		DailyLimit: dailyLimit,
		CheckedAt:  now.Format(time.RFC3339),
	}
	for _, item := range items {
		code, kind := poolStatusCode(item, dailyLimit, now)
		result.Counts[code]++
		today := item.TodayImageCount(now)
		result.ImagesToday += today
		entry := PoolAccountStatus{ID: item.ID, Type: item.Type, Status: code, CooldownKind: kind, ImagesToday: today, Remaining: capRemaining(dailyLimit, today), ImageInflight: item.ImageInflight}
		if code == "cooling_down" {
			until := max(item.ImageCooldownUntil, item.UploadCooldownUntil)
			stamp := time.Unix(until, 0).UTC().Format(time.RFC3339)
			entry.CooldownUntil = &stamp
			if admin {
				entry.CooldownReason = item.CooldownReason
			}
		}
		if admin {
			entry.Nickname, entry.LastUsedAt, entry.LastError = item.Nickname, item.LastUsedAt, item.LastError
			if item.Email != nil {
				entry.Email = *item.Email
			}
		}
		result.Accounts = append(result.Accounts, entry)
	}
	if s.proxy != nil && s.proxy.config != nil {
		client := muse.NewClient(s.proxy.config)
		if client.Enabled() {
			today, err := s.repo.MuseImages(ctx, repository.ShanghaiDay(now))
			if err != nil {
				return PoolStatus{}, err
			}
			result.Muse = musePool(ctx, client, admin, today)
		}
	}
	return result, nil
}

func musePool(ctx context.Context, client *muse.Client, admin bool, today map[string]int) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	accounts, err := client.Accounts(ctx)
	if err != nil {
		message := "Muse is unavailable"
		if admin {
			message = err.Error()
		}
		return map[string]any{"reachable": false, "error": message}
	}
	counts := map[string]int{"disabled": 0, "invalid": 0, "cooling_down": 0, "active": 0}
	entries := make([]map[string]any, 0, len(accounts))
	now := float64(time.Now().Unix())
	for _, a := range accounts {
		until, _ := a["video_cooldown_until"].(float64)
		status := "active"
		switch {
		case a["enabled"] == false:
			status = "disabled"
		case a["ok"] == false:
			status = "invalid"
		case until > now:
			status = "cooling_down"
		}
		counts[status]++
		id, _ := a["id"].(string)
		entry := map[string]any{"id": a["id"], "status": status, "images_today": today[id], "video_24h_count": a["video_24h_count"], "video_cooldown_until": a["video_cooldown_until"]}
		if admin {
			entry["label"], entry["note"] = a["label"], a["note"]
		}
		entries = append(entries, entry)
	}
	return map[string]any{"reachable": true, "total": len(entries), "counts": counts, "accounts": entries}
}

// capRemaining is what the per-account daily cap still allows; nil when there is no cap.
func capRemaining(limit, today int) *int {
	if limit <= 0 {
		return nil
	}
	left := max(0, limit-today)
	return &left
}
