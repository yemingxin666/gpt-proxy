package openaiimages

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ReferenceImage is one input image for image edit requests.
type ReferenceImage struct {
	Data     []byte
	FileName string
}

type Options struct {
	BaseURL  string
	APIKey   string
	ProxyURL string
	Timeout  time.Duration
}

type UpstreamError struct {
	Status int
	Body   string
}

func (e *UpstreamError) Error() string {
	if e == nil {
		return ""
	}
	return "openai image upstream status=" + strconv.Itoa(e.Status) + " body=" + e.Body
}

func (e *UpstreamError) IsRateLimited() bool {
	return e != nil && e.Status == http.StatusTooManyRequests
}

func (e *UpstreamError) IsUnauthorized() bool {
	return e != nil && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

type ImageResponse struct {
	RequestID string
	URLs      []string
}

type Client struct {
	baseURL string
	apiKey  string
	hc      *http.Client
}

func New(opt Options) *Client {
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if p := strings.TrimSpace(opt.ProxyURL); p != "" {
		if pu, err := url.Parse(p); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	hc := &http.Client{Timeout: timeout, Transport: tr}
	baseURL := strings.TrimRight(strings.TrimSpace(opt.BaseURL), "/")
	baseURL = ifEmpty(baseURL, "https://api.openai.com")
	return &Client{
		baseURL: baseURL,
		apiKey:  strings.TrimSpace(opt.APIKey),
		hc:      hc,
	}
}

func (c *Client) Generate(ctx context.Context, model, prompt string, n int, size string) (*ImageResponse, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"model":           model,
		"prompt":          prompt,
		"n":               n,
		"size":            size,
		"response_format": "url",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/images/generations", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return c.doImageRequest(req)
}

func (c *Client) Edit(ctx context.Context, model, prompt string, n int, size string, refs []ReferenceImage) (*ImageResponse, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, ref := range refs {
		name := filepath.Base(strings.TrimSpace(ref.FileName))
		name = ifEmpty(name, "image.png")
		part, err := mw.CreateFormFile("image", name)
		if err != nil {
			_ = mw.Close()
			return nil, err
		}
		if _, err := part.Write(ref.Data); err != nil {
			_ = mw.Close()
			return nil, err
		}
	}
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("prompt", prompt)
	_ = mw.WriteField("n", strconv.Itoa(n))
	_ = mw.WriteField("size", size)
	_ = mw.WriteField("response_format", "url")
	if err := mw.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/images/edits", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	return c.doImageRequest(req)
}

func (c *Client) doImageRequest(req *http.Request) (*ImageResponse, error) {
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &UpstreamError{Status: resp.StatusCode, Body: truncate(string(body), 200)}
	}

	var payload struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	urls := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		if u := strings.TrimSpace(item.URL); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return nil, &UpstreamError{Status: http.StatusOK, Body: "relay returned no urls"}
	}
	reqID := ifEmpty(resp.Header.Get("X-Request-Id"), resp.Header.Get("Openai-Request-Id"))
	return &ImageResponse{RequestID: reqID, URLs: urls}, nil
}

func ifEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}
