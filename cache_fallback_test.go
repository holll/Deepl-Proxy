package main

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"
	"time"

	"deepl-proxy/database"
	"deepl-proxy/models"
)

func TestCacheFallbackWithDisabledKey(t *testing.T) {
	h := newHarness(t, 1)
	id := h.addKey("dl", "deepl")
	payload := map[string]any{"text": "hello", "target_lang": "ZH"}
	status, hdr, original := h.translateJSON(payload, nil)
	assertStatus(t, status, http.StatusOK, original)
	assertCacheStatus(t, hdr, "MISS")

	status, body := h.admin(http.MethodPut, fmt.Sprintf("/admin/keys/%d", id), map[string]any{"status": "disabled"})
	assertStatus(t, status, http.StatusOK, body)

	// A normal hit would renew this near-expiry row. The fallback must not.
	key := officialV2Hello
	expiresAt := time.Now().Add(time.Hour).UnixMilli()
	if _, err := h.writeDB.ExecContext(t.Context(), `UPDATE deepl_translation_cache SET expires_at=? WHERE cache_key=?`, expiresAt, key); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/v2/translate", "/translate"} {
		status, hdr, body := h.do(http.MethodPost, path, "application/json", []byte(`{"text":"hello","target_lang":"ZH"}`),
			map[string]string{"Authorization": "Bearer " + testGatewayToken})
		assertStatus(t, status, http.StatusOK, body)
		assertCacheStatus(t, hdr, "HIT")
		if !bytes.Equal(body, original) {
			t.Fatalf("%s cached response = %s, want %s", path, body, original)
		}
	}
	if got := h.upstreamHits.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want only the seed call", got)
	}
	var gotExpiry int64
	if err := h.writeDB.QueryRowContext(t.Context(), `SELECT expires_at FROM deepl_translation_cache WHERE cache_key=?`, key).Scan(&gotExpiry); err != nil {
		t.Fatal(err)
	}
	if gotExpiry != expiresAt {
		t.Fatalf("fallback changed expiration from %d to %d", expiresAt, gotExpiry)
	}

	status, _, body = h.translateJSON(payload, map[string]string{"x-no-cache": "1"})
	assertStatus(t, status, http.StatusServiceUnavailable, body)
	status, _, body = h.translateJSON(payload, map[string]string{"Authorization": ""})
	assertStatus(t, status, http.StatusUnauthorized, body)
}

// Cache keys captured from the pre-upgrade version, not recomputed by this version.
const (
	officialV2Hello = "3494e7bc1e73d18122742273b23e662fcae33dfd7ab228e22aba00dee51c1039"
	otherV2Key      = "ae604088a2aa7e5e8b5c57644d43718454929c26d0a9af7fc66e3cf0a798a115" // DeepL v2 key for a different request.
	legacyV1Hello   = "deepl:translate:a8cc92d1d16a6fca60342211bfc2dd645bf50d3b83d95bbd4486f4c99405e6ec"
)

func TestOfficialV2CacheHitWhenKeyLookupFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		validFor time.Duration
	}{
		{"fresh", 20 * time.Hour},
		{"near expiration", time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 1)
			payload := map[string]any{"text": "hello", "target_lang": "ZH"}
			expiresAt := seedOfficialV2Cache(t, h, tc.validFor)
			// Simulate failure of the Key queries only, in this test's isolated
			// database. The keyring is still cold and its other table stays readable.
			if _, err := h.writeDB.ExecContext(t.Context(), `ALTER TABLE deepl_keys RENAME TO unavailable_keys`); err != nil {
				t.Fatal(err)
			}

			status, hdr, body := h.translateJSON(payload, nil)
			assertStatus(t, status, http.StatusOK, body)
			assertCacheStatus(t, hdr, "HIT")
			if texts := translationTexts(t, body); len(texts) != 1 || texts[0] != "database" {
				t.Fatalf("cached response = %s", body)
			}
			if got := officialV2CacheExpiry(t, h); got != expiresAt {
				t.Fatalf("cache expiry changed without a confirmed usable Key: got %d, want %d", got, expiresAt)
			}

			status, _, body = h.translateJSON(map[string]any{"text": "uncached", "target_lang": "ZH"}, nil)
			assertStatus(t, status, http.StatusServiceUnavailable, body)
			if !bytes.Contains(body, []byte(`"message":"Failed to get keys"`)) {
				t.Fatalf("unexpected MISS response: %s", body)
			}
			status, _, body = h.translateJSON(payload, map[string]string{"x-no-cache": "1"})
			assertStatus(t, status, http.StatusServiceUnavailable, body)
			if !bytes.Contains(body, []byte(`"message":"Failed to get keys"`)) {
				t.Fatalf("unexpected bypass response: %s", body)
			}
			if got := h.upstreamHits.Load(); got != 0 {
				t.Fatalf("upstream calls = %d, want 0", got)
			}
		})
	}
}

func TestFreshOfficialV2CacheHitSkipsKeyLookup(t *testing.T) {
	h := newHarness(t, 1)
	// Reloading the cold keyring will reactivate this already-recoverable Key.
	// This detects unwanted Key lookups without depending on logs or timing.
	id, err := database.InsertKey(t.Context(), h.writeDB, "dl", "test-key", h.upstream.URL, "deepl", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.DisableKeyTemporary(t.Context(), h.writeDB, id, "test", "test", 0, time.Now().Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"text": "hello", "target_lang": "ZH"}
	freshExpiry := seedOfficialV2Cache(t, h, 20*time.Hour)

	status, hdr, body := h.translateJSON(payload, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertCacheStatus(t, hdr, "HIT")
	key, err := database.GetKeyByID(t.Context(), h.writeDB, id)
	if err != nil {
		t.Fatal(err)
	}
	if key == nil || key.Status != "disabled" {
		t.Fatalf("fresh hit caused a Key lookup: %+v", key)
	}
	if got := officialV2CacheExpiry(t, h); got != freshExpiry {
		t.Fatalf("fresh hit renewed cache: got %d, want %d", got, freshExpiry)
	}

	nearExpiry := seedOfficialV2Cache(t, h, time.Hour)
	status, hdr, body = h.translateJSON(payload, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertCacheStatus(t, hdr, "HIT")
	key, err = database.GetKeyByID(t.Context(), h.writeDB, id)
	if err != nil {
		t.Fatal(err)
	}
	if key == nil || key.Status != "active" {
		t.Fatalf("near-expiry hit did not cause a Key lookup: %+v", key)
	}
	if got := officialV2CacheExpiry(t, h); got <= nearExpiry {
		t.Fatalf("near-expiry hit did not renew with a usable Key: got %d, previous %d", got, nearExpiry)
	}
	if got := h.upstreamHits.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}

func seedOfficialV2Cache(t *testing.T, h *harness, validFor time.Duration) int64 {
	t.Helper()
	now := time.Now()
	expiresAt := now.Add(validFor).UnixMilli()
	if err := database.UpsertCache(t.Context(), h.writeDB, &models.TranslateCache{
		CacheKey: officialV2Hello, Body: []byte(`{"translations":[{"text":"database"}]}`), HeadersJSON: "{}",
		CreatedAt: now.UnixMilli(), ExpiresAt: expiresAt,
	}); err != nil {
		t.Fatal(err)
	}
	return expiresAt
}

func officialV2CacheExpiry(t *testing.T, h *harness) int64 {
	t.Helper()
	var expiry int64
	if err := h.writeDB.QueryRowContext(t.Context(), `SELECT expires_at FROM deepl_translation_cache WHERE cache_key=?`, officialV2Hello).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	return expiry
}

func TestOfficialV2CacheLookup(t *testing.T) {
	payload := map[string]any{"text": "hello", "target_lang": "zh"}
	for _, tc := range []struct {
		name                string
		key                 string
		ttlDays             int
		withKey, expired    bool
		wantStatus          int
		wantCache, wantText string
		upstreamCalls       int64
	}{
		{"official with Key", officialV2Hello, 1, true, false, 200, "HIT", "database", 0},
		{"official without Key", officialV2Hello, 1, false, false, 200, "HIT", "database", 0},
		{"expired", officialV2Hello, 1, false, true, 503, "", "", 0},
		{"disabled cache", officialV2Hello, 0, false, false, 503, "", "", 0},
		{"v1 without Key", legacyV1Hello, 1, false, false, 503, "", "", 0},
		{"v1 with Key", legacyV1Hello, 1, true, false, 200, "MISS", "deepl[0/1/formality=false]", 1},
		{"other v2 request without Key", otherV2Key, 1, false, false, 503, "", "", 0},
		{"other v2 request with Key", otherV2Key, 1, true, false, 200, "MISS", "deepl[0/1/formality=false]", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.ttlDays)
			if tc.withKey {
				h.addKey("dl", "deepl")
			}
			now := time.Now()
			expires := now.Add(time.Hour)
			if tc.expired {
				expires = now.Add(-time.Minute)
			}
			const fixture = `{"translations":[{"text":"database"}]}`
			if err := database.UpsertCache(t.Context(), h.writeDB, &models.TranslateCache{
				CacheKey: tc.key, Body: []byte(fixture), HeadersJSON: "{}",
				CreatedAt: now.Add(-2 * time.Minute).UnixMilli(), ExpiresAt: expires.UnixMilli(),
			}); err != nil {
				t.Fatal(err)
			}
			status, hdr, body := h.translateJSON(payload, nil)
			assertStatus(t, status, tc.wantStatus, body)
			assertCacheStatus(t, hdr, tc.wantCache)
			if tc.wantText != "" {
				if texts := translationTexts(t, body); len(texts) != 1 || texts[0] != tc.wantText {
					t.Fatalf("translation = %q, want %q", texts, tc.wantText)
				}
			}
			if got := h.upstreamHits.Load(); got != tc.upstreamCalls {
				t.Fatalf("upstream calls = %d, want %d", got, tc.upstreamCalls)
			}
			if tc.key == officialV2Hello && tc.withKey && tc.wantCache == "HIT" {
				var renewed int64
				if err := h.writeDB.QueryRowContext(t.Context(), `SELECT expires_at FROM deepl_translation_cache WHERE cache_key=?`, tc.key).Scan(&renewed); err != nil {
					t.Fatal(err)
				}
				if renewed <= expires.UnixMilli() {
					t.Fatalf("normal hit did not renew expiry: %d <= %d", renewed, expires.UnixMilli())
				}
			}
			if tc.key != officialV2Hello {
				var expiry int64
				var original string
				if err := h.writeDB.QueryRowContext(t.Context(), `SELECT expires_at, body FROM deepl_translation_cache WHERE cache_key=?`, tc.key).Scan(&expiry, &original); err != nil {
					t.Fatal(err)
				}
				if expiry != expires.UnixMilli() || original != fixture {
					t.Fatal("non-matching cache row changed")
				}
				if rows := countCacheRows(t, h, officialV2Hello); rows != int(tc.upstreamCalls) {
					t.Fatalf("official v2 rows = %d, want %d", rows, tc.upstreamCalls)
				}
			}
		})
	}
}

func TestUnsupportedStoredKeyIsNotUsed(t *testing.T) {
	h := newHarness(t, 1)
	const unsupportedProvider = "unsupported"
	status, body := h.admin(http.MethodPost, "/admin/keys", map[string]any{
		"name": "retired", "provider": unsupportedProvider, "auth_key": "legacy-key", "endpoint": h.upstream.URL,
	})
	assertStatus(t, status, http.StatusBadRequest, body)

	id, err := database.InsertKey(t.Context(), h.writeDB, "retired", "legacy-key", h.upstream.URL, unsupportedProvider, "manual")
	if err != nil {
		t.Fatal(err)
	}
	status, body = h.admin(http.MethodGet, "/admin/keys", nil)
	assertStatus(t, status, http.StatusOK, body)
	if !bytes.Contains(body, []byte(`"site_type":"unsupported"`)) {
		t.Fatalf("missing retired Key in admin list: %s", body)
	}
	status, _, body = h.translateJSON(map[string]any{"text": "hello", "target_lang": "ZH"}, nil)
	assertStatus(t, status, http.StatusServiceUnavailable, body)
	if h.upstreamHits.Load() != 0 {
		t.Fatal("retired Key contacted upstream")
	}
	path := fmt.Sprintf("/admin/keys/%d", id)
	status, body = h.admin(http.MethodPost, path+"/test", nil)
	assertStatus(t, status, http.StatusBadRequest, body)
	status, body = h.admin(http.MethodPut, path, map[string]any{"status": "active"})
	assertStatus(t, status, http.StatusBadRequest, body)
	status, body = h.admin(http.MethodPut, path, map[string]any{"status": "disabled"})
	assertStatus(t, status, http.StatusOK, body)
	key, err := database.GetKeyByID(t.Context(), h.writeDB, id)
	if err != nil || key == nil || key.Provider != unsupportedProvider || key.AuthKey != "legacy-key" || key.Status != "disabled" {
		t.Fatalf("retired Key not preserved and disabled (err: %v)", err)
	}
	status, body = h.admin(http.MethodDelete, path, nil)
	assertStatus(t, status, http.StatusOK, body)
}
