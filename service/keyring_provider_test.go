package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"deepl-proxy/database"
	"deepl-proxy/models"
	"deepl-proxy/provider"
)

func TestKeyringSkipsUnsupportedStoredProviders(t *testing.T) {
	const supportedAuth = "DeepL-Auth-Key supported-secret"
	var translates, usage, unsupported atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != supportedAuth {
			unsupported.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/translate":
			translates.Add(1)
			_, _ = w.Write([]byte(`{"translations":[{"text":"hello"}]}`))
		case "/v2/usage":
			usage.Add(1)
			_, _ = w.Write([]byte(`{"character_count":10,"character_limit":100}`))
		default:
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(upstream.Close)

	ctx := t.Context()
	w, r, err := database.Init(ctx, filepath.Join(t.TempDir(), "keys.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close(); _ = r.Close() })
	kr := NewKeyring(ctx, w, r)
	kr.sampleRate = 0
	t.Cleanup(kr.Close)

	// Populate historical rows without AddKey, which should now reject them.
	insert := func(name, kind string) int64 {
		t.Helper()
		id, err := database.InsertKey(ctx, w, name, name+"-secret", upstream.URL, kind, "auto")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const unsupportedKind = " UNSUPPORTED "
	legacy := insert("legacy", unsupportedKind)
	unknown := insert("unknown", "unknown")
	deepl := insert("supported", " DEEPL ")
	if _, err := kr.AddKey(ctx, "forbidden", "not-sent", upstream.URL, unsupportedKind, "auto"); !errors.Is(err, provider.ErrUnsupportedProvider) {
		t.Fatalf("AddKey with unsupported provider = %v", err)
	}
	keys, err := kr.GetActiveKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0].ID != deepl {
		t.Fatalf("expected only the supported Key in the snapshot: count=%d, error=%v", len(keys), err)
	}

	for _, id := range []int64{legacy, unknown} {
		if _, err := kr.TestKey(ctx, id); !errors.Is(err, provider.ErrUnsupportedProvider) {
			t.Fatalf("TestKey %d = %v", id, err)
		}
		if err := kr.UpdateKeyByID(ctx, id, nil, nil, nil, nil, nil, new("active")); !errors.Is(err, provider.ErrUnsupportedProvider) {
			t.Fatalf("enabling unsupported Key %d = %v", id, err)
		}
		if err := kr.UpdateKeyByID(ctx, id, nil, new("wrong-secret"), nil, new("deepl"), nil, nil); !errors.Is(err, provider.ErrUnsupportedProvider) {
			t.Fatalf("converting unsupported Key %d = %v", id, err)
		}
	}
	legacyKey, err := database.GetKeyByID(ctx, r, legacy)
	if err != nil || legacyKey.Provider != unsupportedKind || legacyKey.AuthKey != "legacy-secret" || legacyKey.Status != "active" {
		t.Fatalf("unsupported row should be retained unchanged: %v", err)
	}
	if err := kr.UpdateKeyByID(ctx, legacy, nil, nil, nil, nil, nil, new("disabled")); err != nil {
		t.Fatalf("disabling an unsupported Key: %v", err)
	}
	if err := kr.UpdateKeyByID(ctx, deepl, nil, nil, nil, new("unknown"), nil, nil); !errors.Is(err, provider.ErrUnsupportedProvider) {
		t.Fatalf("updating a supported Key to an unknown provider: %v", err)
	}

	form := &provider.TranslateRequest{FormParams: "text=hello&target_lang=DE"}
	// Defense in depth even if a caller constructs a Selection without the snapshot.
	if _, _, _, err := kr.Translate(ctx, Selection{Keys: []models.DeeplKey{*legacyKey}}, form); !errors.Is(err, provider.ErrUnsupportedProvider) {
		t.Fatalf("direct Translate for unsupported Key = %v", err)
	}
	if result, _, _, err := kr.Translate(ctx, kr.Select(keys), form); err != nil || result.StatusCode != http.StatusOK {
		t.Fatalf("Translate for supported Key: %v", err)
	}
	if result, err := kr.TestKey(ctx, deepl); err != nil || !result.Ok {
		t.Fatalf("TestKey for supported Key = %+v, %v", result, err)
	}
	if results := kr.RefreshUsage(ctx); len(results) != 1 || results[0].KeyName != "supported" || !results[0].Ok {
		t.Fatalf("manual usage = %+v", results)
	}
	kr.RefreshAllUsage(ctx)
	if unsupported.Load() != 0 || translates.Load() != 2 || usage.Load() != 2 {
		t.Fatalf("outbound calls unsupported=%d translate=%d usage=%d", unsupported.Load(), translates.Load(), usage.Load())
	}
}

func TestKeyringSelectUsesSnapshotAndWraps(t *testing.T) {
	var kr Keyring
	keys := []models.DeeplKey{{ID: 1}, {ID: 2}, {ID: 3}}
	for i := range 10 {
		s := kr.Select(keys)
		if s.Start != i%len(keys) || &s.Keys[0] != &keys[0] {
			t.Fatalf("select #%d: start=%d, want shared snapshot and start=%d", i, s.Start, i%len(keys))
		}
	}
	kr.counter.Store(^uint64(0))
	for range 2 {
		if s := kr.Select(keys); s.Start < 0 || s.Start >= len(keys) {
			t.Fatalf("counter wrap produced out-of-range start %d", s.Start)
		}
	}
	if got := testing.AllocsPerRun(100, func() { _ = kr.Select(keys) }); got != 0 {
		t.Errorf("Select allocated %v times/op, want no allocations", got)
	}
}
