# DAMMT

## Khởi chạy hệ thống

Chạy các lệnh sau tại thư mục chứa file `docker-compose.yml`.

```bash
# Dừng và xóa các container hiện tại
sudo docker compose down

# Khởi chạy các service ở chế độ nền
sudo docker compose up -d

# Khởi động lại Traefik
sudo docker compose restart traefik

# Theo dõi log của Traefik
sudo docker logs -f dammt-traefik-1
```

> Nhấn `Ctrl + C` để thoát chế độ theo dõi log.

---

## 1. Kiểm tra Reverse Proxy

Gửi HTTP request đến localhost với hostname `test.local` để kiểm tra khả năng định tuyến của Traefik.

```bash
curl -H "Host: test.local" http://localhost
```

**Mục đích:**
- Kiểm tra kết nối đến reverse proxy.
- Xác minh request được định tuyến đến service tương ứng với hostname `test.local`.

---

## 2. Kiểm tra Module 3

### 2.1. Kiểm tra request với User ID

Gửi request kèm header `X-User-ID` để kiểm tra xử lý request dành cho người dùng VIP.

```bash
curl -H "Host: test.local" \
     -H "X-User-ID: vip_user_1" \
     http://localhost
```

**Mục đích:**
- Kiểm tra khả năng tiếp nhận custom header `X-User-ID`.
- Xác minh hành vi xử lý request đối với `vip_user_1` theo cấu hình của Module 3.

### 2.2. Kiểm tra Rules API

Gửi request trực tiếp đến API cung cấp luật xử lý của Module 3.

```bash
curl http://localhost:8001/rules.json
```

**Mục đích:**
- Kiểm tra API có thể truy cập được hay không.
- Xem nội dung các rules được trả về từ endpoint `/rules.json`.

---

## 3. Kiểm tra Rate Limiter

### 3.1. Gửi request thử nghiệm

Gửi nhiều request liên tiếp đến reverse proxy để kiểm tra cơ chế giới hạn tốc độ truy cập.

Trước tiên, khởi chạy các service tại thư mục gốc của project:

```bash
docker compose up -d
```

Kiểm tra trạng thái các service:

```bash
docker compose ps
```

Gửi một request thử nghiệm đến backend thông qua Traefik:

```bash
curl -i -H "Host: test.local" http://localhost:8088/
```

Nếu hệ thống hoạt động bình thường, response sẽ có mã HTTP `200 OK`.

Tiếp theo, gửi nhiều request liên tiếp đến endpoint `/api`:

```bash
for i in $(seq 1 15); do
  printf "Request %02d: " "$i"
  curl -s -o /dev/null -w "%{http_code}\n" \
    -H "Host: test.local" \
    "http://localhost:8088/api"
done
```

Theo cấu hình hiện tại trong `mock-config/rules.json`, endpoint `/api` áp dụng đồng thời nhiều mức giới hạn (điều kiện **VÀ / AND**):
- **10 requests/giây** (`"period": "second"`)
- **50 requests/phút** (`"period": "minute"`)

Ngoài ra hệ thống hỗ trợ cấu hình nhiều đơn vị thời gian (`/giây`, `/phút`, `/giờ`, `/ngày`, `/tuần`, hoặc dạng viết tắt `10s`, `5m`, `1h`, `1d`, `1w`) và dạng tổng quát `n requests / x giây` qua `limit_requests` + `time_window_seconds` (ví dụ endpoint `/reports`: `5 requests / 10 giây` **và** `1000 requests / tuần`).

Khi vi phạm bất kỳ mức giới hạn nào, middleware từ chối nguyên tử (không trừ oan token của các mức còn lại) và trả về HTTP `429 Too Many Requests` kèm header `Retry-After`. Các request thỏa mãn tất cả mức giới hạn sẽ nhận response HTTP `200 OK`.

### 3.1b. Kiểm tra điều kiện AND giữa nhiều mức giới hạn (`/api`: 10 req/s và 50 req/phút)

Gửi 6 đợt, mỗi đợt 10 request cách nhau 1.1 giây (mỗi đợt không vượt 10 req/s nhưng tổng 60 request trong 1 phút sẽ vượt 50 req/phút):

```bash
for batch in $(seq 1 6); do
  echo "=== Batch $batch ==="
  for i in $(seq 1 10); do
    curl -s -o /dev/null -w "%{http_code} " \
      -H "Host: test.local" \
      -H "X-User-ID: and_test_user" \
      "http://localhost:8088/api"
  done
  echo ""
  sleep 1.1
done
```

Ở các đợt đầu sẽ trả về `200`, đến khi tổng vượt ngưỡng 50 requests/phút hệ thống sẽ trả về `429` mặc dù hạn mức 10 requests/giây vẫn còn.

**Lưu ý:** Rate limiter sử dụng thuật toán Token Bucket, trong đó token được nạp lại theo thời gian. Vì vậy, kết quả thực tế không nhất thiết luôn là chính xác 10 response `200` rồi 5 response `429` trong mỗi lần chạy.

### 3.2. Kiểm tra giới hạn trên endpoint `/static`

Endpoint `/static` được cấu hình giới hạn 100 request/giây. Có thể gửi nhiều request đồng thời để kiểm tra:

```bash
time seq 1 300 | xargs -P 120 -I {} \
  curl -s -o /dev/null -w '%{http_code}\n' \
  -H 'Host: test.local' \
  'http://localhost:8088/static' \
  | sort | uniq -c
```

Kết quả sẽ thống kê số lượng response theo từng mã HTTP. HTTP `429` cho biết một số request đã bị rate limiter từ chối.

Số lượng response `200` và `429` có thể thay đổi tùy thời gian thực thi và tốc độ nạp lại token.

### 3.3. Kiểm tra middleware trên Traefik

Có thể kiểm tra middleware đã được Traefik nạp hay chưa bằng lệnh:

```bash
curl -s http://localhost:8080/api/http/middlewares
```

Tìm middleware `my-plugin@docker` và xác nhận trạng thái là `enabled`, loại middleware là `ratelimit`.

Nếu middleware không hoạt động như mong đợi, kiểm tra log của Traefik:

```bash
docker compose logs --tail=100 traefik
```

### 3.4. Chạy kiểm thử bằng Go

Để kiểm tra logic khớp đường dẫn và thuật toán Token Bucket với Redis, chạy:

```bash
cd module5-plugin
go test -v ./...
```

Các test hiện có bao gồm:

- `TestMatchRule`: kiểm tra khớp chính xác, đường dẫn con, không khớp nhầm tiền tố (`/apix`), và ưu tiên khớp đường dẫn dài nhất (`/api/users` > `/api`).
- `TestParseAndValidateRules`: kiểm tra parse các đơn vị thời gian (`/giây`, `/phút`, `/giờ`, `/ngày`, `/tuần`, `n requests / x giây`), tương thích ngược single-tier, schema `quota_limits` + legacy `quotas`, phát hiện trùng `user_id`, giá trị `<= 0` và overflow `int64`.
- `TestRulesPollerHotReloadAndRecovery`: kiểm tra tải rule ban đầu, cập nhật nóng không cần restart, giữ rule cũ khi API trả cấu hình lỗi và tự phục hồi khi API hợp lệ trở lại.
- `TestRedisUnavailableReturns503`: kiểm tra trả về HTTP `503 Service Unavailable` khi Redis không khả dụng.
- `TestTokenBucketWithRedis` & `TestMultiTierRateLimitANDWithRedis`: kiểm tra Token Bucket đơn mức và đa mức (điều kiện AND, không trừ oan token khi bị từ chối).
- `TestQuotaEndToEndWithRedis`: kiểm tra cộng dồn upload + download, chặn trước 429 khi upload vượt quota còn lại (giữ nguyên Redis), payload 51 MiB vs 50 MiB, VIP 1 GiB và TTL 86.400s trên khóa `module5:quota:user:<user_id>`.

Lưu ý rằng test tích hợp Redis yêu cầu Redis đang chạy và có thể truy cập qua `127.0.0.1:6379`. Nếu Redis không khả dụng, test này sẽ bị bỏ qua (skip).

## 4. Kiểm tra Quản lý Dung lượng (Quota Management)

Tính năng Quản lý Quota chịu trách nhiệm theo dõi và giới hạn tổng băng thông (bao gồm cả dung lượng Upload và Download) mà một người dùng được phép sử dụng trong một chu kỳ nhất định (Ví dụ: 50MB/ngày). Hệ thống sử dụng Redis để lưu trữ và cộng dồn số Byte đã tiêu thụ một cách bền vững.

### 4.1. Kiểm tra ghi nhận dung lượng cơ bản

Gửi một request thông thường qua Proxy với định danh `normal_user` (Theo cấu hình, user này bị giới hạn 50MB/ngày):

```bash
curl -i -H "Host: test.local" -H "X-User-ID: normal_user" http://localhost:8088/
```

Truy cập vào cơ sở dữ liệu Redis để kiểm tra xem hệ thống đã ghi nhận mức tiêu thụ băng thông của request vừa rồi hay chưa:

```bash
sudo docker compose exec redis redis-cli GET module5:quota:user:normal_user
```

**Giải thích lệnh và kết quả:**
- **Lệnh `GET [key]`:** Yêu cầu Redis trả về giá trị đang được lưu trữ của một khóa cụ thể. Ở đây khóa là `module5:quota:user:normal_user`.
- **Kết quả trả về (Ví dụ: `"373"`):** Con số này đại diện cho tổng số Byte mà `normal_user` đã tiêu thụ. Khi có luồng mạng đi qua, Plugin Go đã tự động đo lường kích thước gói tin (dựa trên `Content-Length`) và cộng dồn vào Redis. Số 373 nghĩa là request vừa rồi tiêu tốn 373 Bytes trong quỹ 50MB của người dùng.

### 4.2. Kiểm tra chu kỳ tự động Reset (Reset Period)

Hệ thống được thiết kế để tự động làm mới Quota (xóa dữ liệu tiêu thụ về 0) sau một khoảng thời gian (Daily, Weekly, Monthly). Để kiểm tra tính năng đếm ngược này, sử dụng lệnh:

```bash
sudo docker compose exec redis redis-cli TTL module5:quota:user:normal_user
```

**Giải thích lệnh và kết quả:**
- **Lệnh `TTL [key]` (Time To Live):** Yêu cầu Redis cho biết thời gian đếm ngược còn lại (tính bằng giây) trước khi khóa dữ liệu này bị tự động xóa.
- **Kết quả trả về (Ví dụ: `86395`):** Con số này cho biết còn 86395 giây nữa (khoảng gần 24 giờ) thì Quota của user này sẽ bị xóa. Điều này chứng minh hệ thống đã đọc đúng cấu hình `"reset_period": "daily"` từ Nhóm 3 và thiết lập thời gian tự hủy chính xác là 86400 giây.

### 4.3. Kiểm thử kịch bản vượt quá giới hạn (Quota Exceeded)

Để kiểm chứng hệ thống có chặn luồng dữ liệu khi hết Quota hay không, ta sẽ tạo một file dữ liệu ảo vượt quá mức cho phép (50MB) và ép người dùng tải lên.

**Bước 1: Tạo file payload nhị phân 51MB để test**

```bash
dd if=/dev/zero of=test_payload.dat bs=1M count=51
```
*(Lệnh này tạo ra một file giả chứa toàn bộ byte 0 với dung lượng chuẩn 51 Megabytes).*

**Bước 2: Giả lập người dùng Upload file lên server**

Sử dụng cờ `-o /dev/null` để đẩy luồng phản hồi nhị phân vào "thùng rác" của Linux, tránh làm treo giao diện Terminal:

```bash
curl -s -o /dev/null -w "HTTP Status: %{http_code}\n" \
     -H "Host: test.local" \
     -H "X-User-ID: normal_user" \
     --data-binary @test_payload.dat \
     http://localhost:8088/
```

**Bước 3: Xác nhận hệ thống từ chối ngay khi upload vượt quota còn lại**

Vì payload `51 MiB` vượt quá hạn mức `50 MiB` (`52.428.800` Bytes) của `normal_user`, middleware sẽ **chặn ngay trước khi chuyển tiếp sang backend**:
- **Mã HTTP Status:** `429 Too Many Requests`
- **Body Response:** `{"error": "Quota Exceeded (Vuot dung luong cho phep)"}`
- **Giá trị trong Redis:** giữ nguyên mức đã dùng trước đó (không cộng dồn phần dung lượng bị từ chối):

```bash
sudo docker compose exec redis redis-cli GET module5:quota:user:normal_user
```

**Bước 4: Kiểm tra kịch bản vượt quota sau khi đã dùng gần hết**

Giả sử đặt mức đã dùng hiện tại là `52428700` Bytes (còn lại 100 Bytes) và gửi thêm 101 Bytes:

```bash
sudo docker compose exec redis redis-cli SET module5:quota:user:normal_user 52428700 EX 86400
curl -i -H "Host: test.local" -H "X-User-ID: normal_user" --data "$(python3 -c 'print("a"*101, end="")')" http://localhost:8088/
```

Hệ thống trả về `HTTP 429` và khóa `module5:quota:user:normal_user` trên Redis vẫn giữ nguyên `52428700`.

### 4.4. Giám sát băng thông đã dùng và tính toán dung lượng còn lại

Vì hệ thống lưu trữ thông số giới hạn (Max Quota) trên RAM của ứng dụng và chỉ lưu mức tiêu thụ (Used Quota) vào cơ sở dữ liệu, ta cần tra cứu số liệu đã dùng trên Redis để đối chiếu hoặc tính toán.

**Lệnh tra cứu số Byte đã xài của một User:**

```bash
sudo docker compose exec redis redis-cli GET module5:quota:user:normal_user
```
*(Nếu kết quả trả về `nil`, nghĩa là người dùng này chưa truy cập lần nào trong chu kỳ hiện tại).*

**Lệnh nâng cao: Tự động tính toán dung lượng còn lại (Remaining Bandwidth)**

Có thể sử dụng đoạn mã Bash dưới đây để tự động hóa việc lấy dữ liệu từ Redis và tính toán băng thông còn lại (Ví dụ áp dụng cho `normal_user` với quỹ 50MB tương đương 52.428.800 Bytes):

```bash
USED=$(sudo docker compose exec -T redis redis-cli GET module5:quota:user:normal_user | tr -d '\r'); \
USED=${USED:-0}; \
if [ "$USED" = "nil" ]; then USED=0; fi; \
MAX=52428800; \
REMAINING=$((MAX - USED)); \
echo "Đã dùng: $USED Bytes"; \
echo "Còn lại: $REMAINING Bytes"
```

**Giải thích kết quả:**
- **Đã dùng (Used):** Tổng số Byte của các request/response đã đi lọt qua Proxy trong chu kỳ hiện tại.
- **Còn lại (Remaining):** Số Byte tối đa người dùng được phép tiêu thụ tiếp. Nếu con số này <= 0, hệ thống sẽ bắt đầu kích hoạt khóa tự động (`HTTP 429 - Quota Exceeded`).

---

## 5. Kiểm tra trạng thái hệ thống

### Xem trạng thái các container

```bash
sudo docker compose ps
```

### Xem log của toàn bộ service

```bash
sudo docker compose logs -f
```

### Xem log riêng của Traefik

```bash
sudo docker logs -f dammt-traefik-1
```

---

## 6. Troubleshooting

| Vấn đề | Hướng kiểm tra |
|---|---|
| Không truy cập được `localhost` | Kiểm tra container, port mapping và trạng thái service |
| Traefik không định tuyến request | Kiểm tra header `Host`, router rules và log Traefik |
| Không truy cập được Rules API | Kiểm tra service Module 3 và port `8001` |
| Rate Limiter / Quota không hoạt động như mong đợi | Kiểm tra middleware, ngưỡng giới hạn và cấu hình áp dụng |
| Container không khởi chạy | Chạy `sudo docker compose logs` để xem lỗi |

---

## 7. Quy trình kiểm thử tổng quát

1. Khởi chạy các service bằng Docker Compose.
2. Kiểm tra trạng thái container.
3. Kiểm tra Reverse Proxy với `Host: test.local`.
4. Kiểm tra Module 3 bằng header `X-User-ID`.
5. Kiểm tra Rules API tại `/rules.json`.
6. Gửi nhiều request để kiểm tra Rate Limiter.
7. Kiểm tra Quản lý Dung lượng (Quota Management).
8. Đối chiếu HTTP status code và log để xác nhận kết quả.


