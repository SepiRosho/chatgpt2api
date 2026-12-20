package muse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
)

type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

type Client struct {
	cfg     *config.Config
	mu      sync.RWMutex
	source  config.MuseSettings
	models  []map[string]any
	expires time.Time
}

func NewClient(cfg *config.Config) *Client { return &Client{cfg: cfg} }
func (c *Client) Enabled() bool            { return c.cfg.MuseConfig().Enabled }

var direct = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Client) Do(ctx context.Context, method, path string, body io.Reader, header http.Header) (*http.Response, error) {
	cfg := c.cfg.MuseConfig()
	if !cfg.Enabled {
		return nil, errors.New("Muse is disabled")
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(cfg.BaseURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	return direct.Do(req)
}

func (c *Client) open(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	resp, err := c.Do(ctx, method, path, body, h)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	var payload struct{ Detail json.RawMessage }
	msg := resp.Status
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload) == nil && len(payload.Detail) > 0 {
		if json.Unmarshal(payload.Detail, &msg) != nil {
			msg = string(payload.Detail)
		}
	}
	return nil, &Error{resp.StatusCode, msg}
}

func (c *Client) decode(ctx context.Context, method, path string, body io.Reader, typ string, out any) error {
	resp, err := c.open(ctx, method, path, body, typ)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}
func (c *Client) Models(ctx context.Context) ([]map[string]any, error) {
	cfg := c.cfg.MuseConfig()
	c.mu.RLock()
	hit := cfg == c.source && time.Now().Before(c.expires)
	models := c.models
	c.mu.RUnlock()
	if hit {
		return models, nil
	}
	var result struct{ Data []map[string]any }
	if err := c.decode(ctx, "GET", "/v1/models", nil, "", &result); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.models, c.source, c.expires = result.Data, cfg, time.Now().Add(time.Minute)
	c.mu.Unlock()
	return result.Data, nil
}
func (c *Client) IsMuseModel(model string) bool {
	if strings.HasPrefix(strings.ToLower(model), "muse-") {
		return true
	}
	if c == nil || model == "" {
		return false
	}
	cfg := c.cfg.MuseConfig()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if cfg.BaseURL == c.source.BaseURL && cfg.APIKey == c.source.APIKey && time.Now().Before(c.expires) {
		for _, m := range c.models {
			if m["id"] == model {
				return true
			}
		}
	}
	return false
}
func (c *Client) IsImageModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "image") && c.IsMuseModel(model)
}
func (c *Client) IsVideoModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "video") && c.IsMuseModel(model)
}

type ImageCall struct {
	Prompt, Model, Size, AspectRatio string
	Images                           [][]byte
}

func (c *Client) GenerateImage(ctx context.Context, r ImageCall) ([]byte, string, error) {
	fields := map[string]string{"prompt": r.Prompt, "model": r.Model, "response_format": "b64_json"}
	if r.Size != "" {
		fields["size"] = r.Size
	}
	if r.AspectRatio != "" {
		fields["aspect_ratio"] = r.AspectRatio
	}
	var buf bytes.Buffer
	path, typ := "/v1/images/generations", "application/json"
	if len(r.Images) == 0 {
		if err := json.NewEncoder(&buf).Encode(fields); err != nil {
			return nil, "", err
		}
	} else {
		path = "/v1/images/edits"
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := w.WriteField(k, v); err != nil {
				return nil, "", err
			}
		}
		for i, img := range r.Images {
			part, err := w.CreateFormFile("image", fmt.Sprintf("image-%d.png", i+1))
			if err != nil {
				return nil, "", err
			}
			if _, err = part.Write(img); err != nil {
				return nil, "", err
			}
		}
		if err := w.Close(); err != nil {
			return nil, "", err
		}
		typ = w.FormDataContentType()
	}
	var result struct {
		Data []struct {
			B64     string `json:"b64_json"`
			Revised string `json:"revised_prompt"`
		}
	}
	if err := c.decode(ctx, "POST", path, &buf, typ, &result); err != nil {
		return nil, "", err
	}
	if len(result.Data) == 0 || result.Data[0].B64 == "" {
		return nil, "", errors.New("Muse returned no image")
	}
	img, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
	return img, result.Data[0].Revised, err
}

func (c *Client) CreateVideo(ctx context.Context, body map[string]any) (string, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	var result struct {
		ID     string
		TaskID string `json:"task_id"`
	}
	if err = c.decode(ctx, "POST", "/v1/videos", bytes.NewReader(data), "application/json", &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		result.ID = result.TaskID
	}
	if result.ID == "" || result.ID == "." || result.ID == ".." || strings.ContainsAny(result.ID, "/\\") {
		return "", errors.New("invalid Muse video task id")
	}
	return result.ID, nil
}
func (c *Client) Video(ctx context.Context, id string) (map[string]any, error) {
	var result map[string]any
	err := c.decode(ctx, "GET", "/v1/videos/"+url.PathEscape(id), nil, "", &result)
	return result, err
}
func (c *Client) VideoContent(ctx context.Context, id string) (io.ReadCloser, string, error) {
	resp, err := c.open(ctx, "GET", "/v1/videos/"+url.PathEscape(id)+"/content", nil, "")
	if err != nil {
		return nil, "", err
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}
func (c *Client) Accounts(ctx context.Context) ([]map[string]any, error) {
	var result struct{ Accounts []map[string]any }
	err := c.decode(ctx, "GET", "/admin/accounts", nil, "", &result)
	return result.Accounts, err
}
