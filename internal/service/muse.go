package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"time"

	"github.com/basketikun/chatgpt2api/internal/muse"
)

func (s *TaskService) MuseImage(model string) *muse.Client {
	if model == "" || model == "auto" {
		model = s.config.ImageModelName
	}
	if s.ai.Muse.IsImageModel(model) {
		return s.ai.Muse
	}
	return nil
}

func (s *AIService) museImages(ctx context.Context, r ImageRequest, log *CallLog) (results []ImageResult, err error) {
	detail := map[string]any{"account_email": "muse"}
	defer func() {
		if err != nil {
			detail["error"] = err.Error()
			log.Save("failed", "failed", detail)
			return
		}
		log.Save("completed", "success", detail)
	}()
	if !s.Muse.Enabled() {
		return nil, &ImageError{Err: errors.New("Muse is disabled"), Status: 400, Code: "muse_disabled"}
	}
	if PinnedAccount(ctx) != "" || r.AccountID != nil && r.AccountID != "" {
		return nil, &ImageError{Err: errors.New("Choosing an account isn't supported for Muse models yet"), Status: 400, Code: "account_pin_unsupported"}
	}
	req := muse.ImageCall{Prompt: r.Prompt, Model: r.Model, Size: r.Size, AspectRatio: r.AspectRatio, Images: r.Images}
	urls := []string{}
	for range r.Count {
		call, cancel := context.WithTimeout(ctx, 15*time.Minute)
		data, revised, e := s.Muse.GenerateImage(call, req)
		cancel()
		if e != nil {
			failure := &ImageError{Err: e, Status: http.StatusBadGateway, Code: "muse_unavailable", AccountEmail: "muse"}
			var upstream *muse.Error
			if errors.As(e, &upstream) {
				if upstream.Status == 401 {
					failure.Code = "muse_account_invalid"
				} else {
					failure.Status, failure.Code = upstream.Status, "muse_error"
				}
			}
			return nil, failure
		}
		if data, e = asPNG(data); e != nil {
			return nil, &ImageError{Err: fmt.Errorf("Muse returned an unreadable image: %w", e), Status: http.StatusBadGateway, Code: "muse_error", AccountEmail: "muse"}
		}
		stored, e := s.images.Save(ctx, data, r.BaseURL, r.Prompt)
		if e != nil {
			return nil, &ImageError{Err: e, Status: 500, Code: "image_save_failed"}
		}
		results = append(results, ImageResult{B64: base64.StdEncoding.EncodeToString(data), URL: stored.URL, Rel: stored.Rel, Local: stored.Storage != "webdav", RevisedPrompt: defaultString(revised, r.Prompt)})
		urls = append(urls, stored.URL)
	}
	detail["urls"] = urls
	return results, nil
}

// asPNG re-encodes Muse output (WebP or JPEG) as PNG: the gallery stores every image as .png
// and serves it as image/png, so the bytes have to match. PNG input is returned unchanged.
func asPNG(data []byte) ([]byte, error) {
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return data, nil
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err = png.Encode(&out, decoded); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
