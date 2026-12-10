package provider

import (
	"context"
	"fmt"
	"net/http"
)

// DeepL 实现 Provider，向上游 DeepL API（official 或 deepl-pro）转发请求。
type DeepL struct{}

func (DeepL) Translate(ctx context.Context, endpoint, authKey string, req *TranslateRequest) (*TranslateResult, error) {
	// 注意 endpoint 末尾可能带 "/"，这里不再用 Sprintf 拼，直接字符串连接即可。
	urlStr := endpoint + "/v2/translate"
	authHeader := "DeepL-Auth-Key " + authKey

	// 使用 form-urlencoded 格式（与 DeepL 兼容）
	resp, err := doPost(ctx, urlStr, authHeader, req.FormParams)
	if err != nil {
		return nil, fmt.Errorf("deepl request: %w", err)
	}

	body, err := readBody(resp)
	if err != nil {
		return nil, fmt.Errorf("deepl read: %w", err)
	}

	if !(resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest) {
		return &TranslateResult{
			Body:       body,
			StatusCode: resp.StatusCode,
			Headers:    resp.Header,
		}, fmt.Errorf("deepl upstream status %d", resp.StatusCode)
	}

	headers := make(http.Header)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		headers.Set("Content-Type", ct)
	} else {
		headers.Set("Content-Type", "application/json; charset=utf-8")
	}

	return &TranslateResult{
		Body:       body,
		StatusCode: resp.StatusCode,
		Headers:    headers,
	}, nil
}

func (DeepL) FetchUsage(ctx context.Context, endpoint, authKey string) (*UsageInfo, error) {
	urlStr := endpoint + "/v2/usage"
	authHeader := "DeepL-Auth-Key " + authKey

	resp, err := doGet(ctx, urlStr, authHeader)
	if err != nil {
		return nil, fmt.Errorf("deepl usage: %w", err)
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, fmt.Errorf("deepl usage read: %w", err)
	}
	bodyStr := string(body)
	if resp.StatusCode != http.StatusOK {
		// 失败响应不一定是 JSON；保留状态码供熔断处理，但不采信其中的用量。
		return &UsageInfo{Status: resp.StatusCode, Text: bodyStr, RetryAfter: resp.Header.Get("Retry-After")}, nil
	}

	info, parseErr := parseUsageResponse(body)
	if parseErr != nil {
		return &UsageInfo{Ok: true, Status: resp.StatusCode, Text: bodyStr}, parseErr
	}
	info.Ok = true
	info.Status = resp.StatusCode
	info.Text = bodyStr
	return info, nil
}
