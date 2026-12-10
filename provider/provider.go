package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxUpstreamBodyBytes 单次上游响应体的上限。超过即报错。
// 没有这个上限时 io.ReadAll 会把任意大的响应读进内存——
// 在 1.8GB 的小内存机器上，一条异常响应就足以把进程打死。
const maxUpstreamBodyBytes = 4 << 20 // 4 MiB

var errBodyTooLarge = errors.New("upstream response body too large")

// TranslateResult 上游翻译结果
type TranslateResult struct {
	Body       []byte
	StatusCode int
	Headers    http.Header
}

// UsageInfo 用量信息
type UsageInfo struct {
	CharacterCount       *int64 `json:"character_count"`
	CharacterLimit       *int64 `json:"character_limit"`
	APIKeyCharacterCount *int64 `json:"api_key_character_count,omitempty"`
	APIKeyCharacterLimit *int64 `json:"api_key_character_limit,omitempty"`
	Ok                   bool
	Status               int
	Text                 string
	RetryAfter           string `json:"-"`
}

// TranslateRequest 包含向 DeepL 兼容 API 发送的表单。
type TranslateRequest struct {
	FormParams string
}

// ErrUnsupportedProvider indicates a key that cannot be used by this version.
var ErrUnsupportedProvider = errors.New("only DeepL-compatible API providers are supported")

// IsSupported reports whether a stored provider may be used with the DeepL API.
// Empty is the historical default; unknown names must not fall through to DeepL.
func IsSupported(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || strings.EqualFold(name, "deepl")
}

// DetectSiteType 根据 endpoint 判断 DeepL 站点类型
func DetectSiteType(endpoint string) string {
	e := strings.ToLower(endpoint)
	if strings.Contains(e, "api.deepl.com") || strings.Contains(e, "api-free.deepl.com") {
		return "official"
	}
	return "deepl_pro"
}

// parseUsageResponse 解析 DeepL usage 响应
func parseUsageResponse(body []byte) (*UsageInfo, error) {
	var resp struct {
		CharacterCount       json.RawMessage `json:"character_count"`
		CharacterLimit       json.RawMessage `json:"character_limit"`
		APIKeyCharacterCount json.RawMessage `json:"api_key_character_count"`
		APIKeyCharacterLimit json.RawMessage `json:"api_key_character_limit"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	// A malformed field in one group must not prevent the other group from
	// being saved. An absent, malformed or negative count is unknown, not zero.
	characterValue := func(raw json.RawMessage) *int64 {
		var value *int64
		if err := json.Unmarshal(raw, &value); err != nil || value == nil || *value < 0 {
			return nil
		}
		return value
	}
	return &UsageInfo{
		CharacterCount:       characterValue(resp.CharacterCount),
		CharacterLimit:       characterValue(resp.CharacterLimit),
		APIKeyCharacterCount: characterValue(resp.APIKeyCharacterCount),
		APIKeyCharacterLimit: characterValue(resp.APIKeyCharacterLimit),
	}, nil
}

// ClassifyError 根据状态码和响应体分类错误类型
func ClassifyError(statusCode int, body, siteType string) string {
	// 明确的限流状态优先于响应正文的配额关键词。
	if statusCode == http.StatusTooManyRequests {
		return "temporary"
	}
	content := strings.ToLower(body)
	if statusCode == 456 || strings.Contains(content, "quota exceeded") || strings.Contains(content, "character quota") {
		if siteType == "deepl_pro" {
			return "permanent"
		}
		return "monthly"
	}
	switch statusCode {
	case 500, 502, 503, 504:
		return "temporary"
	case 401, 403:
		return "permanent"
	}
	return "none"
}

// httpClient is the shared HTTP client for all provider calls.
// Timeout prevents goroutine leaks on slow upstream responses.
//
// 注意 Proxy 必须显式设置：一旦自定义 Transport，http.DefaultTransport 的
// 默认行为（含代理、HTTP/2、各类超时）就不再继承。
var httpClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

func doPost(ctx context.Context, urlStr, authHeader, form string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return httpClient.Do(req)
}

// doGet helper
func doGet(ctx context.Context, urlStr, authHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	return httpClient.Do(req)
}

// readBody helper
//
// 用 LimitReader + bytes.Buffer 一次读成 []byte：
// 既避免 io.ReadAll 的多次扩容和 string(b) 的整段复制，
// 又给响应体加上硬上限。
func readBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()

	limit := int64(maxUpstreamBodyBytes)
	hint := int64(4 << 10)
	if resp.ContentLength > 0 && resp.ContentLength < limit {
		hint = resp.ContentLength
	}

	var buf bytes.Buffer
	buf.Grow(int(hint))
	n, err := io.Copy(&buf, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, errBodyTooLarge
	}
	return buf.Bytes(), nil
}
