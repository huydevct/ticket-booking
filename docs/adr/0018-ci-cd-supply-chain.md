# ADR-0018: CI/CD — GitHub Actions mỏng gọi `make`, image ký keyless, promote bằng commit GitOps

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** huydevct

## Context

Tới Phase 7, mọi kiểm tra chạy tay (`make check`, `make k8s-validate`…) và image chỉ nằm trong kind. Phase 8 cần:

- PR **đỏ** khi lint/test/lỗ hổng fail, và không merge được khi đỏ.
- Merge vào `main` tự tạo image **đã ký**, truy được về commit, kèm danh sách thành phần (SBOM).
- Phase 9 sẽ deploy lên cluster ở nhà. Câu hỏi là ai đẩy thay đổi vào cluster, và bằng quyền gì.
- Chính pipeline cũng là bề mặt tấn công: action bên thứ ba, token, secret.

## Options considered

### Kiểm tra định nghĩa ở đâu
- **Viết thẳng trong YAML** (dùng action cho từng tool): ✅ ít file. ❌ không chạy lại được ở local, khoá vào GitHub, mỗi action thêm một
  dependency bên thứ ba.
- **Workflow mỏng gọi `make`** (chọn): ✅ `make ci` = đúng những gì PR chạy, cùng phiên bản tool (pin trong Makefile, cài vào `./bin`);
  YAML chỉ còn lo matrix, cache, quyền. ❌ phải tự cài tool (có cache).

### Path filter
- **`dorny/paths-filter`**: ✅ phổ biến. ❌ thêm action bên thứ ba có quyền đọc repo; không hiểu quan hệ phụ thuộc giữa module.
- **Script trong repo** (`.github/scripts/changes.sh`, chọn): đọc `go.work` + `go.mod` để thêm **mọi module phụ thuộc** (đổi `pkg` → test
  lại mọi service); đổi chính build (Makefile, workflow, go.work) → chạy tất cả. Test được ở local.

### Required check với matrix động
Tên job matrix phụ thuộc giá trị matrix, job bị skip thì không báo trạng thái → không thể bắt buộc trực tiếp. Chọn **một job tổng
`ci-ok`** (`if: always()`, fail nếu job nào không phải success/skipped) làm check duy nhất được yêu cầu.

### Ký image
- **cosign với key tự quản**: ❌ private key phải lưu, xoay vòng, có thể lộ.
- **cosign keyless** (chọn): token OIDC của job chứng minh danh tính "workflow `release.yml` trên `refs/heads/main` của repo này";
  Fulcio cấp chứng chỉ 10 phút, chữ ký ghi vào log công khai Rekor. Không có key để lộ. Người kiểm tra xác minh đúng danh tính đó.

### Đưa phiên bản mới vào production
- **Push** (CI giữ kubeconfig, `kubectl apply`): ❌ CI thành chìa khoá vào cluster. Lộ token CI (hay một action bị chiếm) là có quyền
  admin cluster. Cluster ở nhà cũng phải mở API ra internet.
- **Pull / GitOps** (chọn, hoàn tất ở Phase 9): CI chỉ ghi trạng thái mong muốn vào git (`overlays/prod`: tag = git SHA + digest);
  Argo CD trong cluster tự kéo về. CI không có credential nào của cluster.

### CI ghi commit vào `main` (đã bị ruleset bảo vệ) bằng cách nào
- `GITHUB_TOKEN`: không bypass được ruleset "bắt buộc PR". PR do `GITHUB_TOKEN` mở thì không kích hoạt workflow, nên check bắt buộc không
  bao giờ chạy.
- **GitHub App**: ✅ chuẩn cho tổ chức. ❌ phải tạo và quản lý app cho một repo cá nhân.
- **Deploy key có quyền ghi** (chọn): ruleset cho phép đúng loại actor "Deploy keys" bypass. Private key là **secret của environment
  `prod`**, nên chỉ job đã được duyệt mới đọc được.

## Decision

1. `ci.yml` (PR + push main):
   - `changes` chọn module/service;
   - `go` theo từng module: golangci-lint, `mod-check`, `go test -race -coverprofile`, govulncheck;
   - `proto`: buf lint, kiểm tra code sinh ra đã cập nhật, `buf breaking` so với `main`;
   - `image` theo từng service: build không push, Trivy chặn HIGH/CRITICAL đã có bản vá;
   - `static`: hadolint, kubeconform `-strict` (kèm schema CRD), actionlint + shellcheck;
   - `ci-ok` tổng hợp.
2. `release.yml` (sau khi `ci` xanh trên một lần push vào main — trigger `workflow_run`, build đúng `head_sha` mà CI đã kiểm):
   - Build service thay đổi **so với commit production đang chạy**, không so với lần push trước.
   - Push `ghcr.io/<owner>/<repo>/<svc>:<git sha>`, tạo SBOM bằng syft, `cosign sign` + `cosign attest` theo **digest**.
   - Job `promote` (environment `prod`, cần người duyệt): `cosign verify` đúng danh tính workflow → `kustomize edit set image` (tag + digest)
     → commit `[skip ci]` bằng deploy key. Không bao giờ promote lùi.
3. Vệ sinh pipeline:
   - `permissions: {}` ở đầu file, từng job xin quyền tối thiểu; `persist-credentials: false` khi không cần push.
   - Mọi action pin theo **commit SHA**, Dependabot cập nhật hàng tuần.
   - Cache: Go modules/build (setup-go), `./bin` theo hash Makefile, layer Docker (`type=gha`), DB Trivy theo ngày.
4. Cài đặt repo bằng script (`.github/setup/github-setup.sh`, chạy một lần):
   - `GITHUB_TOKEN` mặc định chỉ đọc;
   - environment `prod` có required reviewer;
   - deploy key và secret `DEPLOY_KEY`;
   - ruleset `main` theo `MODE` (xem phần cập nhật bên dưới): `direct` (mặc định) hoặc `pr`.

## Evidence

- `make ci` ở local chạy đủ: lint 0 issue; govulncheck không có lỗ hổng gọi tới được ở 8 module; test xanh, coverage 69–77% ở các
  service; kubeconform hợp lệ 107 resource (kể cả CRD CNPG); 3 image Trivy sạch; actionlint + shellcheck sạch.
- **Kiểm tra cổng** — cố tình làm hỏng trong worktree tạm, từng cổng đều đỏ:

  | Cổng | Lỗi cài vào | Kết quả |
  |---|---|---|
  | lint | biến không dùng | đỏ |
  | test | `t.Fatal` | đỏ |
  | govulncheck | `x/text` v0.3.5 + gọi `language.Parse` | đỏ — **sau khi** chuyển sang `GOWORK=off` |
  | mod-check | `go.mod` không tidy | đỏ |
  | buf breaking | đổi tên field | đỏ |
  | Trivy | `alpine:3.10` | đỏ |
  | kubeconform | `readinesProbe`, `instances: "one"` | đỏ |

- **Phát hiện nhờ kiểm tra cổng:** govulncheck trong chế độ workspace **không** thấy lỗ hổng. Workspace chọn phiên bản cao nhất mà bất
  kỳ module nào yêu cầu, trong khi Dockerfile build mỗi service với `go.mod` của riêng nó. Vì vậy `vuln` và `mod-check` chạy với
  `GOWORK=off` để kiểm tra đúng thứ được ship. Cũng nhờ đó thấy `gen/go` đang pin `x/net` v0.60 có 2 lỗ hổng (không gọi tới) → nâng lên
  v0.62.
- Script chọn service để release được mô phỏng trong worktree:
  - Lần release bị huỷ (đổi `payment`) được lần sau gom vào cùng `realtime`.
  - Đổi `pkg` → build cả 3 service.
  - Lần chạy cũ không ghi đè prod mới hơn.
- **Chưa kiểm chứng được ở local:** chạy thật trên GitHub (OIDC, GHCR, environment, ruleset). Đó là bước H1 trong
  [deployment.md](../deployment.md#h1-one-time-setup), bạn làm lần đầu.

## Consequences

- ✅ Một lệnh local tái hiện CI. Đổi nhà cung cấp CI chỉ phải viết lại YAML.
- ✅ Image nào trong production cũng truy được về commit, workflow tạo ra nó và danh sách thành phần; xác minh được bằng `cosign verify`.
- ✅ CI không giữ quyền gì vào cluster.
- Tuỳ `MODE`: `pr` → không ai push thẳng vào `main` được (kể cả admin). `direct` → push thẳng được, nhưng `main` có thể có commit đỏ
  (không bao giờ được release).
- ❌ Mỗi lần release cần một cú bấm duyệt. Đó là chủ đích, nhưng quên duyệt thì prod đứng yên (lần sau sẽ gom lại).
- ❌ Ký keyless phụ thuộc hạ tầng Sigstore công khai, và tên repo/workflow xuất hiện trong log công khai Rekor.
- ❌ Dependabot cho Go workspace nhiều module có thể tạo PR cần sửa tay (`make tidy`).
- Xem lại khi: có nhiều người đóng góp (thêm required approvals, CODEOWNERS), hoặc chuyển sang tổ chức GitHub (dùng GitHub App thay deploy
  key).

## Cập nhật 2026-12-03 — hai chế độ bảo vệ `main`

Yêu cầu: vẫn push thẳng vào `main` nhưng CI vẫn chạy. Chỉ bỏ ruleset "bắt buộc PR" thì để lại hai lỗ hổng:

1. `release.yml` chạy khi **push**, song song với CI → commit đỏ vẫn được build, ký và chờ duyệt lên prod.
2. CI trên `main` so với **lần push trước** → push 1 làm hỏng `booking` (đỏ), push 2 chỉ sửa `realtime` → CI chỉ test `realtime`, xanh →
   release build `booking` đang hỏng (vì `booking` khác commit prod).

Quyết định:

- Release chuyển sang `workflow_run` của `ci`: chỉ chạy khi CI của **một lần push vào main của chính repo** thành công, và build đúng
  `workflow_run.head_sha` (không phải `github.sha`, là đầu `main` hiện tại, có thể chưa được test). Có lợi cho cả chế độ PR: merge
  commit được kiểm lại trên `main` trước khi release.
- CI trên `main` so với **commit gần nhất có CI xanh** (tra qua Actions API), không phải lần push trước.
- Ruleset tách hai file, script chọn bằng `MODE`:
  - `direct` (mặc định, `ruleset-main-direct.json`): chỉ cấm force-push và xoá `main`; CI chặn **release** chứ không chặn push.
  - `pr` (`ruleset-main.json`, giữ nguyên như trước): bắt buộc PR + `ci-ok`; CI chặn **merge**.
- Không nhân đôi workflow theo chế độ: hai thay đổi trên đúng cho cả hai, nên đổi chế độ chỉ là chạy lại script với `MODE` khác.

Đánh đổi của `direct`: `main` có thể tạm thời đỏ (sửa bằng push tiếp hoặc `git revert`), và không có bước review trước khi code vào
`main`. Chấp nhận được với dự án một người: cổng duyệt `prod` vẫn còn, và commit đỏ không bao giờ được release.
