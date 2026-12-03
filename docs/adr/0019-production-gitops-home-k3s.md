# ADR-0019: Production trên k3s máy nhà — Argo CD (GitOps), Sealed Secrets, backup CNPG lên R2, Cloudflare Tunnel

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** huydevct

## Context

Phase 8 dừng ở chỗ release pipeline ghi image (tag + digest) vào `deploy/k8s/overlays/prod`, nhưng chưa có cluster nào đọc nó.
Phase 9 cần:

- Một production **miễn phí**: một máy ở nhà (31 GB RAM, cũng là máy desktop), internet nhà, không có IP tĩnh, không muốn mở port.
- Merge → vài phút sau prod cập nhật, **không** thao tác tay và CI **không** giữ quyền vào cluster (ADR-0018).
- Secret nằm được trong git công khai (repo public) mà vẫn an toàn.
- Mất máy thì dựng lại được từ những thứ nằm ngoài máy, và đo được mất bao lâu.

Hiện trạng máy (khảo sát chỉ đọc): đã có k3s v1.37.2 cài mặc định (ServiceLB + Traefik bật, API nghe mọi interface), nginx giữ port 80,
một `cloudflared.service` của việc khác đang chạy.

Ràng buộc từ chủ dự án: **mọi thứ trên Cloudflare làm tay theo docs**, không gọi API, không apply OpenTofu vào tài khoản thật.

## Options considered

### Đưa thay đổi vào cluster
- **Push từ CI** (`kubectl apply` trong GitHub Actions): ❌ CI cần kubeconfig admin và API server phải với tới được từ internet. Đã loại ở ADR-0018.
- **Flux**: ✅ nhẹ, thuần CRD. ❌ không có UI; người mới khó thấy cái gì đang lệch so với git.
- **Argo CD** (chọn): UI cho thấy diff/health/lịch sử, app-of-apps + ApplicationSet, sync wave. ❌ nặng hơn Flux (~5 pod) và phải tự che UI.

### Secret trong git
- **SOPS + age**: ✅ không cần controller, sửa được file đã mã hoá. ❌ cần plugin/KSOPS cho Argo CD; private key age phải có ở trong cluster.
- **External Secrets + secret manager**: ❌ thêm một dịch vụ trả phí hoặc tự host (Vault) — đi ngược "miễn phí, một máy".
- **Sealed Secrets** (chọn): mã hoá bằng public key của cluster, chỉ controller trong cluster giải mã. Argo CD áp dụng như mọi manifest.
  ❌ Gắn với **một** cluster: mất private key là mất mọi secret trong git → phải backup key (ngoài git) và tập restore.

### Backup PostgreSQL
- **`barmanObjectStore` trong `Cluster`**: ❌ đã deprecated từ CNPG 1.26; image `-minimal` không có barman.
- **`pg_dump` theo cron**: ❌ RPO = khoảng cách giữa hai lần dump; restore chậm; không có point-in-time.
- **Plugin barman-cloud** (chọn): WAL liên tục + base backup hằng ngày lên R2 (S3-compatible, free 10 GB, không phí egress). RPO ≤ 5 phút,
  khôi phục tới một thời điểm. ❌ cần cert-manager (plugin giao tiếp với operator qua mTLS).

### Expose ra internet
- **Port-forward trên router** + Let's Encrypt: ❌ lộ IP nhà, mở port 80/443 cho cả internet quét; IP động; nginx đang giữ 80.
- **Tailscale Funnel / ngrok**: ❌ giới hạn domain/băng thông ở gói free.
- **Cloudflare Tunnel** (chọn): `cloudflared` trong cluster **gọi ra** Cloudflare; không mở port nào; DNS, TLS, WAF, rate limit, Access
  ở edge. ❌ phụ thuộc Cloudflare; Cloudflare thấy plaintext (TLS kết thúc ở edge).

### Cloudflare bằng IaC hay bằng tay
ROADMAP dự định OpenTofu (Tunnel, DNS, Access, R2, state trên R2). Chủ dự án chọn **làm tay theo docs** để tự hiểu và giữ quyền kiểm
soát tài khoản thật. ✅ không có API token quyền rộng nào tồn tại; ❌ không tái tạo bằng một lệnh, dễ lệch (bù bằng runbook có bước
kiểm tra cho từng thao tác: [deployment.md › I3, I4, I7](../deployment.md#i-production-k3s-at-home-argo-cd-cloudflare-tunnel)).

## Decision

1. **Máy và k3s** (`deploy/k3s/`, chạy bằng `sudo`): không bao giờ sleep; ufw deny incoming (SSH chỉ từ LAN, cho phép mạng pod/service
   của k3s); k3s pin phiên bản với `disable: servicelb`, `secrets-encryption`, `system-reserved`/`kube-reserved` để desktop không bị
   cluster nuốt; kubeconfig chỉ root đọc, context riêng `k3s-home` (không lẫn với `kind-*`).
2. **Argo CD** cài một lần bằng `make argocd-bootstrap`, sau đó **tự quản lý chính nó** từ git. `root` (app of apps) nằm **ngoài**
   kustomization của Argo CD — nếu không, `root` chờ `argocd` healthy còn `argocd` chờ `root` (deadlock, gặp khi tập dượt). Mọi
   Application `automated: {prune, selfHeal}`, sync wave: Argo CD → namespaces → sealed-secrets + cert-manager → CNPG → plugin backup →
   phần còn lại. Health của `Application` (Lua) để wave thật sự chờ nhau; Ingress luôn Healthy (không có load balancer, cố ý).
3. **Workloads**: ApplicationSet sinh `data` (`deploy/k8s/data/prod`) và `services` (`deploy/k8s/overlays/prod`). Trong `services`:
   SealedSecret (wave -1) → Job migrate là hook `Sync` (1) → Deployment (2) → HPA (3). Patch nằm ở file riêng (`patches/`) vì
   `kustomize edit set image` của job promote format lại `kustomization.yaml` và xáo trộn comment.
4. **Secret**: `make seal-secrets` sinh JWT/khoá nội bộ/mật khẩu DB ngẫu nhiên (không in, không ghi plaintext), hỏi token
   Cloudflare/R2/Grafana, seal theo namespace. Private key của controller được export ra ngoài (`make sealed-secrets-key-backup`), cất
   offline, làm lại hằng tháng (controller thêm key mới mỗi 30 ngày).
5. **Backup**: plugin barman-cloud → R2 (`retentionPolicy: 14d`). `make pg-restore-test` khôi phục vào cluster tạm và so từng bảng.
   Disaster recovery là một kustomize **component** bật bằng một dòng: `pg` khởi tạo từ R2 và archive vào **thư mục mới** (`pg-r1`…), vì
   CNPG từ chối ghi đè lịch sử WAL của cluster khác — chính lịch sử dùng để khôi phục.
6. **Expose**: cloudflared 2 replica (+PDB) trong namespace `infra`, token từ SealedSecret; Traefik của k3s chuyển sang ClusterIP;
   `api.`/`ws.`/`argocd.` → Traefik → Ingress. `argocd.` sau Cloudflare Access (OTP qua e-mail) **và** login Argo CD. WAF chỉ cho các
   path của API, rate limit trên `/v1/auth/`.
7. **Quan sát**: OTel Collector (contrib) trong `infra` nhận trace OTLP và scrape metrics của pod, đẩy lên Grafana Cloud (free).

## Evidence

Tập dượt trên kind (cluster riêng `tb-rehearsal`, 2026-12-03). Repo phục vụ qua `git daemon`. SeaweedFS (S3) **chạy ngoài cluster**
thay R2. Bỏ cloudflared, traefik-config và otel-collector (chỉ có nghĩa trên k3s, và cần tài khoản thật). Các lỗi tìm ra và đã sửa:

| Lỗi | Sửa |
|---|---|
| `root` cùng kustomization với CRD của Argo CD → `no matches for kind "Application"` | apply 2 lần + chờ CRD `Established` |
| `root` chờ `argocd`, `argocd` chờ `root` → treo vĩnh viễn | `root.yaml` tách khỏi `bootstrap/` |
| Ingress không có địa chỉ LB → app *Progressing* mãi | health override cho Ingress |
| HPA tạo trước Deployment → *Degraded* → sync fail trước wave 2 | HPA wave 3 |
| `kustomize edit set image` làm xáo comment của patch | patch tách ra `patches/*.yaml` |
| Component chạy **trước** patch của kustomization cha → không patch được `plugins` | backup thành component đứng trước `disaster-recovery` |

Số đo:

- **Restore test**: 54–55 s, mọi bảng khớp (2000 ghế, 11 + 6 bảng).
- **Dựng lại sau khi mất cluster**:
  - Cluster mới, key Sealed Secrets lấy từ backup, bật component DR → mọi Application *Synced/Healthy*: **7 phút 51 giây**.
  - DB về đủ, kể cả một dòng ghi **sau** base backup cuối (chỉ có trong WAL).
  - Cluster mới archive vào `pg-r1`; `pg` cũ còn nguyên.
- **CD**: commit giống job promote → pod mới chạy xong sau **3 phút 32 giây**, không thao tác tay (poll 2 phút).
- `make lint-k8s`: kubeconform `-strict` hợp lệ trên 12 kustomization, 230 resource (chỉ skip object CustomResourceDefinition: không có schema công khai cho kind đó).

**Chưa kiểm chứng:**

- Trên k3s thật: cloudflared, Traefik ClusterIP, ufw cùng k3s, Cloudflare Access/WAF.
- R2 thật: checksum headers đã đặt `when_required` cho tương thích R2.
- Grafana Cloud.

Đó là các bước I1–I8 của runbook, bạn làm.

## Consequences

- ✅ Production = trạng thái của `main`. Rollback = `git revert`. Sửa tay trong cluster bị Argo CD trả lại.
- ✅ Không port nào mở ở nhà; IP nhà không lộ; CI không có credential của cluster.
- ✅ Dựng lại toàn bộ chỉ cần: git + R2 + một file key trong password manager.
- ❌ Một node, một ổ, một đường internet: hỏng phần cứng = downtime tới khi dựng lại (~1 giờ gồm cài OS).
- ❌ Phụ thuộc Cloudflare (DNS, TLS, tunnel, R2), và Cloudflare thấy plaintext ở edge.
- ❌ Cấu hình Cloudflare nằm trong tài khoản, không nằm trong git. Lệch được thì chỉ phát hiện bằng các bước kiểm tra của runbook.
- ❌ Hai thứ phải nhớ làm hằng tháng: backup key Sealed Secrets, chạy restore test.
- Xem lại khi:
  - Có máy thứ hai: HA, CNPG standby.
  - Muốn tái tạo Cloudflare bằng một lệnh: OpenTofu với token phạm vi hẹp, state trên R2.
  - Secret cần chia sẻ giữa nhiều cluster: SOPS hoặc External Secrets.
