package module5_plugin

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func getTestRedisAddr() string {
	if addr := strings.TrimSpace(os.Getenv("REDIS_ADDR")); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

func TestMatchRule(t *testing.T) {
	rules := []NormalizedRateRule{
		{
			Endpoint: "/api",
			Limits:   []NormalizedLimit{{LimitRequests: 10, TimeWindowSeconds: 1, WindowKey: "w1s"}},
		},
		{
			Endpoint: "/api/users",
			Limits:   []NormalizedLimit{{LimitRequests: 5, TimeWindowSeconds: 1, WindowKey: "w1s"}},
		},
		{
			Endpoint: "/static",
			Limits:   []NormalizedLimit{{LimitRequests: 100, TimeWindowSeconds: 1, WindowKey: "w1s"}},
		},
	}

	tests := []struct {
		name     string
		path     string
		wantRule string
		wantOK   bool
	}{
		{name: "TC1 exact API path", path: "/api", wantRule: "/api", wantOK: true},
		{name: "TC2 nested API products path", path: "/api/products", wantRule: "/api", wantOK: true},
		{name: "TC4 longest prefix /api/users", path: "/api/users", wantRule: "/api/users", wantOK: true},
		{name: "TC4 longest prefix /api/users/42", path: "/api/users/42", wantRule: "/api/users", wantOK: true},
		{name: "exact static path", path: "/static", wantRule: "/static", wantOK: true},
		{name: "nested static path", path: "/static/image.png", wantRule: "/static", wantOK: true},
		{name: "unmatched path", path: "/other", wantOK: false},
		{name: "TC3 similar prefix /apix not matched", path: "/apix", wantOK: false},
		{name: "TC3 similar prefix /api_v2 not matched", path: "/api_v2", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := matchRule(tt.path, rules)
			if ok != tt.wantOK {
				t.Fatalf("matchRule(%q) matched = %v, want %v", tt.path, ok, tt.wantOK)
			}
			if ok && got.Endpoint != tt.wantRule {
				t.Errorf("matchRule(%q) endpoint = %q, want %q", tt.path, got.Endpoint, tt.wantRule)
			}
		})
	}
}

func TestParseAndValidateRules(t *testing.T) {
	t.Run("multi-tier periods and general window", func(t *testing.T) {
		resp := RulesResponse{
			RateLimits: []RateRule{
				{
					Endpoint: "/api",
					Limits: []RateLimitTier{
						{LimitRequests: 10, Period: "second"},
						{LimitRequests: 50, Period: "/minute"},
						{LimitRequests: 500, Period: "giờ"},
						{LimitRequests: 5000, Period: "/ngày"},
						{LimitRequests: 20000, Period: "week"},
						{LimitRequests: 3, TimeWindowSeconds: 15},
					},
				},
				{
					// Legacy single-tier backward compatibility
					Endpoint:          "/legacy",
					LimitRequests:     20,
					TimeWindowSeconds: 5,
				},
			},
			// TC18: dual schema (quota_limits + legacy quotas)
			QuotaLimits: []QuotaLimitRule{
				{UserID: "vip_user", LimitBytes: 1073741824, ResetPeriod: "monthly"},
			},
			Quotas: []QuotaRule{
				{UserID: "legacy_user", MaxBandwidthMB: 50, ResetPeriod: "daily"},
			},
		}

		rules, quotas, err := parseAndValidateRules(resp)
		if err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
		if len(rules) != 2 {
			t.Fatalf("got %d rules, want 2", len(rules))
		}
		if len(rules[0].Limits) != 6 {
			t.Fatalf("got %d limits on /api, want 6", len(rules[0].Limits))
		}

		wantWindows := []float64{1, 60, 3600, 86400, 604800, 15}
		for i, want := range wantWindows {
			if rules[0].Limits[i].TimeWindowSeconds != want {
				t.Errorf("tier[%d] window = %v, want %v", i, rules[0].Limits[i].TimeWindowSeconds, want)
			}
		}

		if quotas["vip_user"].MaxBytes != 1073741824 || quotas["vip_user"].TTLSeconds != 2592000 {
			t.Errorf("unexpected vip_user quota: %+v", quotas["vip_user"])
		}
		if quotas["legacy_user"].MaxBytes != 50*1024*1024 || quotas["legacy_user"].TTLSeconds != 86400 {
			t.Errorf("unexpected legacy_user quota: %+v", quotas["legacy_user"])
		}
	})

	t.Run("TC19 duplicate user_id across quota_limits and quotas rejected", func(t *testing.T) {
		resp := RulesResponse{
			QuotaLimits: []QuotaLimitRule{{UserID: "dup_user", LimitBytes: 1024}},
			Quotas:      []QuotaRule{{UserID: "dup_user", MaxBandwidthMB: 10}},
		}
		if _, _, err := parseAndValidateRules(resp); err == nil {
			t.Fatal("expected error for duplicate user_id across quota_limits and quotas, got nil")
		}
	})

	t.Run("TC20 zero quota and int64 overflow rejected", func(t *testing.T) {
		cases := []RulesResponse{
			{QuotaLimits: []QuotaLimitRule{{UserID: "u1", LimitBytes: 0}}},
			{QuotaLimits: []QuotaLimitRule{{UserID: "u2", LimitBytes: -100}}},
			{Quotas: []QuotaRule{{UserID: "u3", MaxBandwidthMB: 0}}},
			{Quotas: []QuotaRule{{UserID: "u4", MaxBandwidthMB: math.MaxInt64}}},
			{Quotas: []QuotaRule{{UserID: "u5", MaxBandwidthMB: maxBandwidthMBInt64 + 1}}},
		}
		for i, c := range cases {
			if _, _, err := parseAndValidateRules(c); err == nil {
				t.Errorf("case %d: expected validation error, got nil", i)
			}
		}
	})

	t.Run("invalid rate limit configurations rejected", func(t *testing.T) {
		cases := []RulesResponse{
			{RateLimits: []RateRule{{Endpoint: "no-slash", LimitRequests: 10, TimeWindowSeconds: 1}}},
			{RateLimits: []RateRule{{Endpoint: "/api", LimitRequests: 0, TimeWindowSeconds: 1}}},
			{RateLimits: []RateRule{{Endpoint: "/api", LimitRequests: 10, Period: "unknown_unit"}}},
			{RateLimits: []RateRule{{Endpoint: "/api", Limits: []RateLimitTier{
				{LimitRequests: 10, Period: "second"},
				{LimitRequests: 20, TimeWindowSeconds: 1}, // duplicate 1s window
			}}}},
			{RateLimits: []RateRule{
				{Endpoint: "/api", LimitRequests: 10, TimeWindowSeconds: 1},
				{Endpoint: "/api", LimitRequests: 20, TimeWindowSeconds: 60}, // duplicate endpoint
			}},
		}
		for i, c := range cases {
			if _, _, err := parseAndValidateRules(c); err == nil {
				t.Errorf("invalid rate limit case %d: expected error, got nil", i)
			}
		}
	})
}

func TestRulesPollerHotReloadAndRecovery(t *testing.T) {
	var mu sync.Mutex
	currentBody := `{
		"rate_limits": [{"endpoint": "/api", "limits": [{"limit_requests": 10, "period": "second"}]}],
		"quota_limits": [{"user_id": "u1", "limit_bytes": 1000}]
	}`
	currentStatus := http.StatusOK

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := currentBody
		status := currentStatus
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &Config{
		RedisAddr: "127.0.0.1:1", // not used for rule polling verification
		RulesURL:  srv.URL,
	}
	rl, err := newWithPollInterval(ctx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), cfg, "poller-test", 40*time.Millisecond)
	if err != nil {
		t.Fatalf("TC14 initial loadRules failed: %v", err)
	}

	// TC14: verify initial rule /api
	rules, quotas := rl.getSnapshot()
	if len(rules) != 1 || rules[0].Endpoint != "/api" || quotas["u1"].MaxBytes != 1000 {
		t.Fatalf("TC14 unexpected initial snapshot: rules=%+v quotas=%+v", rules, quotas)
	}

	// TC15: hot-reload to /v2
	mu.Lock()
	currentBody = `{
		"rate_limits": [{"endpoint": "/v2", "limits": [{"limit_requests": 5, "period": "second"}, {"limit_requests": 20, "period": "minute"}]}],
		"quota_limits": [{"user_id": "u1", "limit_bytes": 2000}]
	}`
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, q := rl.getSnapshot()
		if len(r) == 1 && r[0].Endpoint == "/v2" && len(r[0].Limits) == 2 && q["u1"].MaxBytes == 2000 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rules, quotas = rl.getSnapshot()
	if len(rules) != 1 || rules[0].Endpoint != "/v2" || quotas["u1"].MaxBytes != 2000 {
		t.Fatalf("TC15 hot-reload failed: rules=%+v quotas=%+v", rules, quotas)
	}

	// TC16: invalid config must be rejected and previous /v2 config kept
	mu.Lock()
	currentBody = `{"rate_limits": [{"endpoint": "/bad", "limit_requests": -1}], "quota_limits": [{"user_id": "u1", "limit_bytes": 0}]}`
	mu.Unlock()
	time.Sleep(150 * time.Millisecond)

	rules, quotas = rl.getSnapshot()
	if len(rules) != 1 || rules[0].Endpoint != "/v2" || quotas["u1"].MaxBytes != 2000 {
		t.Fatalf("TC16 invalid config overwrote valid snapshot: rules=%+v quotas=%+v", rules, quotas)
	}

	// TC17: recovery with valid /v3 (3 req/s, quota 75 bytes)
	mu.Lock()
	currentBody = `{
		"rate_limits": [{"endpoint": "/v3", "limits": [{"limit_requests": 3, "period": "second"}]}],
		"quota_limits": [{"user_id": "u1", "limit_bytes": 75}]
	}`
	mu.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, q := rl.getSnapshot()
		if len(r) == 1 && r[0].Endpoint == "/v3" && q["u1"].MaxBytes == 75 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rules, quotas = rl.getSnapshot()
	if len(rules) != 1 || rules[0].Endpoint != "/v3" || rules[0].Limits[0].LimitRequests != 3 || quotas["u1"].MaxBytes != 75 {
		t.Fatalf("TC17 recovery failed: rules=%+v quotas=%+v", rules, quotas)
	}
}

func TestRedisUnavailableReturns503(t *testing.T) {
	// Allocate and immediately close a local port so Redis connection deterministically fails.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate closed port: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"rate_limits": [{"endpoint": "/api", "limits": [{"limit_requests": 10, "period": "second"}]}],
			"quota_limits": [{"user_id": "user503", "limit_bytes": 1000}]
		}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backendCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalled = true
		w.WriteHeader(http.StatusOK)
	})

	rl, err := newWithPollInterval(ctx, next, &Config{RedisAddr: closedAddr, RulesURL: srv.URL}, "redis-down", 0)
	if err != nil {
		t.Fatalf("unexpected error initializing middleware: %v", err)
	}

	// Quota check when Redis is down -> 503
	req1 := httptest.NewRequest(http.MethodGet, "http://test.local/other", nil)
	req1.Header.Set("X-User-ID", "user503")
	rec1 := httptest.NewRecorder()
	rl.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("TC13 quota Redis error: got status %d, want 503", rec1.Code)
	}

	// Rate limit check when Redis is down -> 503
	req2 := httptest.NewRequest(http.MethodGet, "http://test.local/api", nil)
	rec2 := httptest.NewRecorder()
	rl.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("TC13 rate limit Redis error: got status %d, want 503", rec2.Code)
	}

	if backendCalled {
		t.Fatal("backend should not have been called when Redis is unavailable")
	}
}

func TestTokenBucketWithRedis(t *testing.T) {
	addr := getTestRedisAddr()
	if err := redisPing(addr); err != nil {
		t.Skipf("Redis không truy cập được tại %s: %v", addr, err)
	}

	key := "test:module5:token-bucket"
	_, _ = redisCommand(addr, "DEL", key)
	t.Cleanup(func() { _, _ = redisCommand(addr, "DEL", key) })

	allowed1, _, err := checkTokenBucket(addr, key, 2, 1)
	if err != nil {
		t.Fatalf("first request returned error: %v", err)
	}
	allowed2, _, err := checkTokenBucket(addr, key, 2, 1)
	if err != nil {
		t.Fatalf("second request returned error: %v", err)
	}
	allowed3, retryAfter, err := checkTokenBucket(addr, key, 2, 1)
	if err != nil {
		t.Fatalf("third request returned error: %v", err)
	}

	if !allowed1 || !allowed2 {
		t.Fatal("first two requests should be allowed by a full bucket")
	}
	if allowed3 {
		t.Fatal("third request should be rejected after the bucket is exhausted")
	}
	if retryAfter <= 0 {
		t.Fatalf("retryAfter should be positive, got %v", retryAfter)
	}

	time.Sleep(1100 * time.Millisecond)

	allowed4, _, err := checkTokenBucket(addr, key, 2, 1)
	if err != nil {
		t.Fatalf("request after refill returned error: %v", err)
	}
	if !allowed4 {
		t.Fatal("request should be allowed after a token refills")
	}
}

func TestMultiTierRateLimitANDWithRedis(t *testing.T) {
	addr := getTestRedisAddr()
	if err := redisPing(addr); err != nil {
		t.Skipf("Redis không truy cập được tại %s: %v", addr, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"rate_limits": [
				{
					"endpoint": "/api",
					"limits": [
						{"limit_requests": 2, "period": "second"},
						{"limit_requests": 3, "period": "minute"}
					]
				},
				{
					"endpoint": "/static",
					"limits": [
						{"limit_requests": 10, "time_window_seconds": 1}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	rl, err := newWithPollInterval(ctx, next, &Config{RedisAddr: addr, RulesURL: srv.URL}, "multi-tier", 0)
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}

	uid := fmt.Sprintf("and_user_%d", time.Now().UnixNano())
	uidOther := fmt.Sprintf("and_user_b_%d", time.Now().UnixNano())
	keysToClean := []string{
		rateLimitRedisKey("/api", "w1s", "user:"+uid),
		rateLimitRedisKey("/api", "w60s", "user:"+uid),
		rateLimitRedisKey("/static", "w1s", "user:"+uid),
		rateLimitRedisKey("/api", "w1s", "user:"+uidOther),
		rateLimitRedisKey("/api", "w60s", "user:"+uidOther),
	}
	for _, k := range keysToClean {
		_, _ = redisCommand(addr, "DEL", k)
	}
	t.Cleanup(func() {
		for _, k := range keysToClean {
			_, _ = redisCommand(addr, "DEL", k)
		}
	})

	doReq := func(path, user string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://test.local"+path, nil)
		req.Header.Set("X-User-ID", user)
		rec := httptest.NewRecorder()
		rl.ServeHTTP(rec, req)
		return rec
	}

	// Burst 3 requests to /api (limits: 2/s AND 3/min)
	// First 2 pass; 3rd rejected by 2/s tier.
	if code := doReq("/api", uid).Code; code != http.StatusOK {
		t.Fatalf("req 1: got %d, want 200", code)
	}
	if code := doReq("/api", uid).Code; code != http.StatusOK {
		t.Fatalf("req 2: got %d, want 200", code)
	}
	if code := doReq("/api", uid).Code; code != http.StatusTooManyRequests {
		t.Fatalf("req 3 (exceeds 2/s): got %d, want 429", code)
	}

	// Wait 1.1s so the 2/s tier refills fully, while the 3/min tier has 1 token remaining.
	time.Sleep(1100 * time.Millisecond)

	// 4th request passes BOTH tiers (2/s now has 1 token left; 3/min now has ~0.05 token left).
	if code := doReq("/api", uid).Code; code != http.StatusOK {
		t.Fatalf("req 4 (3rd allowed within minute): got %d, want 200", code)
	}

	// Capture 1s bucket token count before 5th request (which must be rejected by 3/min tier).
	secKey := rateLimitRedisKey("/api", "w1s", "user:"+uid)
	tokensBeforeVal, err := redisCommand(addr, "HGET", secKey, "tokens")
	if err != nil {
		t.Fatalf("HGET tokens before failed: %v", err)
	}
	tokensBefore, err := asFloat(tokensBeforeVal)
	if err != nil {
		t.Fatalf("parse tokens before failed: %v", err)
	}

	// 5th request MUST be rejected by 3/min tier (AND condition), even though 2/s still has ~1 token!
	rec5 := doReq("/api", uid)
	if rec5.Code != http.StatusTooManyRequests {
		t.Fatalf("req 5 (exceeds 3/min AND tier): got %d, want 429", rec5.Code)
	}
	if rec5.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429")
	}

	// Verify atomic rollback: 1s tier did NOT lose tokens when 3/min rejected req 5.
	tokensAfterVal, err := redisCommand(addr, "HGET", secKey, "tokens")
	if err != nil {
		t.Fatalf("HGET tokens after failed: %v", err)
	}
	tokensAfter, err := asFloat(tokensAfterVal)
	if err != nil {
		t.Fatalf("parse tokens after failed: %v", err)
	}
	if math.Abs(tokensAfter-tokensBefore) > 1e-6 {
		t.Fatalf("atomic rollback violated: 1s bucket tokens changed from %v to %v on rejected request", tokensBefore, tokensAfter)
	}

	// TC6: Another user is isolated and still allowed on /api.
	if code := doReq("/api", uidOther).Code; code != http.StatusOK {
		t.Fatalf("TC6 user isolation: user B got %d, want 200", code)
	}

	// TC7: Same user on /static is isolated from /api.
	if code := doReq("/static", uid).Code; code != http.StatusOK {
		t.Fatalf("TC7 endpoint isolation: /static got %d, want 200", code)
	}
}

func TestQuotaEndToEndWithRedis(t *testing.T) {
	addr := getTestRedisAddr()
	if err := redisPing(addr); err != nil {
		t.Skipf("Redis không truy cập được tại %s: %v", addr, err)
	}

	const fiftyMiB = 50 * 1024 * 1024 // 52,428,800
	const oneGiB = 1024 * 1024 * 1024 // 1,073,741,824

	uidNormal := fmt.Sprintf("normal_%d", time.Now().UnixNano())
	uidVIP := fmt.Sprintf("vip_%d", time.Now().UnixNano())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fmt.Sprintf(`{
			"rate_limits": [],
			"quota_limits": [
				{"user_id": %q, "limit_bytes": %d, "reset_period": "daily"},
				{"user_id": %q, "limit_bytes": %d, "reset_period": "monthly"}
			]
		}`, uidNormal, fiftyMiB, uidVIP, oneGiB)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	respPayload := bytes.Repeat([]byte("R"), 525)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respPayload)
	})

	rl, err := newWithPollInterval(ctx, next, &Config{RedisAddr: addr, RulesURL: srv.URL}, "quota-e2e", 0)
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}

	keyNormal := quotaRedisKey(uidNormal)
	keyVIP := quotaRedisKey(uidVIP)
	_, _ = redisCommand(addr, "DEL", keyNormal)
	_, _ = redisCommand(addr, "DEL", keyVIP)
	t.Cleanup(func() {
		_, _ = redisCommand(addr, "DEL", keyNormal)
		_, _ = redisCommand(addr, "DEL", keyVIP)
	})

	// TC8 & TC12: 41-byte POST + 525-byte response = 566 bytes, TTL ~ 86400s on module5:quota:user:<uid>
	req8 := httptest.NewRequest(http.MethodPost, "http://test.local/upload", bytes.NewReader(bytes.Repeat([]byte("U"), 41)))
	req8.Header.Set("X-User-ID", uidNormal)
	rec8 := httptest.NewRecorder()
	rl.ServeHTTP(rec8, req8)
	if rec8.Code != http.StatusOK {
		t.Fatalf("TC8: got status %d, want 200", rec8.Code)
	}

	val8, err := redisCommand(addr, "GET", keyNormal)
	if err != nil {
		t.Fatalf("TC8 GET failed: %v", err)
	}
	used8, _ := asFloat(val8)
	if int64(used8) != 566 {
		t.Fatalf("TC8: Redis quota = %v, want 566 (41 upload + 525 download)", used8)
	}

	ttlVal, err := redisCommand(addr, "TTL", keyNormal)
	if err != nil {
		t.Fatalf("TC12 TTL failed: %v", err)
	}
	ttlSec, _ := asFloat(ttlVal)
	if ttlSec <= 86300 || ttlSec > 86400 {
		t.Fatalf("TC12: TTL = %v, want in (86300, 86400]", ttlSec)
	}

	// TC9: Pre-set 52,428,700 bytes, send 101 bytes -> 429 and Redis remains 52,428,700
	_, err = redisCommand(addr, "SET", keyNormal, "52428700", "EX", "86400")
	if err != nil {
		t.Fatalf("TC9 SET failed: %v", err)
	}
	req9 := httptest.NewRequest(http.MethodPost, "http://test.local/upload", bytes.NewReader(bytes.Repeat([]byte("A"), 101)))
	req9.Header.Set("X-User-ID", uidNormal)
	rec9 := httptest.NewRecorder()
	rl.ServeHTTP(rec9, req9)
	if rec9.Code != http.StatusTooManyRequests {
		t.Fatalf("TC9: got status %d, want 429", rec9.Code)
	}
	val9, _ := redisCommand(addr, "GET", keyNormal)
	used9, _ := asFloat(val9)
	if int64(used9) != 52428700 {
		t.Fatalf("TC9: Redis quota changed to %v, want unchanged 52428700", used9)
	}

	// TC10: 51 MiB payload on 50 MiB quota -> rejected immediately with 429
	_, _ = redisCommand(addr, "DEL", keyNormal)
	req10 := httptest.NewRequest(http.MethodPost, "http://test.local/upload", nil)
	req10.ContentLength = 51 * 1024 * 1024
	req10.Header.Set("X-User-ID", uidNormal)
	rec10 := httptest.NewRecorder()
	rl.ServeHTTP(rec10, req10)
	if rec10.Code != http.StatusTooManyRequests {
		t.Fatalf("TC10 (51 MiB > 50 MiB): got status %d, want 429", rec10.Code)
	}

	// TC11: VIP 1 GiB quota with 100 MiB upload -> allowed and recorded
	const hundredMiB = 100 * 1024 * 1024
	req11 := httptest.NewRequest(http.MethodPost, "http://test.local/upload", nil)
	req11.ContentLength = hundredMiB
	req11.Header.Set("X-User-ID", uidVIP)
	rec11 := httptest.NewRecorder()
	rl.ServeHTTP(rec11, req11)
	if rec11.Code != http.StatusOK {
		t.Fatalf("TC11 (VIP 100 MiB < 1 GiB): got status %d, want 200", rec11.Code)
	}
	val11, _ := redisCommand(addr, "GET", keyVIP)
	used11, _ := asFloat(val11)
	if int64(used11) != hundredMiB+525 {
		t.Fatalf("TC11: VIP Redis quota = %v, want %d", used11, hundredMiB+525)
	}
}
