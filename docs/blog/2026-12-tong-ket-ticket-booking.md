# Bán vé thì khó ở đâu? Tổng kết một hệ thống đặt vé viết bằng Go, từ một câu `UPDATE` tới chaos test trên Kubernetes

> Mã nguồn: [github.com/huydevct/ticket-booking](https://github.com/huydevct/ticket-booking). Mọi con số trong bài đều có lệnh để
> bạn tự chạy lại; lệnh nằm ngay cạnh con số.

![Hai người mua tranh một ghế, người thắng thanh toán, saga xác nhận đơn](../assets/demo.gif)

## Vì sao lại là bán vé

Một trang bán vé nhìn thì đơn giản: chọn ghế, trả tiền, nhận vé. Nhưng vào đúng 10 giờ sáng ngày mở bán, nó gặp gần như mọi bài toán
khó của backend cùng lúc:

- **Hàng nghìn người tranh cùng một ghế.** Bán trùng một ghế là sự cố thật, không phải bug giao diện.
- **Tiền.** Không được trừ tiền hai lần, cũng không được giao vé khi chưa trừ được tiền. Ngân hàng thì có lúc chậm, có lúc trả lời mất.
- **Nhiều bước không cùng một transaction.** Giữ ghế ở database này, trừ tiền ở service khác. Process có thể chết ở bất kỳ đâu giữa
  hai bước.
- **Thời gian thực.** Người đang xem sơ đồ ghế phải thấy ghế vừa bị lấy, không phải bấm vào rồi mới biết.
- **Tải dồn dập.** Có đợt flash sale, phải có phòng chờ và giới hạn tốc độ.

Tôi chọn bài toán này để học có chủ đích: mỗi phase giải một bài toán, đo bằng số thật, ghi lý do vào một
[ADR](../adr/). Bài này tóm lại những gì tôi học được qua 11 phase (0–10), và những chỗ tôi đã sai.

## Hệ thống trông như thế nào

```mermaid
flowchart LR
  client([Client]) -- HTTP --> api[booking-api]
  client -- WebSocket --> rt[realtime]
  api --> pg[(PostgreSQL)]
  worker[booking-worker<br/>saga · outbox] -- payment.commands --> kafka{{Kafka}}
  kafka --> pworker[payment-worker] --> bank[(bank)]
  pworker -- payment.events --> kafka --> worker
  kafka -- booking.seat-events --> rt
```

- **booking**: tài khoản, sự kiện, ghế, đơn hàng. Đây cũng là nơi điều phối saga thanh toán.
- **payment**: trừ tiền và hoàn tiền, sổ cái kế toán kép (double-entry), đối soát với ngân hàng.
- **realtime**: đẩy thay đổi của ghế tới trình duyệt qua WebSocket. Không có database, chạy bao nhiêu bản sao cũng được.

Nó bắt đầu là một *modular monolith*, và chỉ tách payment ra khi có lý do rõ ràng
([ADR-0001](../adr/0001-modular-monolith-first.md), [ADR-0007](../adr/0007-payment-service-grpc.md)). Cả hệ thống chạy ở local bằng ba
lệnh `make up && make app-up && make demo`. Production đã thiết kế sẵn để chạy trên một máy ở nhà, chi phí 0 đồng.

## Bài học 1: 5.000 người, 100 ghế, và một câu `UPDATE`

Phản xạ đầu tiên của nhiều người là "đọc ghế, xem còn trống không, rồi ghi". Hai request song song sẽ cùng đọc thấy ghế trống, rồi
cùng ghi.

Cách đơn giản nhất lại đúng nhất: gộp việc kiểm tra và việc ghi vào **một câu lệnh**.

```sql
UPDATE seats SET status = 'held', order_id = $1, held_until = $2, version = version + 1
WHERE event_id = $3 AND id = ANY($4)
  AND (status = 'available' OR (status = 'held' AND held_until <= $5))
RETURNING *;
```

Postgres khoá từng hàng mà nó sửa. Ở mức READ COMMITTED, người đến sau phải **chờ**, rồi Postgres đánh giá lại `WHERE` trên phiên bản
mới của hàng. Lúc đó người đến sau thấy ghế đã `held`, nên số hàng được cập nhật ít hơn số ghế yêu cầu. Thế là đơn thua cả cụm, ghế
được trả lại: tất cả hoặc không gì cả.

Tôi so ba chiến lược: câu `UPDATE` có điều kiện, `SELECT … FOR UPDATE`, và khoá Valkey có fencing token. Mỗi chiến lược chạy 3 lần,
mỗi lần 5.000 người tranh 100 ghế ([ADR-0005](../adr/0005-seat-hold-strategy.md)):

| Chiến lược | Throughput | p99 | Bán trùng |
|---|---|---|---|
| `UPDATE` có điều kiện | 4.473 req/s | 580 ms | **0** |
| `SELECT … FOR UPDATE` | 4.515 req/s | 680 ms | **0** |
| Valkey + fencing token | 6.554 req/s | 397 ms | **0** |

Valkey nhanh nhất, nhưng tôi vẫn chọn `UPDATE` có điều kiện làm mặc định. Khoá phân tán thêm một hạ tầng, và thêm cả một lớp lập luận
về thời gian: GC pause, đồng hồ lệch, những thứ Martin Kleppmann đã phân tích về Redlock. Fencing token vá được lỗ hổng đó, nhưng cái
giá vẫn là hệ thống phức tạp hơn. Với tải của tôi, Postgres là đủ.

**Bài học:** đo trước, rồi mới chọn sự phức tạp. Chiến lược "nhanh nhất" chưa chắc là chiến lược nên dùng mặc định.

## Bài học 2: timeout không có nghĩa là thất bại

Gọi ngân hàng và bị timeout: tiền đã bị trừ chưa? **Không biết.** Timeout chỉ có nghĩa là "tôi không nhận được câu trả lời". Ngân
hàng có thể chưa nhận request, có thể đang xử lý, cũng có thể đã trừ tiền rồi nhưng câu trả lời bị mất trên đường về. Mock bank trong
repo cố tình tạo ra đúng trường hợp cuối cùng này.

Cách xử lý gồm bốn phần:

1. **Ghi ý định trước khi gọi.** Bản ghi payment `pending` có trước lời gọi ngân hàng, nên process có chết thì vẫn còn dấu vết.
2. **Idempotency key** (chính là `payment.id`) cho mọi lời gọi. Gửi lại thì nhận lại đúng charge cũ, không bị trừ lần hai. Nhờ vậy
   "hỏi lại" trở thành cách an toàn để biết kết quả.
3. **Đối soát.** Worker định kỳ so toàn bộ danh sách charge của ngân hàng với bảng payments. Ngân hàng là nguồn sự thật về việc tiền
   đã đi hay chưa.
4. **Sổ cái kép** có ràng buộc ngay trong database: tổng nợ bằng tổng có, nên không thể tạo hay mất tiền vì một bug trong code.

Retry thì có backoff và **jitter**. Không có jitter, hàng trăm request lỗi cùng lúc sẽ cùng retry lại cùng lúc, đúng vào lúc ngân hàng
vừa hồi phục, và đánh sập nó lần nữa. Retry cũng chỉ diễn ra **ở một tầng**: payment đã retry ngân hàng rồi thì báo cho client gRPC
của booking đừng retry chồng lên. Nếu không, 3 × 4 = 12 lời gọi sẽ dồn vào một ngân hàng đang quá tải.

## Bài học 3: "ghi DB rồi publish lên Kafka" là sai

Đây là lỗi *dual write*. Hai hệ thống không có transaction chung, nên luôn có một khoảnh khắc mà crash sẽ làm chúng lệch nhau:

- Commit DB rồi mới publish, process chết ở giữa: message mất, đơn kẹt ở `confirming` mãi mãi.
- Publish trước rồi mới commit, commit thì lỗi: payment trừ tiền cho một đơn không tồn tại.

**Transactional outbox** gộp hai thao tác thành một. Message được ghi vào bảng `outbox_messages` **trong cùng transaction** với thay
đổi trạng thái của đơn, và một relay sẽ publish nó sau. Bài toán "mất message" trở thành bài toán "message bị lặp". Message lặp thì
xử lý được: consumer ghi lại ID của message đã xử lý (*inbox*) nên làm lại cũng không sao.

Trong code, hàm publish chỉ gọi được bên trong `UnitOfWork`. Ngoài transaction, nó trả lỗi, nên không ai vô tình viết ra dual write
được.

Cái giá của outbox là độ trễ, vì relay phải poll bảng. Tôi đo được trung vị (p50) từ lúc "confirm" tới lúc "confirmed" là 204 ms.
Đổi sang đánh thức relay bằng `LISTEN/NOTIFY` của Postgres thì còn **35 ms**
([ADR-0016](../adr/0016-outbox-relay-listen-notify.md)). Vòng poll vẫn được giữ lại làm lưới an toàn: notify có thể bị mất, poll thì
không.

Chaos test của phase này dùng `kill -9` process payment giữa lúc đang checkout. Mọi đơn đều kết thúc ở một trong hai trạng thái nhất
quán: *confirmed và đã trả tiền*, hoặc *failed và đã hoàn tiền*. Sổ cái vẫn cân.

## Bài học 4: "zero-downtime" phải đo, không phải tin

Kubernetes thay pod khi rollout, và mọi người hay mặc định rằng nó không làm rơi request nào. Tôi viết một bài test: 20 client gửi
request liên tục trong lúc `rollout restart`, và tắt chế độ tự retry của Go để thấy được mọi lỗi.

| Cấu hình | Số request lỗi mỗi lần rollout (trên ~36.000) |
|---|---|
| Không có preStop, không drain | **38, 23** (`connection reset`, `EOF`) |
| preStop 5 s + đóng keep-alive (`Connection: close`) 2 s | **0** trong 20+ lần |

Lỗi đến từ hai chỗ:

- **Endpoint chưa kịp cập nhật.** Pod đã nhận SIGTERM nhưng kube-proxy vẫn gửi traffic tới nó. Cần `preStop` chờ vài giây.
- **Kết nối keep-alive cũ.** Client vẫn dùng kết nối cũ tới pod đang tắt. Cần chủ động bảo client đóng kết nối.

Vẫn còn khoảng 1 timeout trên 40.000 request, rơi đúng lúc rollout kết thúc. Tôi đã loại trừ được bốn giả thuyết bằng thí nghiệm
nhưng **chưa tìm ra nguyên nhân**, và đã ghi rõ như vậy trong docs. Một câu hỏi còn mở được ghi lại trung thực vẫn hơn một khẳng định
sai.

## Bài học 5: production với chi phí 0 đồng

Production được thiết kế để chạy trên một máy ở nhà:

- **k3s** chạy một node, **Argo CD** theo GitOps: merge PR xong thì vài phút sau pod mới tự lên, CI không giữ quyền truy cập cluster.
- **Sealed Secrets** để secret nằm trong git mà vẫn an toàn.
- **CloudNativePG** backup liên tục lên Cloudflare R2.
- **Cloudflare Tunnel**: router không mở port nào.

Tôi tin hai số đo nhất ở phần này. Cả hai được tập dượt trên kind với kho S3 nằm ngoài cluster, giống R2.

- **Restore test:** khôi phục DB từ backup vào một cluster riêng, so khớp từng bảng. Hết 54 giây.
- **Disaster recovery:** xoá hẳn cluster, rồi dựng lại toàn bộ chỉ từ git và backup. Hết **7 phút 51 giây**, giữ được cả những write
  diễn ra sau lần base backup cuối.

Một bản backup chưa từng được restore thử thì chỉ là một giả thuyết.

## Bài học 6: chaos test tìm ra hai bug mà mọi test khác bỏ qua

Phase cuối có một bài chaos trên Kubernetes thật: xoá pod payment giữa saga, xoá pod primary của Postgres trong lúc đang ghi. Tool
(`make k8s-chaos`) tạo traffic qua API công khai, xoá pod, rồi kiểm tra hai thứ: client thấy gì, và dữ liệu có nhất quán không. Mọi
đơn đã được xác nhận với client phải còn nguyên, và sổ cái phải cân.

Nó tìm ra hai bug thật **trước khi bước xoá pod đầu tiên kịp chạy**, và sau đó thêm một bất ngờ.

### Bug 1: 20 lượt đăng ký cùng lúc làm sập API

Bước setup của tool đăng ký 20 người dùng song song, và `booking-api` bị **OOMKilled**. argon2id được cấu hình theo khuyến nghị của
OWASP (19 MiB mỗi lần hash), nên 20 lần hash cùng lúc vượt memory limit 256 Mi.

Có ba cách sửa "dễ", và cả ba đều sai:

- Tăng limit thì chỉ dời ngưỡng.
- Giảm tham số hash thì làm yếu mật khẩu.
- Dựa vào rate limit của Cloudflare cũng không được, vì nó tính theo IP.

Cách sửa đúng là **giới hạn số lần hash chạy đồng thời** bằng một semaphore (mặc định 4). Request chờ quá 3 giây thì nhận `503`. Đây
là *load shedding*: từ chối nhanh một phần request để cả hệ thống sống, thay vì nhận hết rồi chết cả. Sau khi sửa, 150 lượt đăng ký
đồng thời đều trả 201, không pod nào restart.

### Bug 2: kết nối tới một IP đã biến mất

Khi xoá pod primary của Postgres (cụm có standby), có 2 trên 4 lần **outbox relay đứng hẳn**: 448 message chờ publish và con số tiếp
tục tăng, dù database đã chạy lại từ lâu. Đơn hàng kẹt ở `confirming`.

Goroutine dump chỉ ra thủ phạm:

- Pool kết nối `pgxpool` đang *ping* các kết nối idle trước khi trao chúng cho code. Các kết nối này vẫn trỏ tới **IP của pod đã bị
  xoá**.
- IP biến mất thì gói tin bị **drop**, chứ không bị từ chối bằng RST. Kernel Linux cứ âm thầm gửi lại khoảng 15 phút
  (`tcp_retries2`) rồi mới bỏ.
- Lệnh ping không có timeout, nên cả relay lẫn vòng timeout của saga cùng đứng chờ.

Cách sửa nằm gọn trong một package nhỏ, `pkg/dbx`, áp dụng cho mọi pool:

```go
cfg.PingTimeout = 2 * time.Second                 // kết nối chết thì bỏ, lấy kết nối khác
dialer.KeepAliveConfig = net.KeepAliveConfig{     // phát hiện peer im lặng sau ~25 s thay vì ~150 s
    Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3,
}
// + TCP_USER_TIMEOUT = 15 s: dữ liệu gửi đi không được xác nhận trong 15 s thì đóng kết nối
```

Trước khi sửa: 2 trên 4 lần relay đứng. Sau khi sửa: 0 trên 7 lần, và outbox rỗng trong chưa tới một giây.

Vì sao test ở mức process (`kill -9`) không bắt được bug này? Vì process chết thì kernel gửi RST, và phía kia biết ngay. Chỉ khi cả
một **IP biến mất** thì mới lộ ra. Đây là kiểu lỗi chỉ Kubernetes (hay mạng thật) mới tạo ra được.

### Bất ngờ: thêm standby lại phục hồi chậm hơn

Tôi đoán Postgres có standby sẽ phục hồi nhanh hơn. Đo thì thấy ngược lại:

| | DB sẵn sàng lại sau | Client thấy lỗi trong | Write đã xác nhận bị mất |
|---|---|---|---|
| 1 instance (CloudNativePG tạo lại pod trên cùng volume) | ~11 s | 1–6 s | 0 |
| 2 instance (failover sang standby) | 32–43 s | 16–19 s | 0 |

Trên một máy duy nhất, standby nằm chung một đĩa nên cũng không bảo vệ được trước hỏng đĩa. Vì vậy production giữ **một instance cộng
backup liên tục** ([ADR-0020](../adr/0020-hardening-from-chaos.md)). Standby chỉ có ý nghĩa khi có node thứ hai, với một đĩa khác.

## Những gì còn dang dở

Để công bằng với người đọc:

- **Production chưa chạy thật.** Phase 9 đã có đủ manifest, script và runbook từng bước, và đã được tập dượt trọn vẹn trên kind.
  Các bước trên máy thật và trong dashboard Cloudflare thì vẫn đang chờ làm tay. Vì thế bài load test k6 nhắm vào production mới chỉ
  chạy thử trên kind (7.951 request, 0 lỗi).
- **Bảng inbox không được dọn tự động.** Nó sẽ lớn dần. Runbook có câu `DELETE` thủ công.
- **Chưa có metric consumer lag.** Hiện phải đọc bằng `rpk group describe`.
- **Khoảng 1/40.000 timeout lúc rollout** vẫn chưa rõ nguyên nhân (bài học 4).

## Nếu làm lại

- **Viết chaos test sớm hơn.** Hai bug ở trên tồn tại từ phase 1 và phase 4, nhưng tới phase 10 mới bị phát hiện. Một bài "xoá pod DB
  dưới tải" nên có ngay khi hệ thống chạy được trên Kubernetes.
- **Giữ nguyên thói quen "mỗi khẳng định đi kèm một lệnh tái hiện".** Nó buộc tôi đo thay vì đoán, và đã hai lần chứng minh trực giác
  của tôi sai: standby chậm hơn, và Valkey nhanh hơn nhưng không đáng để thành mặc định.
- **Giữ ADR.** Ghi lại vì sao chọn A mà không chọn B tốn mười phút, nhưng tiết kiệm hàng giờ khi phải quay lại nghi ngờ chính mình.

## Tự chạy thử

```bash
git clone https://github.com/huydevct/ticket-booking && cd ticket-booking
make up && make app-up && make demo    # rồi mở http://localhost:8000/docs
```

Chỉ cần Docker, `make` và `curl`. Muốn đọc sâu hơn thì bắt đầu từ [README](../../README.md),
[architecture.md](../architecture.md) và 20 [ADR](../adr/).
