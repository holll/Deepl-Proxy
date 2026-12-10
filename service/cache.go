package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"deepl-proxy/config"
	"deepl-proxy/database"
	"deepl-proxy/models"
)

type CacheService struct {
	writeDB *sql.DB
	readDB  *sql.DB
	cfg     *config.Config

	// ttl / cacheControl 在构造时算好：配置加载后不再变化，
	// 避免每个请求都做一次 Sprintf。
	ttl          time.Duration
	cacheControl string
}

func NewCacheService(writeDB, readDB *sql.DB, cfg *config.Config) *CacheService {
	cs := &CacheService{
		writeDB: writeDB,
		readDB:  readDB,
		cfg:     cfg,
		ttl:     cfg.Cache.TTLDuration(),
	}
	if cs.ttl > 0 {
		cs.cacheControl = "public, max-age=" + strconv.Itoa(int(cs.ttl.Seconds()))
	} else {
		cs.cacheControl = "no-cache"
	}
	return cs
}

type CachedHit struct {
	Body    []byte
	Headers http.Header
}

//
// ========================
// TTL
// ========================
//

func (cs *CacheService) TTL() time.Duration { return cs.ttl }

// CacheControlHeader 返回构造时预计算好的 Cache-Control 值，
// 不再每个响应都 Sprintf 一次。
func (cs *CacheService) CacheControlHeader() string { return cs.cacheControl }

//
// ========================
// Cache Key
// ========================
//

// cacheKeyVersion 变更编码规则时必须递增：旧键自然失效，不会与新键混淆，
// 旧行由后台清理任务按期回收，无需手工清表。
const cacheKeyVersion = "v2"

// appendField 以 "N:value" 的长度前缀写入一个字段。
// 字段序固定 + 每个字段都带长度前缀，因此不存在分隔符逃逸问题，
// ("ab","c") 与 ("a","bc") 这类拼接歧义在结构上不可能发生。
func appendField(b []byte, s string) []byte {
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, ':')
	return append(b, s...)
}

// appendList 编码字符串集合：丢弃空白项 → 排序 → 去重。
// 这三个列表在 DeepL 语义上都是集合，[a,b] 与 [b,a] 输出相同，
// 不归一就只会制造无谓的 miss。
func appendList(b []byte, xs []string) []byte {
	cp := make([]string, 0, len(xs))
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			cp = append(cp, x)
		}
	}
	sort.Strings(cp)
	cp = slices.Compact(cp)
	b = strconv.AppendInt(b, int64(len(cp)), 10)
	b = append(b, ':')
	for _, x := range cp {
		b = appendField(b, x)
	}
	return b
}

// BuildCacheKey 生成官方 DeepL 的 v2 缓存键（64 位十六进制 SHA-256）。
// 保留原有 provider 字段及其 "deepl" 值，确保已有官方 v2 行逐字节兼容。
// 文本不做归一，数组顺序有意义；字段布局不得随意更改。
func BuildCacheKey(identity *models.CacheIdentity) string {
	buf := make([]byte, 0, 128+len(identity.Context))

	buf = appendField(buf, cacheKeyVersion)
	buf = appendField(buf, "deepl")
	buf = appendField(buf, upperTrim(identity.TargetLang))
	buf = appendField(buf, upperTrim(identity.SourceLang))

	buf = strconv.AppendInt(buf, int64(len(identity.Text)), 10)
	buf = append(buf, ':')
	for _, t := range identity.Text {
		buf = appendField(buf, t)
	}

	buf = appendField(buf, strings.TrimSpace(identity.Formality))
	buf = appendField(buf, strings.TrimSpace(identity.GlossaryID))
	buf = appendField(buf, identity.Context)
	buf = appendField(buf, strings.TrimSpace(identity.ModelType))
	buf = appendField(buf, strings.TrimSpace(identity.SplitSentences))
	buf = appendField(buf, strings.TrimSpace(identity.PreserveFormatting))
	buf = appendField(buf, strings.TrimSpace(identity.TagHandling))
	buf = appendField(buf, strings.TrimSpace(identity.OutlineDetection))
	buf = appendField(buf, strings.TrimSpace(identity.CustomInstructions))
	buf = appendField(buf, strings.TrimSpace(identity.TagHandlingVersion))
	buf = appendField(buf, strings.TrimSpace(identity.ShowBilledCharacters))
	buf = appendList(buf, identity.NonSplittingTags)
	buf = appendList(buf, identity.SplittingTags)
	buf = appendList(buf, identity.IgnoreTags)

	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

func upperTrim(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

//
// ========================
// GET
// ========================
//

// Get 先查官方 v2 缓存。只有进入续期窗口才调用 canRenew，且检查与续期
// 共用缓存查询的超时预算。无法确认可续期时，仍返回已读出的译文。
func (cs *CacheService) Get(ctx context.Context, cacheKey string, canRenew func(context.Context) bool) (*CachedHit, error) {
	if cs.ttl <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, database.CacheTimeout)
	defer cancel()
	now := time.Now().UnixMilli()
	row, err := database.GetCacheByKey(ctx, cs.readDB, cacheKey, now)
	if err != nil || row == nil {
		return nil, err
	}
	ttlMs := cs.ttl.Milliseconds()
	if row.ExpiresAt-now < ttlMs/2 && canRenew != nil && ctx.Err() == nil && canRenew(ctx) {
		// CAS 防止并发命中反复续期。
		if _, err := database.CompareAndRenewCache(ctx, cs.writeDB, cacheKey, row.ExpiresAt, now+ttlMs); err != nil {
			log.Printf("[cache] renew failed: %v", err)
		}
	}
	return &CachedHit{Body: row.Body, Headers: decodeCachedHeaders(row.HeadersJSON)}, nil
}

func decodeCachedHeaders(raw string) http.Header {
	headers := make(http.Header)
	if raw == "" {
		return headers
	}
	var parsed map[string][]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return headers
	}
	// Add 会顺手做 MIME 规范化，旧行里大小写不一的键也能正确取出。
	for k, vs := range parsed {
		for _, v := range vs {
			headers.Add(k, v)
		}
	}
	return headers
}

//
// ========================
// PUT
// ========================
//

func (cs *CacheService) Put(ctx context.Context, cacheKey string, body []byte, upstreamHeaders http.Header) {
	if cs.ttl <= 0 {
		return
	}

	now := time.Now().UnixMilli()

	clean := sanitizeCacheHeaders(upstreamHeaders)
	clean.Set("Content-Type", "application/json; charset=utf-8")
	clean.Set("Cache-Control", cs.cacheControl)

	// http.Header 本身就是 map[string][]string，可直接序列化，
	// 不必再复制一份 map。
	headersJSON, _ := json.Marshal(clean)

	err := database.UpsertCache(ctx, cs.writeDB, &models.TranslateCache{
		CacheKey:    cacheKey,
		Body:        body,
		HeadersJSON: string(headersJSON),
		CreatedAt:   now,
		ExpiresAt:   now + cs.ttl.Milliseconds(),
	})
	if err != nil {
		log.Printf("[cache] put failed: %v", err)
	}
}

//
// ========================
// Cleanup
// ========================
//

func (cs *CacheService) CleanExpired(ctx context.Context) {
	if err := database.CleanExpiredCache(
		ctx,
		cs.writeDB,
		cs.cfg.Cache.CleanupBatchSize,
		cs.cfg.Cache.CleanupMaxRounds,
	); err != nil {
		log.Printf("[cache] cleanup failed: %v", err)
	}
}

//
// ========================
// Helpers
// ========================
//

func IsNoCacheRequest(r *http.Request) bool {
	v := strings.TrimSpace(r.Header.Get("x-no-cache"))
	return v == "1" || strings.EqualFold(v, "true")
}

// cacheHeaderBlocklist 是绝不写入缓存、也绝不在命中时回放的响应头。
// 它们都携带"这条响应由谁产生"的信息，缓存命中时已经不成立，
// 回放会给客户端一个与实际路由无关的假象。
var cacheHeaderBlocklist = map[string]bool{
	"x-upstream-key-name": true,
	"x-key-site-type":     true,
	"set-cookie":          true,
	"authorization":       true,
}

func sanitizeCacheHeaders(h http.Header) http.Header {
	clean := make(http.Header, len(h))
	for k, vs := range h {
		if cacheHeaderBlocklist[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			clean.Add(k, v)
		}
	}
	return clean
}
