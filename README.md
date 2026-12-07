# Module 5 (`m5_quota`) — Traffic Shaping, Rate Limiting & Quota Management

Module 5 xây dựng custom middleware plugin bằng Go cho Traefik nhằm kiểm soát tần suất truy cập (**Rate Limiting đa mức theo điều kiện AND**) và quản lý dung lượng băng thông (**Quota Management** 2 chiều Upload + Download) lưu trữ trên Redis, tuân thủ chuẩn triển khai hệ thống `PROXY_SYSTEM` (`m5_quota`, dải port `8500–8599`, mạng nội bộ `proxy_system`).

---

## Cấu trúc thư mục chuẩn trên Server (`PROXY_SYSTEM/m5_quota/`)

```text
m5_quota/
├── docker-compose.yml          # Cấu hình chạy trên server chung (m5_*, proxy_system)
├── .env.example                # Mẫu biến môi trường (không hardcode secret)
├── config/
│   └── rules.json              # Luật Rate Limit & Quota (mount :ro vào m5_mock_module3)
├── data/redis/                 # Dữ liệu Redis (bind mount tương đối)
├── logs/redis/                 # Log Redis (bind mount tương đối)
├── module5-plugin/             # Mã nguồn Go Local Plugin cho Traefik (mount :ro)
│   ├── .traefik.yml
│   ├── go.mod
│   ├── main.go
│   └── main_test.go
└── README.md
```

---

## Quy hoạch Service & Port (`8500 – 8599`)

| Service / Container | Image (Pinned) | Port / Kết nối | Vai trò |
|---|---|---|---|
| `m5_traefik` | `traefik:v3.6` | `8500:80` (Proxy), `8501:8080` (Dashboard) | Gateway nạp local plugin `ratelimit` |
| `m5_quota_redis` | `redis:7.4.1-alpine3.20` | `expose: 6379` (chỉ nội bộ `proxy_system`) | Lưu trữ Token Bucket & Quota người dùng |
| `m5_app_test` | `traefik/whoami:v1.10.3` | Nội bộ `:80` (Router `m5-app`, Middleware `m5-plugin@docker`) | Backend mẫu kiểm thử định tuyến |
| `m5_mock_module3` | `nginx:1.27.3-alpine3.20` | `8502:80` (`./config:/usr/share/nginx/html:ro`) | Giả lập API Rules của Module 3 (`/rules.json`) |

---

## Khởi chạy hệ thống trên Server

Chạy tại thư mục `m5_quota/` chứa file `docker-compose.yml`:

```bash
# Đảm bảo mạng chung proxy_system đã tồn tại (nếu chưa có)
docker network inspect proxy_system >/dev/null 2>&1 || docker network create proxy_system

# Tạo thư mục dữ liệu/log nếu chưa có
mkdir -p data/redis logs/redis

# Dừng container cũ và khởi chạy hệ thống
docker compose down
docker compose up -d

# Kiểm tra trạng thái container
docker ps --format "table {{.Names}}\t{{.Status}}\t{{.Ports}}"

# Theo dõi log của Traefik
docker logs -f m5_traefik
```

> Nhấn `Ctrl + C` để thoát chế độ theo dõi log.

---

## 1. Kiểm tra Reverse Proxy & Rules API

```bash
# 1.1. Kiểm tra Reverse Proxy qua cổng 8500
curl -i -H "Host: test.local" http://localhost:8500/

# 1.2. Kiểm tra request kèm header X-User-ID
curl -i -H "Host: test.local" -H "X-User-ID: vip_user_1" http://localhost:8500/

# 1.3. Kiểm tra Rules API của mock Module 3 (cổng 8502)
curl -s http://localhost:8502/rules.json

# 1.4. Kiểm tra middleware m5-plugin@docker đã được Traefik nạp (cổng 8501)
curl -s http://localhost:8501/api/http/middlewares | grep -o '"m5-plugin@docker"'
```

---

## 2. Kiểm tra Rate Limiter (Đa mức & Điều kiện AND)

Cấu hình trong `config/rules.json` hỗ trợ:
- **Nhiều mức giới hạn cùng lúc theo điều kiện VÀ (AND)** (ví dụ `/api`: **10 requests/giây VÀ 50 requests/phút**).
- **Đa dạng đơn vị thời gian:** `/giây`, `/phút`, `/giờ`, `/ngày`, `/tuần` (`second`, `minute`, `hour`, `day`, `week`, `10s`, `5m`, `1h`, `1d`, `1w`) và dạng tổng quát **`n requests / x giây`** (`limit_requests` + `time_window_seconds`).
- **Kiểm tra nguyên tử bằng 1 Lua script trên Redis:** chỉ trừ token khi tất cả các mức đều thỏa; khi vi phạm trả `HTTP 429 Too Many Requests` + `Retry-After` và **không trừ oan token** của các mức còn lại.

### 2.1. Kiểm tra mức ngắn hạn trên `/api` (10 req/s)

```bash
docker exec m5_quota_redis redis-cli DEL \
  "module5:ratelimit:/api:w1s:user:test_u1" \
  "module5:ratelimit:/api:w60s:user:test_u1"

seq 1 15 | xargs -P 15 -I {} \
  curl -s -o /dev/null -w "%{http_code}\n" \
  -H "Host: test.local" -H "X-User-ID: test_u1" \
  http://localhost:8500/api | sort | uniq -c
```

### 2.2. Kiểm tra điều kiện AND giữa nhiều mức (`/api`: 10 req/s VÀ 50 req/phút)

```bash
docker exec m5_quota_redis redis-cli DEL \
  "module5:ratelimit:/api:w1s:user:and_user" \
  "module5:ratelimit:/api:w60s:user:and_user"

for batch in $(seq 1 6); do
  echo -n "Batch $batch: "
  for i in $(seq 1 10); do
    curl -s -o /dev/null -w "%{http_code} " \
      -H "Host: test.local" -H "X-User-ID: and_user" \
      http://localhost:8500/api
  done
  echo ""
  sleep 1.1
done
```

Đợt 1–5 trả về `200`, sang đợt 6 bắt đầu trả `429` do chạm trần `50 requests/phút` dù mỗi giây chỉ gửi 10 request.

### 2.3. Kiểm tra `/static` (100 req/s, 5000 req/giờ, 50000 req/ngày)

```bash
time seq 1 300 | xargs -P 120 -I {} \
  curl -s -o /dev/null -w '%{http_code}\n' \
  -H 'Host: test.local' -H 'X-User-ID: static_user' \
  http://localhost:8500/static | sort | uniq -c
```

---

## 3. Kiểm tra Quản lý Dung lượng (Quota Management)

- Khóa lưu trữ trên Redis: `module5:quota:user:<user_id>`
- Hỗ trợ đồng thời schema mới `quota_limits` (`limit_bytes`) và schema cũ `quotas` (`max_bandwidth_mb`).
- Kiểm tra trước dung lượng upload (`usedBytes + Content-Length > maxQuota`) để chặn ngay bằng `HTTP 429` mà không cộng dồn dung lượng vượt ngưỡng vào Redis.
- Trả về `HTTP 503 Service Unavailable` nếu Redis không khả dụng.

```bash
# 3.1. Gửi request với normal_user (50 MiB/ngày) và xem tổng byte + TTL trên Redis
docker exec m5_quota_redis redis-cli DEL module5:quota:user:normal_user
curl -i -H "Host: test.local" -H "X-User-ID: normal_user" http://localhost:8500/
docker exec m5_quota_redis redis-cli GET module5:quota:user:normal_user
docker exec m5_quota_redis redis-cli TTL module5:quota:user:normal_user

# 3.2. Kiểm tra chặn trước khi upload vượt phần còn lại (52,428,700 + 101 > 52,428,800)
docker exec m5_quota_redis redis-cli SET module5:quota:user:normal_user 52428700 EX 86400
curl -i -H "Host: test.local" -H "X-User-ID: normal_user" --data "$(printf 'a%.0s' $(seq 1 101))" http://localhost:8500/
docker exec m5_quota_redis redis-cli GET module5:quota:user:normal_user
```

---

## 4. Chạy bộ kiểm thử tự động Go (`go test`)

Vì `m5_quota_redis` chỉ mở nội bộ (`expose: 6379`) trên mạng `proxy_system`, trên server chạy bộ test đầy đủ (bao gồm cả Integration Test với Redis thật) bằng 1 trong 2 cách sau:

```bash
# Cách 1 (Khuyến nghị — không cần cài Go trên server): chạy trong container Go nối vào mạng proxy_system
docker run --rm --network proxy_system \
  -e REDIS_ADDR=m5_quota_redis:6379 \
  -v "$(pwd)/module5-plugin:/src" -w /src \
  golang:1.23-alpine3.20 go test -v ./...

# Cách 2 (Nếu server đã cài sẵn Go): lấy IP nội bộ của m5_quota_redis
REDIS_IP=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' m5_quota_redis)
cd module5-plugin && REDIS_ADDR="${REDIS_IP}:6379" go test -v ./...
```

---

## 5. Benchmark hiệu năng trên Server (ApacheBench `ab`)

```bash
# Cửa sổ SSH 2: giám sát CPU/RAM trực tiếp
docker stats --format "table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.NetIO}}"

# Cửa sổ SSH 1: chạy tải (xóa Redis trước mỗi kịch bản)
docker exec m5_quota_redis redis-cli FLUSHDB
ab -n 500 -c 20 -H "Host: test.local" -H "X-User-ID: vip_user_1" http://localhost:8500/api

docker exec m5_quota_redis redis-cli FLUSHDB
ab -n 1000 -c 50 -H "Host: test.local" -H "X-User-ID: vip_user_1" http://localhost:8500/static

docker exec m5_quota_redis redis-cli FLUSHDB
ab -n 2000 -c 100 -H "Host: test.local" -H "X-User-ID: vip_user_1" http://localhost:8500/static

# Kiểm tra bộ nhớ Redis sau tải
docker exec m5_quota_redis redis-cli INFO memory | grep -E "used_memory_human|used_memory_peak_human"
```

---

## 6. Troubleshooting

| Vấn đề | Hướng kiểm tra |
|---|---|
| Lỗi `network proxy_system declared as external, but could not be found` | Chạy `docker network create proxy_system` |
| Không truy cập được `http://localhost:8500` | Kiểm tra `docker ps` và `docker logs --tail=100 m5_traefik` |
| Không đọc được `rules.json` | Kiểm tra `curl http://localhost:8502/rules.json` và đảm bảo có file `./config/rules.json` |
| Middleware không nạp vào Traefik | Kiểm tra `curl -s http://localhost:8501/api/http/middlewares` tìm `m5-plugin@docker` |
| Lỗi quyền ghi `./data/redis` hoặc `./logs/redis` | Đảm bảo thư mục tồn tại và có quyền ghi phù hợp (`mkdir -p data/redis logs/redis`) |
