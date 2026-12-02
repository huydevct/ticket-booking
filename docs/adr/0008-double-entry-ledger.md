# ADR-0008: Sổ cái kế toán kép (double-entry ledger), số dư luôn tính từ bút toán

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Payment phải trả lời được: đã thu bao nhiêu, đang giữ bao nhiêu ở bank, đã hoàn bao nhiêu. Câu trả lời phải đúng cả khi có retry, crash hay lỗi giữa chừng.
Ngoài ra phải giải thích được **mọi** con số: con số này đến từ đâu, lúc nào.

## Options considered

### Option A — Cột `balance` cập nhật bằng `UPDATE ... SET balance = balance + x`
- ✅ Đọc số dư O(1).
- ❌ Mất lịch sử: số dư sai thì không biết sai từ đâu. Hai `UPDATE` không nằm cùng transaction thì tiền "biến mất".
- ❌ Hàng `balance` của tài khoản nóng (`bank_clearing`) bị khoá ở mọi giao dịch → nút cổ chai.

### Option B — Bảng `payments` là đủ (tổng `amount` theo trạng thái)
- ✅ Đơn giản.
- ❌ Không biểu diễn được tiền di chuyển giữa các tài khoản (phí, hoàn tiền một phần, chia doanh thu sau này). Không có bất biến kiểm tra chéo.

### Option C — Ledger kép: `ledger_accounts`, `ledger_transactions`, `ledger_entries`
Mỗi lần tiền di chuyển là một transaction gồm ≥ 2 entry có tổng = 0. Số dư = `SUM(entries)`.
- ✅ Bất biến kiểm tra được: mỗi transaction tổng = 0, cả ledger tổng = 0. Sai một chỗ là thấy ngay.
- ✅ Lịch sử đầy đủ, chỉ ghi thêm. Sửa sai bằng bút toán đảo, không sửa quá khứ.
- ❌ Đọc số dư phải `SUM`. Khi dữ liệu lớn cần snapshot định kỳ (balance checkpoint). Chưa cần ở quy mô này.

## Decision

Chọn **Option C**, với các quy tắc **do database cưỡng chế**, không chỉ do code:

| Quy tắc | Cơ chế trong Postgres |
|---|---|
| Mỗi transaction có ≥ 2 entry, tổng = 0 | `CONSTRAINT TRIGGER ... DEFERRABLE INITIALLY DEFERRED` trên cả `ledger_transactions` và `ledger_entries`: kiểm tra lúc **COMMIT**, khi đã thấy đủ mọi entry |
| Không trộn tiền tệ | FK ghép `(transaction_id, currency)` và `(account_id, currency)`. Entry VND không thể nằm trong transaction USD hay tài khoản USD |
| Chỉ ghi thêm | Trigger `BEFORE UPDATE OR DELETE` ném lỗi `restrict_violation` |
| Mỗi payment chỉ được ghi charge 1 lần và refund 1 lần | `UNIQUE (payment_id, kind)` |
| Không lưu số dư | View `ledger_account_balances` = `SUM(amount)` theo tài khoản |

Quy ước dấu: **debit > 0, credit < 0**. Hệ thống tài khoản tối thiểu (mỗi loại tiền một bộ):

| Bút toán | `bank_clearing` (asset) | `ticket_sales` (revenue) |
|---|---|---|
| Charge thành công | +amount | −amount |
| Refund | −amount | +amount |

Code domain (`LedgerTransaction.Validate`) kiểm tra trước để báo lỗi sớm và rõ. Database kiểm tra lại để không bug nào lọt được.

Tài khoản được tạo khi dùng lần đầu, bằng `INSERT ... ON CONFLICT DO NOTHING` rồi `SELECT`.
Không dùng `DO UPDATE` no-op để lấy `RETURNING id`, vì cách đó **khoá hàng tài khoản** tới khi transaction kết thúc. Mọi charge đều chạm `bank_clearing`, nên toàn bộ charge sẽ bị xếp hàng.

## Consequences

- ✅ Kiểm tra "số dư luôn tính lại đúng từ ledger":
  - Job đối soát so `bank_clearing` với tổng các payment `succeeded` và kiểm tra cả ledger tổng = 0.
  - Test hỗn loạn (`TestLedgerStaysConsistentUnderChaos`) so `bank_clearing` với số tiền bank thực sự đang giữ.
- ✅ Test DB (`TestLedgerConstraints`) chứng minh các trường hợp sau đều bị từ chối, kể cả khi ghi bằng SQL thô:
  - transaction lệch, transaction không có entry, transaction chỉ có 1 entry;
  - entry khác tiền tệ;
  - `UPDATE`/`DELETE` vào ledger.
- ❌ `TRUNCATE` không kích hoạt trigger theo hàng. Test dùng nó để dọn DB; production cần chặn bằng phân quyền (role ứng dụng không có quyền `TRUNCATE`).
- ❌ Đọc số dư là `SUM` trên toàn bảng entry theo tài khoản. Khi lớn sẽ cần snapshot số dư theo kỳ, với ledger vẫn là nguồn sự thật.
