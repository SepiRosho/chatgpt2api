package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestPinAccountIsAdminOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		role   string
		header string
		status int
		pinned string
	}{
		{"admin", "a@x.test", http.StatusOK, "a@x.test"},
		{"user", "a@x.test", http.StatusForbidden, ""},
		{"user", "", http.StatusOK, ""},
	} {
		router := gin.New()
		seen := ""
		router.GET("/x", func(c *gin.Context) { c.Set("identity", service.Identity{ID: "k", Role: tc.role}); c.Next() }, PinAccount(nil), func(c *gin.Context) {
			seen = service.PinnedAccount(c.Request.Context())
			c.Status(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if tc.header != "" {
			req.Header.Set("X-Account-Email", tc.header)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.status || seen != tc.pinned {
			t.Errorf("role=%s header=%q: status %d pinned %q, want %d %q", tc.role, tc.header, rec.Code, seen, tc.status, tc.pinned)
		}
	}
}

func TestParseAccountID(t *testing.T) {
	for _, tc := range []struct {
		raw     any
		id      int64
		present bool
		bad     bool
	}{
		{nil, 0, false, false}, {"", 0, false, false}, {float64(7), 7, true, false}, {"12", 12, true, false},
		{float64(1.5), 0, true, true}, {"abc", 0, true, true}, {float64(-3), 0, true, true}, {true, 0, true, true},
	} {
		id, present, err := parseAccountID(tc.raw)
		if id != tc.id || present != tc.present || (err != nil) != tc.bad {
			t.Errorf("parseAccountID(%#v) = %d, %v, %v", tc.raw, id, present, err)
		}
	}
}
