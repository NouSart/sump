# reportverify（I-03 独立离线复核）

只读回执导出 + 账本外可信候选公钥 → 稳定、机读的分类结果。本模块是规格 §2.2–§2.4、§4.3 的**独立第二实现**：自带摘要对象构造、msgpack→类型保真标签树、公钥指纹与 Ed25519 验签，只复用共享 JCS 规范化工具 `protocol/jcs`。不 import `protocol/reportsig`、`session`、`reasoner`、`shell` 等服务；不读数据库、不访问网络、不写输入文件。

## 承诺边界

- 通过只证明：某把**账本外可信候选公钥**的持有者签署了 §2.2 的 32 字节摘要，且该摘要由回执原始列完整重建。它不证明报告内容真实，不把 L2 升为 L1，也不证明入站通道章。
- `provenance`、`inbound_witness_json` 是 session 的 L3 记录，不是发送方签名，不参与摘要重建；`phase`、`payload_hash` 是加工值，也不是摘要输入。
- 只对 `provenance="signed_verified"` 尝试已签核验。legacy / `unsigned_self_report` 永不通过；缺必要原始列或原始 Data BLOB 是「证据不全」，均不当作伪造。
- 候选公钥只来自调用者显式提供的账本外信任根。回执行里的 `signer_key_fp`、`inbound_witness_json`、任何内嵌公钥字段都不能授信；账本只存指纹不存公钥。

## CLI

```powershell
cd src/reportverify
go build -o reportverify.exe ./cmd/reportverify
.\reportverify.exe -export receipts.json -keys trusted-keys.json
```

- `-export <path>`：只读回执导出 JSON；传 `-` 表示从 stdin 读取。
- `-keys <path>`：账本外可信候选公钥 JSON（名册分发渠道、管理员离线保管的已认证公钥、或经批准的只读导出），必须显式给出。
- stdout：稳定的结果 JSON（`schema = sump.reportverify.result.v1`），含 `trusted_key_fingerprints`、逐条 `results` 与按 `class` 计数的 `summary`。
- 退出码：`0` 仅当导出非空且全部回执 `class="passed"`；`1` 存在任何未通过项或导出为空（空导出不得当作通过）；`2` 参数、读文件、schema、公钥文件错误（stdout 不输出部分结果）。
- 不写输入文件、不建库、不联网。

### 回执导出格式

导出方从 `report_receipts` 只读取出所需列；两个 BLOB 列用**十六进制文本**导出为 `sig_hex` 与 `data_hex`。

```json
{
  "schema": "sump.reportverify.export.v1",
  "receipts": [
    {
      "work": " work-原样 ",
      "call_id": "call-0001",
      "source_service": "shell",
      "report_id": "report-0001",
      "report_seq": 1,
      "provenance": "signed_verified",
      "source_kind": "owner_tool",
      "raw_phase": " Rejected ",
      "remote_item_id": " item-1 ",
      "final": true,
      "raw_text_sha256": "a18174fff73a785badc7ca554315679df0a1c15ea878e1e50d575c2c4f599847",
      "sig_alg": "ed25519",
      "sig_hex": "<64 字节原始签名的十六进制>",
      "signer_key_fp": "56475aa75463474c0285df5dbf2bcab73da651358839e9b77481b2eab107708c",
      "data_hex": "82a17a9201c3a161c40200ff"
    }
  ]
}
```

- `signed_verified` 的必要列：`work, call_id, source_kind, source_service, report_id, report_seq, remote_item_id, raw_phase, final, raw_text_sha256, sig_alg, sig_hex, signer_key_fp, data_hex`。缺任一列（键缺失或 `null`）→ `evidence_incomplete`。
- 指针语义：键缺失 / `null` = 该列未导出；`""` 是**存在**的空字符串（空 `raw_phase`、空 `remote_item_id` 合法）。对 `data_hex`，`""` 是存在的零长度 Data BLOB（按 §2.4 得 `"data": null` 与空字节串哈希）；只有列缺失/null 才是证据不全。`sig_hex: ""` 是存在但零长度的畸形签名，属 `invalid`。
- `raw_text_sha256` 必须是发送方原始全文哈希的 64 位小写十六进制；离线工具没有也不使用显示正文，不从截断后的消息文本重算。
- `data_hex`/`sig_hex` 十六进制可含大写字母；`signer_key_fp`、`raw_text_sha256` 必须是规范的 64 位小写十六进制。
- 兼容接收但**始终忽略**：`phase`、`payload_hash`、`inbound_witness_json` 及其他未知附加字段（包括回执里自带的任何公钥字段）。

### 可信候选公钥文件

```json
{
  "schema": "sump.reportverify.trusted_keys.v1",
  "keys": [
    {"label": "admin-offline-primary", "public_key_hex": "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"},
    {"label": "roster-card", "public_key_base64url": "A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg" }
  ]
}
```

- 每把钥匙必须且只能给出 `public_key_hex` 或 `public_key_base64url` 之一，解码结果必须是 32 字节原始 Ed25519 公钥。
- `public_key_base64url` 接受无填充或规范带填充的 base64url；不是对文本哈希。
- 指纹 = SHA-256(32 字节原始公钥) 的小写十六进制。候选集可为空，但此时所有已签回执只能是 `unknown`。
- 同一指纹重复出现只保留第一个标签。

## 分类（稳定字面值）

| class | reason | 含义 | 通过 |
| --- | --- | --- | --- |
| `passed` | `signature_verified` | `signed_verified` 且证据完整、匹配账本外可信候选、完整 Ed25519 Verify 成功 | 是 |
| `unsigned_or_legacy` | `legacy` | `provenance` 缺失/空/`legacy`（含旧行），即使行内带齐全且碰巧有效的签名列也直接未签名/历史 | 否 |
| `unsigned_or_legacy` | `unsigned_self_report` | `provenance="unsigned_self_report"`，永不进入已签核验 | 否 |
| `evidence_incomplete` | `evidence_incomplete` | 声称 `signed_verified` 但缺必要列或原始 Data BLOB；`missing_fields` 列出缺失项 | 否 |
| `unknown` | `key_changed_unverifiable` | 没有任何账本外可信候选公钥指纹与 `signer_key_fp` 相符（含空候选集）；不称伪造 | 否 |
| `invalid` | `signature_invalid` | 指纹相符并已重建摘要，但 `ed25519.Verify` 返回 false（改任一被签字段/指纹指向另一可信钥/签名坏） | 否 |
| `invalid` | `malformed_receipt` | 声称 `signed_verified` 但签名信封/哈希/角色/序号/UTF-8/msgpack Data 等存在且畸形 | 否 |
| `invalid` | `provenance_unsupported` | 未知 `provenance` 值，不当作已签 | 否 |

判定顺序：provenance 门 → 必要列存在性 → 行/信封形状 → 账本外候选指纹匹配 → 原始列重建摘要（含 Data 标签树）→ 完整 `ed25519.Verify`。`digest` 只在重建成功后给出（`passed`/`signature_invalid` 等）；`matched_key_fp`、`matched_key_label` 只在候选匹配后给出。

## 库入口

```go
receipts, err := reportverify.ParseExport(exportJSON)
root, err := reportverify.ParseTrustedKeys(keysJSON)
results := reportverify.VerifyAll(receipts, root) // 或 VerifyReceipt(receipt, root)
if results[0].Passed() { /* 来源与摘要在该可信钥下完整 */ }
```

独立底层函数也可单独调用并用于跨实现交叉校验：`KeyFingerprint`、`DecodeDataTag`、`DataWireSHA256`、`TextSHA256`、`ComputeDigest(DigestInput)`（固定 v1 域，返回 `BodySHA256/DataTag/DataWireSHA256/Canonical/Digest`）。`Receipt` 指针字段区分缺列与合法空值；构造 `Receipt` 请保证 `data_hex`/`sig_hex` 是原始字节的十六进制文本，`RawTextSHA256` 取回执 `raw_text_sha256` 原值。

## 自测与冻结向量交叉校验

测试直接读取 B2.1 冻结向量 `../protocol/reportsig/testdata/vectors.json`，并锁定其 SHA-256 为 `b8a141cd0ab12ad70f94acd55ccd6f31d28ff831e779ab73dac9007131526893`：逐条核对 keys、全部 data_vectors（标签树/线上哈希）、全部 digest_vectors（body/data_wire/tag/JCS 字节/摘要/14 键/字段变化矩阵）、全部 sign_vectors（摘要、Ed25519 签名逐字复现及离线验签）。另有 D06/D07/D09 正反例、缺列/空值语义、畸形输入、CLI 只读与退出码测试，以及生产面白名单/无 reportsig 依赖静态检查。

```powershell
cd src/reportverify
go test ./... -count=1
go test -race ./... -count=1
$env:GOWORK = 'off'; go build ./...; Remove-Item Env:GOWORK
gofmt -l .
```
