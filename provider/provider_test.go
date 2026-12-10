package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReadBodyRejectsOversizedResponse(t *testing.T) {
	size := maxUpstreamBodyBytes + 1024
	resp := &http.Response{
		Body:          io.NopCloser(bytes.NewReader(make([]byte, size))),
		ContentLength: int64(size),
	}

	body, err := readBody(resp)
	if err == nil {
		t.Fatalf("oversized body was accepted (%d bytes)", len(body))
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestReadBodyReadsSmallerResponse(t *testing.T) {
	want := []byte(`{"translations":[{"text":"你好"}]}`)
	resp := &http.Response{
		Body:          io.NopCloser(bytes.NewReader(want)),
		ContentLength: int64(len(want)),
	}

	got, err := readBody(resp)
	if err != nil {
		t.Fatalf("readBody: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// 恰好等于上限应当被接受（上限判断不能差一位）。
func TestReadBodyAcceptsExactlyMaxSize(t *testing.T) {
	want := bytes.Repeat([]byte("a"), maxUpstreamBodyBytes)
	resp := &http.Response{
		Body:          io.NopCloser(bytes.NewReader(want)),
		ContentLength: int64(len(want)),
	}

	got, err := readBody(resp)
	if err != nil {
		t.Fatalf("body of exactly max size was rejected: %v", err)
	}
	if len(got) != maxUpstreamBodyBytes {
		t.Fatalf("len = %d, want %d", len(got), maxUpstreamBodyBytes)
	}
}

// 客户端断开必须让上游请求立刻取消，而不是一直等到 15s 超时。
func TestDeepLCancelsUpstreamOnContextDone(t *testing.T) {
	released := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			<-released
		}
	}))
	defer srv.Close()
	defer close(released)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	dl := &DeepL{}
	start := time.Now()
	_, err := dl.Translate(ctx, srv.URL, "key", &TranslateRequest{
		FormParams: "text=hello&target_lang=ZH",
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("cancelled request returned no error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation took %v; context was not propagated upstream", elapsed)
	}
}

func TestIsSupported(t *testing.T) {
	for _, name := range []string{"deepl", "", "DeepL", "  DEEPL  "} {
		if !IsSupported(name) {
			t.Errorf("provider %q should be supported", name)
		}
	}
	for _, name := range []string{"unsupported", " UNSUPPORTED ", "unknown"} {
		if IsSupported(name) {
			t.Errorf("provider %q should be rejected", name)
		}
	}
}

func TestDetectSiteType(t *testing.T) {
	cases := map[string]string{
		"https://api.deepl.com":      "official",
		"https://api-free.deepl.com": "official",
		"https://example.com":        "deepl_pro",
		"":                           "deepl_pro",
	}
	for endpoint, want := range cases {
		if got := DetectSiteType(endpoint); got != want {
			t.Errorf("DetectSiteType(%q) = %q, want %q", endpoint, got, want)
		}
	}
}
