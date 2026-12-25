package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/muse"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

func museError(c *gin.Context, status int, code, message string) {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "server_error"
	}
	c.JSON(status, gin.H{"error": gin.H{"message": message, "type": typ, "code": code}, "detail": gin.H{"error": message, "code": code}})
}

func allowMuse(c *gin.Context, client *muse.Client, pin any) bool {
	if !client.Enabled() {
		museError(c, 400, "muse_disabled", "Muse is disabled")
		return false
	}
	if _, present, _ := parseAccountID(pin); present || service.PinnedAccount(c.Request.Context()) != "" {
		writePinError(c, &service.PinError{Status: 400, Code: "account_pin_unsupported", Message: "Choosing an account isn't supported for Muse models yet"})
		return false
	}
	return true
}

// museOnly serves endpoints that exist for Muse models only (token counting, compaction).
func (h *AIHandler) museOnly(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, 400, err)
		return
	}
	if !h.museText(c, body) {
		museError(c, 400, "unsupported_model", "This endpoint is only available for Muse models")
	}
}

// RegisterMuseViewer exposes the sidecar's browser sign-in window: one page and its WebSocket.
// Both need the random token issued when an admin starts a sign-in; the sidecar checks it.
func RegisterMuseViewer(engine *gin.Engine, cfg *config.Config, client *muse.Client) {
	view := func(c *gin.Context) {
		session := c.Param("session")
		target, err := url.Parse(cfg.MuseConfig().BaseURL)
		if !client.Enabled() || err != nil || !viewerSession.MatchString(session) || c.Query("token") == "" {
			c.Status(http.StatusNotFound)
			return
		}
		proxy := &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.Out.Host = target.Host
				// The token is the only credential the sidecar should see.
				r.Out.Header.Del("Authorization")
				r.Out.Header.Del("Cookie")
				r.Out.Header.Del("Origin")
				r.Out.Header.Del("Accept-Encoding")
			},
			ModifyResponse: isolateViewer,
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
		}
		proxy.ServeHTTP(c.Writer, c.Request)
	}
	engine.GET("/guided-login/:session", view)
	engine.GET("/admin/guided-login/ws/:session", view)
}

// isolateViewer sandboxes the sidecar's page. It is served from the panel's own address, so without
// this its script could read the admin key the panel keeps in localStorage. The sandbox takes its
// storage away; the stand-in below keeps the page working and makes it start in English.
func isolateViewer(resp *http.Response) error {
	resp.Header.Set("Referrer-Policy", "no-referrer")
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	resp.Header.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals")
	page, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return err
	}
	page = bytes.Replace(page, []byte("<head>"), []byte("<head>"+viewerStorage), 1)
	resp.Body = io.NopCloser(bytes.NewReader(page))
	resp.ContentLength = int64(len(page))
	resp.Header.Set("Content-Length", strconv.Itoa(len(page)))
	return nil
}

const viewerStorage = `<script>{const kept={muse2api_lang:"en"};Object.defineProperty(window,"localStorage",{value:{getItem:k=>kept[k]??null,setItem:(k,v)=>{kept[k]=String(v)},removeItem:k=>{delete kept[k]}}})}</script>`

var viewerSession = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

func imagePin(c *gin.Context, tasks *service.TaskService, model string, pin any) bool {
	if client := tasks.MuseImage(model); client != nil {
		return allowMuse(c, client, pin)
	}
	return pinAccountID(c, tasks.ResolveAccountPin, pin)
}

func (h *AIHandler) museText(c *gin.Context, body map[string]any) bool {
	model, _ := body["model"].(string)
	client := h.service.Muse
	if !client.IsMuseModel(model) {
		return false
	}
	if !allowMuse(c, client, body["account_id"]) {
		return true
	}
	delete(body, "account_id")
	data, err := json.Marshal(body)
	if err != nil {
		writeError(c, 400, err)
		return true
	}
	path := c.Request.URL.Path
	log := h.logs.NewCallLog(identity(c), path, model, "Muse ", "", time.Now())
	status, err := forwardMuse(c, client, path, bytes.NewReader(data), "application/json")
	detail := map[string]any{"account_email": "muse", "http_status": status}
	if err != nil {
		detail["error"] = err.Error()
	}
	if err != nil || status/100 != 2 {
		log.Save("failed", "failed", detail)
	} else {
		log.Save("completed", "success", detail)
	}
	return true
}

type flushWriter struct{ gin.ResponseWriter }

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.Flush()
	return n, err
}

func forwardMuse(c *gin.Context, client *muse.Client, path string, body io.Reader, typ string) (int, error) {
	header := http.Header{}
	if typ != "" {
		header.Set("Content-Type", typ)
	}
	resp, err := client.Do(c.Request.Context(), c.Request.Method, path, body, header)
	if err != nil {
		museError(c, 502, "muse_unavailable", "Muse is unavailable")
		return 502, err
	}
	defer resp.Body.Close()
	// czg answers 401 both for a wrong sidecar key and for an expired Muse session. Passed through,
	// that would look like the caller's own key failing (and sign the panel out), so report it as 502.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		message := "Muse rejected the request"
		var payload struct{ Detail any }
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload) == nil {
			if text, ok := payload.Detail.(string); ok && text != "" {
				message = text
			}
		}
		museError(c, http.StatusBadGateway, "muse_auth_failed", message)
		return http.StatusBadGateway, nil
	}
	contentType := resp.Header.Get("Content-Type")
	c.Header("Content-Type", contentType)
	c.Status(resp.StatusCode)
	var dst io.Writer = c.Writer
	if strings.HasPrefix(contentType, "text/event-stream") {
		c.Writer.Flush()
		dst = flushWriter{c.Writer}
	}
	_, err = io.Copy(dst, resp.Body)
	return resp.StatusCode, err
}

// stats, when set, adds its fields (fallback queue, images made today) to /muse/status.
func RegisterMuseAdmin(router *gin.RouterGroup, cfg *config.Config, client *muse.Client, stats func(context.Context) map[string]any) {
	router.GET("/muse/status", func(c *gin.Context) {
		settings := cfg.MuseConfig()
		result := gin.H{"enabled": settings.Enabled, "base_url": settings.BaseURL, "reachable": false, "accounts": 0, "error": ""}
		if stats != nil {
			for key, value := range stats(c.Request.Context()) {
				result[key] = value
			}
		}
		if settings.Enabled {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
			defer cancel()
			accounts, err := client.Accounts(ctx)
			if err != nil {
				result["error"] = err.Error()
			} else {
				result["reachable"], result["accounts"] = true, len(accounts)
			}
		}
		c.JSON(200, result)
	})
	router.Any("/muse/admin/*path", func(c *gin.Context) {
		path := c.Param("path")
		first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if strings.Contains(path, "..") || strings.ContainsAny(path, "\\%") {
			c.Status(404)
			return
		}
		switch first {
		// Left out on purpose: apikey, auth, repo, tunnel, cli-tools and auto-import. They would let
		// the panel change the sidecar's key or code, expose it to the internet or edit server files.
		case "accounts", "keepalive", "status", "generation-queue", "tasks", "quota", "guard", "runtime-settings", "proxies", "guided-login":
		case "update":
			if path != "/update/check" || c.Request.Method != "GET" {
				c.Status(404)
				return
			}
		default:
			c.Status(404)
			return
		}
		if !client.Enabled() {
			museError(c, 400, "muse_disabled", "Muse is disabled")
			return
		}
		target := url.URL{Path: "/admin" + path, RawQuery: c.Request.URL.RawQuery}
		forwardMuse(c, client, target.RequestURI(), c.Request.Body, c.GetHeader("Content-Type"))
	})
}
