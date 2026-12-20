package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// An admin can pin a request to one pool account (X-Account-Email header). The pin travels in
// the request context to text, voice and image account selection, and into background tasks.

type pinnedAccountKey struct{}

// WithPinnedAccount returns ctx carrying the email of the account every upstream call must use.
func WithPinnedAccount(ctx context.Context, email string) context.Context {
	email = strings.TrimSpace(email)
	if email == "" {
		return ctx
	}
	return context.WithValue(ctx, pinnedAccountKey{}, email)
}

// PinnedAccount returns the pinned account email, or "" when the pool should rotate as usual.
func PinnedAccount(ctx context.Context) string {
	email, _ := ctx.Value(pinnedAccountKey{}).(string)
	return email
}

// PinError explains why a requested pool account can't be used for a request.
type PinError struct {
	Status  int
	Code    string
	Message string
}

func (e *PinError) Error() string { return e.Message }

// ResolveAccountPin checks that the caller may use the pool account with this ID and returns
// its email (what the pin context carries). Any key may pin by ID, but only to accounts whose
// plan the key is allowed to use; the admin key may pin to any account.
func (s *AccountService) ResolveAccountPin(ctx context.Context, identity Identity, id int64) (string, error) {
	item, err := s.repo.AccountByID(ctx, id)
	if errors.Is(err, repository.ErrNotFound) || (err == nil && item.Email == nil) {
		return "", &PinError{Status: http.StatusNotFound, Code: "account_not_found", Message: fmt.Sprintf("account_id %d is not in the pool", id)}
	}
	if err != nil {
		return "", err
	}
	if identity.Role != "admin" && len(identity.Plans) > 0 && !slices.Contains(identity.Plans, item.Type) {
		return "", &PinError{Status: http.StatusForbidden, Code: "account_not_allowed", Message: fmt.Sprintf("account_id %d (plan %s) is not available to this key", id, item.Type)}
	}
	return *item.Email, nil
}

// ResolveAccountPin is exposed on AIService for handlers that only hold the AI service.
func (s *AIService) ResolveAccountPin(ctx context.Context, identity Identity, id int64) (string, error) {
	return s.accounts.ResolveAccountPin(ctx, identity, id)
}
