package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Requests can be pinned to one pool account so every upstream call uses it (no rotation):
//   - by pool account ID: body field account_id, header X-Account-Id or ?account_id= — any key,
//     limited to accounts whose plan the key may use;
//   - by email: header X-Account-Email — admin key only (emails are private).
// The IDs are listed by GET /api/pool/status and shown on the Account Pool page.

type pinResolver func(ctx context.Context, identity service.Identity, id int64) (string, error)

// PinAccount applies the X-Account-Email / X-Account-Id headers and the account_id query
// parameter to every request in the group.
func PinAccount(accounts *service.AccountService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if email := strings.TrimSpace(c.GetHeader("X-Account-Email")); email != "" {
			if identity(c).Role != "admin" {
				writePinError(c, &service.PinError{Status: http.StatusForbidden, Code: "account_pin_forbidden", Message: "only the admin key can choose an account by email (X-Account-Email); use account_id instead"})
				c.Abort()
				return
			}
			c.Request = c.Request.WithContext(service.WithPinnedAccount(c.Request.Context(), email))
		}
		raw := strings.TrimSpace(c.GetHeader("X-Account-Id"))
		if raw == "" {
			raw = strings.TrimSpace(c.Query("account_id"))
		}
		if raw != "" && !pinAccountID(c, accounts.ResolveAccountPin, raw) {
			c.Abort()
			return
		}
		c.Next()
	}
}

// pinAccountID pins the request to the pool account in raw (a JSON number, numeric string or
// nil). It returns false after writing an error response.
func pinAccountID(c *gin.Context, resolve pinResolver, raw any) bool {
	id, present, err := parseAccountID(raw)
	if !present {
		return true
	}
	if err != nil {
		writePinError(c, &service.PinError{Status: http.StatusBadRequest, Code: "invalid_account_id", Message: err.Error()})
		return false
	}
	email, err := resolve(c.Request.Context(), identity(c), id)
	if err != nil {
		var pinErr *service.PinError
		if errors.As(err, &pinErr) {
			writePinError(c, pinErr)
		} else {
			writeError(c, http.StatusInternalServerError, err)
		}
		return false
	}
	c.Request = c.Request.WithContext(service.WithPinnedAccount(c.Request.Context(), email))
	return true
}

func parseAccountID(raw any) (int64, bool, error) {
	switch value := raw.(type) {
	case nil:
		return 0, false, nil
	case float64:
		if value != float64(int64(value)) || value <= 0 {
			return 0, true, fmt.Errorf("account_id must be a positive integer")
		}
		return int64(value), true, nil
	case json.Number:
		id, err := value.Int64()
		if err != nil || id <= 0 {
			return 0, true, fmt.Errorf("account_id must be a positive integer")
		}
		return id, true, nil
	case string:
		value = strings.TrimSpace(value)
		if value == "" {
			return 0, false, nil
		}
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return 0, true, fmt.Errorf("account_id must be a positive integer")
		}
		return id, true, nil
	default:
		return 0, true, fmt.Errorf("account_id must be a positive integer")
	}
}

// writePinError answers in both the panel's ({detail:{error}}) and OpenAI's ({error:{...}}) shapes.
func writePinError(c *gin.Context, err *service.PinError) {
	c.JSON(err.Status, gin.H{
		"detail": gin.H{"error": err.Message, "code": err.Code},
		"error":  gin.H{"message": err.Message, "type": "invalid_request_error", "code": err.Code, "param": "account_id"},
	})
}

// PoolStatusHandler serves GET /api/pool/status: counts plus each account's ID, plan and status
// for any valid key; emails, nicknames, cooldown reasons and errors only for the admin key.
type PoolStatusHandler struct{ accounts *service.AccountService }

func NewPoolStatusHandler(accounts *service.AccountService) *PoolStatusHandler {
	return &PoolStatusHandler{accounts: accounts}
}

func (h *PoolStatusHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/pool/status", h.status)
}

func (h *PoolStatusHandler) status(c *gin.Context) {
	result, err := h.accounts.PoolStatus(c.Request.Context(), identity(c).Role == "admin")
	if err != nil {
		writeError(c, http.StatusInternalServerError, errors.New("could not read the account pool"))
		return
	}
	c.JSON(http.StatusOK, result)
}
