package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
	"zohoclient/entity"
)

// SiteNotify calls the shop's api/notify endpoint, which changes an order's status and sends the
// customer letter 2–5 in one request (com-opencart PR #107).
type SiteNotify struct {
	url    string
	key    string
	client *http.Client
}

// NewSiteNotify returns a client for the endpoint at url, authenticated with the API key.
func NewSiteNotify(url, key string, timeout time.Duration) (*SiteNotify, error) {
	if url == "" {
		return nil, fmt.Errorf("notify url is empty")
	}
	if key == "" {
		return nil, fmt.Errorf("notify api key is empty")
	}
	return &SiteNotify{url: url, key: key, client: &http.Client{Timeout: timeout}}, nil
}

// Notify posts one prepared body. An error means no HTTP answer arrived at all; any answer,
// including 4xx/5xx, comes back as a response for the caller to classify.
func (s *SiteNotify) Notify(body []byte) (*entity.NotifyResponse, error) {
	req, err := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.key)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	out := &entity.NotifyResponse{}
	if len(raw) > 0 {
		if jsonErr := json.Unmarshal(raw, out); jsonErr != nil {
			out = &entity.NotifyResponse{Error: "non-JSON response: " + snippet(raw)}
		}
	}
	out.HTTPCode = resp.StatusCode
	return out, nil
}

func snippet(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "…"
	}
	return string(b)
}
