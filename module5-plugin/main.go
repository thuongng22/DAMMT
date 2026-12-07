package module5_plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRedisAddr           = "m5_quota_redis:6379"
	defaultRulesURL            = "http://m5_mock_module3/rules.json"
	defaultPollIntervalSeconds = 5
	defaultQuotaTTLSeconds     = 86400
	bytesPerMiB                = int64(1024 * 1024)
	maxBandwidthMBInt64        = math.MaxInt64 / bytesPerMiB
)

type Config struct {
	MaxReq              int    `json:"maxreq,omitempty"`
	RedisAddr           string `json:"redisaddr,omitempty"`
	RulesURL            string `json:"rulesurl,omitempty"`
	PollIntervalSeconds int    `json:"pollintervalseconds,omitempty"`
}

// RateLimitTier defines a single rate limit window (either via named period/window
// such as "second", "minute", "hour", "day", "week", "10s", "5m" or general
// n requests / x seconds via limit_requests + time_window_seconds).
type RateLimitTier struct {
	LimitRequests     int     `json:"limit_requests"`
	TimeWindowSeconds float64 `json:"time_window_seconds,omitempty"`
	Period            string  `json:"period,omitempty"`
	Window            string  `json:"window,omitempty"`
}

// RateRule maps an endpoint prefix to one or more rate limit tiers applied
// simultaneously (AND condition). Backward-compatible with legacy single-tier
// fields directly on RateRule.
type RateRule struct {
	Endpoint          string          `json:"endpoint"`
	Limits            []RateLimitTier `json:"limits,omitempty"`
	LimitRequests     int             `json:"limit_requests,omitempty"`
	TimeWindowSeconds float64         `json:"time_window_seconds,omitempty"`
	Period            string          `json:"period,omitempty"`
	Window            string          `json:"window,omitempty"`
}

// QuotaLimitRule represents the new quota schema using exact byte limits.
type QuotaLimitRule struct {
	UserID      string `json:"user_id"`
	LimitBytes  int64  `json:"limit_bytes"`
	ResetPeriod string `json:"reset_period,omitempty"`
	TTLSeconds  int    `json:"ttl_seconds,omitempty"`
}

// QuotaRule represents the legacy quota schema using megabytes (MiB).
type QuotaRule struct {
	UserID         string `json:"user_id"`
	MaxBandwidthMB int64  `json:"max_bandwidth_mb"`
	ResetPeriod    string `json:"reset_period,omitempty"`
	TTLSeconds     int    `json:"ttl_seconds,omitempty"`
}

type RulesResponse struct {
	RateLimits  []RateRule       `json:"rate_limits"`
	QuotaLimits []QuotaLimitRule `json:"quota_limits,omitempty"`
	Quotas      []QuotaRule      `json:"quotas,omitempty"`
}

// NormalizedLimit is a validated rate limit tier ready for enforcement.
type NormalizedLimit struct {
	LimitRequests     int
	TimeWindowSeconds float64
	WindowKey         string
}

// NormalizedRateRule is a validated rate limit rule with one or more AND tiers.
type NormalizedRateRule struct {
	Endpoint string
	Limits   []NormalizedLimit
}

// QuotaLimit is a validated quota configuration for a single user.
type QuotaLimit struct {
	MaxBytes   int64
	Period     string
	TTLSeconds int
}

type RateLimit struct {
	next      http.Handler
	name      string
	config    *Config
	mu        sync.RWMutex
	rules     []NormalizedRateRule
	quotas    map[string]QuotaLimit
	redisAddr string
}

func CreateConfig() *Config {
	return &Config{
		RedisAddr:           defaultRedisAddr,
		RulesURL:            defaultRulesURL,
		PollIntervalSeconds: defaultPollIntervalSeconds,
	}
}

func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	if config == nil {
		config = CreateConfig()
	}
	if config.RedisAddr == "" {
		config.RedisAddr = defaultRedisAddr
	}
	if config.RulesURL == "" {
		config.RulesURL = defaultRulesURL
	}
	pollInterval := time.Duration(config.PollIntervalSeconds) * time.Second
	if pollInterval <= 0 {
		pollInterval = defaultPollIntervalSeconds * time.Second
	}

	return newWithPollInterval(ctx, next, config, name, pollInterval)
}

func newWithPollInterval(ctx context.Context, next http.Handler, config *Config, name string, pollInterval time.Duration) (*RateLimit, error) {
	rules, quotasMap, err := loadRules(ctx, config.RulesURL)
	if err != nil {
		return nil, fmt.Errorf("rate limit plugin: load rules error: %w", err)
	}

	if err := redisPing(config.RedisAddr); err != nil {
		log.Printf("rate limit plugin (%s): Redis ping warning at startup (%s): %v", name, config.RedisAddr, err)
	}

	rl := &RateLimit{
		next:      next,
		name:      name,
		config:    config,
		rules:     rules,
		quotas:    quotasMap,
		redisAddr: config.RedisAddr,
	}

	if pollInterval > 0 {
		go rl.pollRules(ctx, pollInterval)
	}

	return rl, nil
}

func (r *RateLimit) pollRules(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rules, quotasMap, err := loadRules(ctx, r.config.RulesURL)
			if err != nil {
				log.Printf("rate limit plugin (%s): keep previous rules after poll failure: %v", r.name, err)
				continue
			}
			r.mu.Lock()
			r.rules = rules
			r.quotas = quotasMap
			r.mu.Unlock()
		}
	}
}

func loadRules(ctx context.Context, rulesURL string) ([]NormalizedRateRule, map[string]QuotaLimit, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rulesURL, nil)
	if err != nil {
		return nil, nil, err
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("rules API returned HTTP %d", resp.StatusCode)
	}

	var result RulesResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, nil, fmt.Errorf("invalid rules JSON: %w", err)
	}

	return parseAndValidateRules(result)
}

func parseAndValidateRules(result RulesResponse) ([]NormalizedRateRule, map[string]QuotaLimit, error) {
	normalizedRules := make([]NormalizedRateRule, 0, len(result.RateLimits))
	seenEndpoints := make(map[string]bool)

	for i, rr := range result.RateLimits {
		endpoint := strings.TrimSpace(rr.Endpoint)
		if endpoint == "" || !strings.HasPrefix(endpoint, "/") {
			return nil, nil, fmt.Errorf("rate_limits[%d]: endpoint must start with '/'", i)
		}
		if endpoint != "/" {
			endpoint = strings.TrimRight(endpoint, "/")
		}
		if seenEndpoints[endpoint] {
			return nil, nil, fmt.Errorf("rate_limits[%d]: duplicate endpoint %q", i, endpoint)
		}
		seenEndpoints[endpoint] = true

		hasTopLevel := rr.LimitRequests != 0 || rr.TimeWindowSeconds != 0 || strings.TrimSpace(rr.Period) != "" || strings.TrimSpace(rr.Window) != ""
		var rawTiers []RateLimitTier
		if len(rr.Limits) > 0 {
			if hasTopLevel {
				return nil, nil, fmt.Errorf("rate_limits[%d] (%s): cannot mix 'limits' array with top-level limit fields", i, endpoint)
			}
			rawTiers = rr.Limits
		} else if hasTopLevel {
			rawTiers = []RateLimitTier{
				{
					LimitRequests:     rr.LimitRequests,
					TimeWindowSeconds: rr.TimeWindowSeconds,
					Period:            rr.Period,
					Window:            rr.Window,
				},
			}
		} else {
			return nil, nil, fmt.Errorf("rate_limits[%d] (%s): at least one rate limit tier is required", i, endpoint)
		}

		seenWindows := make(map[string]bool)
		tiers := make([]NormalizedLimit, 0, len(rawTiers))
		for j, tier := range rawTiers {
			if tier.LimitRequests <= 0 {
				return nil, nil, fmt.Errorf("rate_limits[%d].limits[%d] (%s): limit_requests must be > 0", i, j, endpoint)
			}
			winSec, winKey, err := resolveTimeWindowSeconds(tier.TimeWindowSeconds, tier.Period, tier.Window)
			if err != nil {
				return nil, nil, fmt.Errorf("rate_limits[%d].limits[%d] (%s): %w", i, j, endpoint, err)
			}
			if seenWindows[winKey] {
				return nil, nil, fmt.Errorf("rate_limits[%d].limits[%d] (%s): duplicate time window %s", i, j, endpoint, winKey)
			}
			seenWindows[winKey] = true

			tiers = append(tiers, NormalizedLimit{
				LimitRequests:     tier.LimitRequests,
				TimeWindowSeconds: winSec,
				WindowKey:         winKey,
			})
		}

		normalizedRules = append(normalizedRules, NormalizedRateRule{
			Endpoint: endpoint,
			Limits:   tiers,
		})
	}

	quotasMap := make(map[string]QuotaLimit)

	// 1. Parse new schema: quota_limits (exact bytes)
	for i, q := range result.QuotaLimits {
		userID := strings.TrimSpace(q.UserID)
		if userID == "" {
			return nil, nil, fmt.Errorf("quota_limits[%d]: user_id is required", i)
		}
		if _, exists := quotasMap[userID]; exists {
			return nil, nil, fmt.Errorf("quota_limits[%d]: duplicate user_id %q", i, userID)
		}
		if q.LimitBytes <= 0 {
			return nil, nil, fmt.Errorf("quota_limits[%d] (%s): limit_bytes must be > 0", i, userID)
		}
		ttl, period, err := resolveQuotaTTL(q.ResetPeriod, q.TTLSeconds)
		if err != nil {
			return nil, nil, fmt.Errorf("quota_limits[%d] (%s): %w", i, userID, err)
		}
		quotasMap[userID] = QuotaLimit{
			MaxBytes:   q.LimitBytes,
			Period:     period,
			TTLSeconds: ttl,
		}
	}

	// 2. Parse legacy schema: quotas (max_bandwidth_mb -> bytes)
	for i, q := range result.Quotas {
		userID := strings.TrimSpace(q.UserID)
		if userID == "" {
			return nil, nil, fmt.Errorf("quotas[%d]: user_id is required", i)
		}
		if _, exists := quotasMap[userID]; exists {
			return nil, nil, fmt.Errorf("quotas[%d]: duplicate user_id %q (conflicts with existing quota)", i, userID)
		}
		if q.MaxBandwidthMB <= 0 {
			return nil, nil, fmt.Errorf("quotas[%d] (%s): max_bandwidth_mb must be > 0", i, userID)
		}
		if q.MaxBandwidthMB > maxBandwidthMBInt64 {
			return nil, nil, fmt.Errorf("quotas[%d] (%s): max_bandwidth_mb %d overflows int64 bytes", i, userID, q.MaxBandwidthMB)
		}
		ttl, period, err := resolveQuotaTTL(q.ResetPeriod, q.TTLSeconds)
		if err != nil {
			return nil, nil, fmt.Errorf("quotas[%d] (%s): %w", i, userID, err)
		}
		quotasMap[userID] = QuotaLimit{
			MaxBytes:   q.MaxBandwidthMB * bytesPerMiB,
			Period:     period,
			TTLSeconds: ttl,
		}
	}

	return normalizedRules, quotasMap, nil
}

// resolveTimeWindowSeconds supports:
//   - general x seconds via time_window_seconds (e.g. 1, 10, 60, 0.5)
//   - named periods/units: second, minute, hour, day, week, month (with optional leading '/')
//   - compound durations: "1s", "5m", "2h", "7d", "1w"
func resolveTimeWindowSeconds(timeWindowSeconds float64, period string, window string) (float64, string, error) {
	if math.IsNaN(timeWindowSeconds) || math.IsInf(timeWindowSeconds, 0) || timeWindowSeconds < 0 {
		return 0, "", fmt.Errorf("invalid time_window_seconds %v", timeWindowSeconds)
	}

	spec := strings.TrimSpace(period)
	winSpec := strings.TrimSpace(window)
	if spec != "" && winSpec != "" {
		return 0, "", fmt.Errorf("specify either 'period' or 'window', not both")
	}
	if spec == "" {
		spec = winSpec
	}

	var parsedFromSpec float64
	if spec != "" {
		sec, err := parsePeriodSpec(spec)
		if err != nil {
			return 0, "", err
		}
		parsedFromSpec = sec
	}

	var seconds float64
	switch {
	case timeWindowSeconds > 0 && parsedFromSpec > 0:
		if math.Abs(timeWindowSeconds-parsedFromSpec) > 1e-9 {
			return 0, "", fmt.Errorf("conflicting time_window_seconds (%v) and period/window (%q = %vs)", timeWindowSeconds, spec, parsedFromSpec)
		}
		seconds = timeWindowSeconds
	case timeWindowSeconds > 0:
		seconds = timeWindowSeconds
	case parsedFromSpec > 0:
		seconds = parsedFromSpec
	default:
		return 0, "", fmt.Errorf("time_window_seconds or period/window must be > 0")
	}

	key := "w" + strconv.FormatFloat(seconds, 'f', -1, 64) + "s"
	return seconds, key, nil
}

func parsePeriodSpec(raw string) (float64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "/")

	switch s {
	case "s", "sec", "second", "seconds", "giay", "giây":
		return 1, nil
	case "m", "min", "minute", "minutes", "phut", "phút":
		return 60, nil
	case "h", "hr", "hour", "hours", "gio", "giờ":
		return 3600, nil
	case "d", "day", "days", "ngay", "ngày":
		return 86400, nil
	case "w", "wk", "week", "weeks", "tuan", "tuần":
		return 604800, nil
	case "mo", "month", "months", "thang", "tháng":
		return 2592000, nil
	}

	// Support compound formats such as "10s", "5m", "2h", "3d", "2w", "0.5s"
	type unitSuffix struct {
		suffix string
		mult   float64
	}
	suffixes := []unitSuffix{
		{"seconds", 1}, {"second", 1}, {"sec", 1}, {"s", 1},
		{"months", 2592000}, {"month", 2592000}, {"mo", 2592000},
		{"minutes", 60}, {"minute", 60}, {"min", 60}, {"m", 60},
		{"hours", 3600}, {"hour", 3600}, {"hr", 3600}, {"h", 3600},
		{"days", 86400}, {"day", 86400}, {"d", 86400},
		{"weeks", 604800}, {"week", 604800}, {"wk", 604800}, {"w", 604800},
	}

	for _, u := range suffixes {
		if strings.HasSuffix(s, u.suffix) {
			numPart := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			if numPart == "" {
				continue
			}
			n, err := strconv.ParseFloat(numPart, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
				return 0, fmt.Errorf("invalid period/window %q", raw)
			}
			return n * u.mult, nil
		}
	}

	return 0, fmt.Errorf("unsupported period/window %q", raw)
}

func resolveQuotaTTL(resetPeriod string, ttlSeconds int) (int, string, error) {
	if ttlSeconds < 0 {
		return 0, "", fmt.Errorf("ttl_seconds must be >= 0")
	}

	p := strings.ToLower(strings.TrimSpace(resetPeriod))
	if ttlSeconds > 0 {
		if p == "" {
			p = "custom"
		}
		return ttlSeconds, p, nil
	}

	switch p {
	case "", "daily", "day":
		return defaultQuotaTTLSeconds, "daily", nil
	case "hourly", "hour":
		return 3600, "hourly", nil
	case "weekly", "week":
		return 604800, "weekly", nil
	case "monthly", "month":
		return 2592000, "monthly", nil
	default:
		return 0, "", fmt.Errorf("unsupported reset_period %q", resetPeriod)
	}
}

type countingReadCloser struct {
	io.ReadCloser
	bytesRead int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.bytesRead += int64(n)
	return n, err
}

type responseWriterWrapper struct {
	http.ResponseWriter
	bytesWritten int64
	statusCode   int
}

func (rw *responseWriterWrapper) Write(p []byte) (int, error) {
	n, err := rw.ResponseWriter.Write(p)
	rw.bytesWritten += int64(n)
	return n, err
}

func (rw *responseWriterWrapper) WriteHeader(statusCode int) {
	rw.statusCode = statusCode
	rw.ResponseWriter.WriteHeader(statusCode)
}

func quotaRedisKey(userID string) string {
	return "module5:quota:user:" + userID
}

func rateLimitRedisKey(endpoint string, windowKey string, clientID string) string {
	return fmt.Sprintf("module5:ratelimit:%s:%s:%s", endpoint, windowKey, clientID)
}

func (r *RateLimit) getSnapshot() ([]NormalizedRateRule, map[string]QuotaLimit) {
	r.mu.RLock()
	rules := r.rules
	quotas := r.quotas
	r.mu.RUnlock()
	return rules, quotas
}

func (r *RateLimit) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	rules, quotas := r.getSnapshot()

	// 1. Check QUOTA (pre-check existing usage + incoming Content-Length)
	userID := strings.TrimSpace(req.Header.Get("X-User-ID"))
	var quotaCfg QuotaLimit
	hasQuota := false
	if userID != "" {
		if q, ok := quotas[userID]; ok && q.MaxBytes > 0 {
			quotaCfg = q
			hasQuota = true
		}
	}

	var declaredUpload int64
	if req.ContentLength > 0 {
		declaredUpload = req.ContentLength
	}

	if hasQuota {
		key := quotaRedisKey(userID)
		val, err := redisCommand(r.redisAddr, "GET", key)
		if err != nil {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rw.Write([]byte(`{"error": "Quota service unavailable (Redis error)"}`))
			return
		}

		var usedBytes int64
		if val != nil {
			f, err := asFloat(val)
			if err != nil {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusServiceUnavailable)
				_, _ = rw.Write([]byte(`{"error": "Quota service unavailable (invalid Redis value)"}`))
				return
			}
			usedBytes = int64(f)
		}

		if usedBytes >= quotaCfg.MaxBytes || (declaredUpload > 0 && declaredUpload > quotaCfg.MaxBytes-usedBytes) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusTooManyRequests)
			_, _ = rw.Write([]byte(`{"error": "Quota Exceeded (Vuot dung luong cho phep)"}`))
			return
		}
	}

	// 2. Check RATE LIMIT (multi-tier AND condition, atomic in Redis)
	rule, matched := matchRule(req.URL.Path, rules)
	if matched {
		clientID := getClientID(req)
		buckets := make([]bucketSpec, 0, len(rule.Limits))
		for _, tier := range rule.Limits {
			buckets = append(buckets, bucketSpec{
				Key:        rateLimitRedisKey(rule.Endpoint, tier.WindowKey, clientID),
				Capacity:   float64(tier.LimitRequests),
				RefillRate: float64(tier.LimitRequests) / tier.TimeWindowSeconds,
			})
		}

		allowed, retryAfter, err := checkMultiTokenBucket(r.redisAddr, buckets)
		if err != nil {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rw.Write([]byte(`{"error": "Rate limit service unavailable (Redis error)"}`))
			return
		}

		if !allowed {
			sec := int(math.Ceil(retryAfter.Seconds()))
			if sec < 1 {
				sec = 1
			}
			rw.Header().Set("Retry-After", strconv.Itoa(sec))
			http.Error(rw, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
	}

	// 3. Forward request & track upload + download bytes
	var bodyCounter *countingReadCloser
	if hasQuota && req.Body != nil {
		bodyCounter = &countingReadCloser{ReadCloser: req.Body}
		req.Body = bodyCounter
	}

	wrapper := &responseWriterWrapper{ResponseWriter: rw, statusCode: http.StatusOK}
	r.next.ServeHTTP(wrapper, req)

	uploadBytes := declaredUpload
	if bodyCounter != nil && bodyCounter.bytesRead > uploadBytes {
		uploadBytes = bodyCounter.bytesRead
	}
	totalBytesUsed := uploadBytes + wrapper.bytesWritten

	if hasQuota && totalBytesUsed > 0 {
		key := quotaRedisKey(userID)
		ttlSeconds := quotaCfg.TTLSeconds
		if ttlSeconds <= 0 {
			ttlSeconds = defaultQuotaTTLSeconds
		}
		if _, err := recordQuotaUsage(r.redisAddr, key, totalBytesUsed, ttlSeconds); err != nil {
			log.Printf("rate limit plugin (%s): failed to record quota usage for %s: %v", r.name, userID, err)
		}
	}
}

func matchRule(path string, rules []NormalizedRateRule) (NormalizedRateRule, bool) {
	var matched NormalizedRateRule
	found := false
	for _, rule := range rules {
		if rule.Endpoint == "/" {
			if strings.HasPrefix(path, "/") && (!found || len(rule.Endpoint) > len(matched.Endpoint)) {
				matched = rule
				found = true
			}
			continue
		}
		prefix := strings.TrimRight(rule.Endpoint, "/")
		if path == prefix || (prefix != "" && strings.HasPrefix(path, prefix+"/")) {
			if !found || len(prefix) > len(strings.TrimRight(matched.Endpoint, "/")) {
				matched = rule
				found = true
			}
		}
	}
	return matched, found
}

func getClientID(req *http.Request) string {
	if userID := strings.TrimSpace(req.Header.Get("X-User-ID")); userID != "" {
		return "user:" + userID
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err == nil {
		return "ip:" + host
	}
	return "ip:" + req.RemoteAddr
}

func writeRESPCommand(w io.Writer, args ...string) error {
	if _, err := fmt.Fprintf(w, "*%d\r\n", len(args)); err != nil {
		return err
	}
	for _, arg := range args {
		if _, err := fmt.Fprintf(w, "$%d\r\n%s\r\n", len(arg), arg); err != nil {
			return err
		}
	}
	return nil
}

func readRESPValue(r *bufio.Reader) (interface{}, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return nil, fmt.Errorf("invalid RESP response")
	}

	payload := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return payload, nil
	case '-':
		return nil, fmt.Errorf("Redis error: %s", payload)
	case ':':
		return strconv.ParseInt(payload, 10, 64)
	case '$':
		n, err := strconv.Atoi(payload)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		data := make([]byte, n+2)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		return string(data[:n]), nil
	case '*':
		n, err := strconv.Atoi(payload)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		items := make([]interface{}, n)
		for i := range items {
			item, err := readRESPValue(r)
			if err != nil {
				return nil, err
			}
			items[i] = item
		}
		return items, nil
	}
	return nil, fmt.Errorf("unsupported RESP type %q", line[0])
}

func redisCommand(addr string, args ...string) (interface{}, error) {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if err := writeRESPCommand(conn, args...); err != nil {
		return nil, err
	}
	return readRESPValue(bufio.NewReader(conn))
}

func redisPing(addr string) error {
	value, err := redisCommand(addr, "PING")
	if err != nil {
		return err
	}
	if value != "PONG" {
		return fmt.Errorf("unexpected PING response: %v", value)
	}
	return nil
}

type bucketSpec struct {
	Key        string
	Capacity   float64
	RefillRate float64
}

// multiTokenBucketLua atomically evaluates N token buckets under an AND condition:
//   - Phase 1 refills and verifies every bucket has at least 1 token.
//   - Phase 2 deducts 1 token from every bucket ONLY when all buckets allow.
//   - On rejection, no bucket loses tokens and the maximum retry_after is returned.
const multiTokenBucketLua = `
local n = #KEYS
if n == 0 or #ARGV ~= n * 2 then
    return redis.error_reply("invalid multi-bucket arguments")
end

local t = redis.call("TIME")
local now = tonumber(t[1]) + tonumber(t[2]) / 1000000

local tokens_list = {}
local caps = {}
local rates = {}
local all_allowed = 1
local max_retry_after = 0

for i = 1, n do
    local capacity = tonumber(ARGV[(i - 1) * 2 + 1])
    local refill_rate = tonumber(ARGV[(i - 1) * 2 + 2])
    caps[i] = capacity
    rates[i] = refill_rate

    local values = redis.call("HMGET", KEYS[i], "tokens", "updated")
    local tokens = tonumber(values[1])
    local updated = tonumber(values[2])

    if tokens == nil or updated == nil then
        tokens = capacity
        updated = now
    end

    local elapsed = math.max(0, now - updated)
    tokens = math.min(capacity, tokens + elapsed * refill_rate)
    tokens_list[i] = tokens

    if tokens < 1 then
        all_allowed = 0
        local retry_after = (1 - tokens) / refill_rate
        if retry_after > max_retry_after then
            max_retry_after = retry_after
        end
    end
end

if all_allowed == 1 then
    for i = 1, n do
        local new_tokens = tokens_list[i] - 1
        local ttl = math.max(2, math.ceil((caps[i] / rates[i]) * 2))
        redis.call("HSET", KEYS[i], "tokens", new_tokens, "updated", now)
        redis.call("EXPIRE", KEYS[i], ttl)
    end
end

return {all_allowed, tostring(max_retry_after)}
`

const recordQuotaLua = `
local total = redis.call("INCRBY", KEYS[1], tonumber(ARGV[1]))
local ttl = redis.call("TTL", KEYS[1])
if ttl < 0 then
    redis.call("EXPIRE", KEYS[1], tonumber(ARGV[2]))
end
return total
`

func checkTokenBucket(addr string, key string, capacity float64, refillRate float64) (bool, time.Duration, error) {
	return checkMultiTokenBucket(addr, []bucketSpec{
		{Key: key, Capacity: capacity, RefillRate: refillRate},
	})
}

func checkMultiTokenBucket(addr string, buckets []bucketSpec) (bool, time.Duration, error) {
	if len(buckets) == 0 {
		return true, 0, nil
	}

	args := make([]string, 0, 3+len(buckets)*3)
	args = append(args, "EVAL", multiTokenBucketLua, strconv.Itoa(len(buckets)))
	for _, b := range buckets {
		if b.Key == "" || b.Capacity <= 0 || b.RefillRate <= 0 || math.IsNaN(b.Capacity) || math.IsNaN(b.RefillRate) {
			return false, 0, fmt.Errorf("invalid token bucket parameters")
		}
		args = append(args, b.Key)
	}
	for _, b := range buckets {
		args = append(
			args,
			strconv.FormatFloat(b.Capacity, 'f', -1, 64),
			strconv.FormatFloat(b.RefillRate, 'f', -1, 64),
		)
	}

	result, err := redisCommand(addr, args...)
	if err != nil {
		return false, 0, err
	}

	values, ok := result.([]interface{})
	if !ok || len(values) != 2 {
		return false, 0, fmt.Errorf("unexpected EVAL response")
	}

	allowed, err := asFloat(values[0])
	if err != nil {
		return false, 0, err
	}
	retrySeconds, err := asFloat(values[1])
	if err != nil {
		return false, 0, err
	}

	return allowed == 1, time.Duration(retrySeconds * float64(time.Second)), nil
}

func recordQuotaUsage(addr string, key string, deltaBytes int64, ttlSeconds int) (int64, error) {
	result, err := redisCommand(
		addr,
		"EVAL", recordQuotaLua, "1", key,
		strconv.FormatInt(deltaBytes, 10),
		strconv.Itoa(ttlSeconds),
	)
	if err != nil {
		return 0, err
	}
	v, err := asFloat(result)
	if err != nil {
		return 0, err
	}
	return int64(v), nil
}

func asFloat(value interface{}) (float64, error) {
	switch v := value.(type) {
	case int64:
		return float64(v), nil
	case string:
		return strconv.ParseFloat(v, 64)
	}
	return 0, fmt.Errorf("unexpected numeric value")
}
