package store

// 记忆中心 v2 的 schema 与版本闸门（S-001 §4 / §11）。
//
// 版本策略是「不迁移、重置」：库文件里的 user_version 必须等于 SchemaVersion。
// 旧库（user_version=0 且已有表）一律拒绝启动，而且判断必须在**任何 DDL 之前**完成——
// 否则一次失败的启动就会把旧库改成既不是旧格式、也不是新格式的样子（§11.1）。
// 拒绝只提示删库或改名备份，不自动删、不自动改。
//
// P1 带 v2 的落库事实：store/report 回执、call 账本、会话内序号计数器；
// P2 加 context 快照与触发态（context_snapshots / trigger_states）。
// M2 S1a 只做加法：trigger_states 补 claim_id / lease_until（认领围栏），
// 新表 deliveries（交付意图）与 step_calls（(work, trigger, index) 开账去重）。
// M2 S1c-2 再做加法：trigger_states 补 redispatch_count（对账补派发计数）。
// 版本策略沿用本模块惯例：SchemaVersion 不变，新库建表带新列、老库走 migrate 幂等补列，
// 存量数据直接可用（ bump 版本会把既有库判成「旧库」拒启，违反只增不改）。
// work_context_grants / image_index（D7）不在 P1–P5 内——没有消费者的表只会成为第二份真相。
// 批 B（S-01～S-11）：report_receipts 只加原始值、签名与目击列（旧行读为 legacy，不回填），
// 新增隔离审计 report_admission_unknown 与限额桶，以及仅建表的 local_judgments。

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SchemaVersion 是会话库当前的数据格式版本。
// 表结构一变就要 +1；版本不等于它时只允许「新库」或「同版本幂等增量迁移」，其余拒绝。
const SchemaVersion = 1

// ErrSchemaVersionMismatch 是版本闸门的哨兵错误，用 errors.Is 判定。
var ErrSchemaVersionMismatch = errors.New("schema 版本不匹配")

// SchemaVersionMismatchError 带上路径与两个版本号，错误信息直接给人看。
type SchemaVersionMismatchError struct {
	Path     string // 出问题的库文件路径
	Current  int    // 库里记录的版本（PRAGMA user_version）
	Expected int    // 本程序期望的版本
}

func (e *SchemaVersionMismatchError) Error() string {
	return fmt.Sprintf("会话库 %s 的 schema 版本不匹配：当前版本 %d，期望版本 %d；"+
		"需删除 data/memory.db 与 data/experience.db 后重启（可先改名备份再重建，不会自动删除）",
		e.Path, e.Current, e.Expected)
}

// Is 让 errors.Is(err, ErrSchemaVersionMismatch) 成立（版本过高也走同一个闸门）。
func (e *SchemaVersionMismatchError) Is(target error) bool {
	return target == ErrSchemaVersionMismatch
}

// schemaState 是只读预检得到的库状态。
type schemaState struct {
	exists    bool // 库文件是否存在
	version   int  // PRAGMA user_version
	hasTables bool // sqlite_master 里是否已有用户表
}

// CheckPath 只做 os.Stat + 只读读取 user_version，不建表、不写库。
// 给 main 的启动预检用（S-001 §11.1）：文件不存在返回 (false, 0, nil)，
// 存在则返回真实版本号，供调用方决定「新库 / 版本一致 / 拒绝启动」。
func CheckPath(path string) (exists bool, version int, err error) {
	if _, statErr := os.Stat(path); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, 0, nil
		}
		return false, 0, fmt.Errorf("检查会话库 %s: %w", path, statErr)
	}
	db, err := openReadOnly(path)
	if err != nil {
		return true, 0, err
	}
	defer func() { _ = db.Close() }()
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return true, 0, fmt.Errorf("读取会话库 %s 的 schema 版本: %w", path, err)
	}
	return true, version, nil
}

// inspectSchema 是 Open 的预检：文件不存在 / 版本 / 是否已有表，全部只读完成。
func inspectSchema(path string) (schemaState, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return schemaState{}, nil
		}
		return schemaState{}, fmt.Errorf("检查会话库 %s: %w", path, err)
	}
	db, err := openReadOnly(path)
	if err != nil {
		return schemaState{}, err
	}
	defer func() { _ = db.Close() }()

	state := schemaState{exists: true}
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&state.version); err != nil {
		return schemaState{}, fmt.Errorf("读取会话库 %s 的 schema 版本: %w", path, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&n); err != nil {
		return schemaState{}, fmt.Errorf("读取会话库 %s 的表清单: %w", path, err)
	}
	state.hasTables = n > 0
	return state, nil
}

// allowWrite 判定这份库能不能写：
//   - 不存在 = 新库，允许；
//   - user_version == SchemaVersion = 同版本，允许（建表语句全是 IF NOT EXISTS，幂等）；
//   - user_version == 0 且库里没有任何表 = 空文件，允许按新库处理；
//   - 其余（0 但已有表 = 旧库；或版本号更高）一律拒绝。
func allowWrite(state schemaState) bool {
	if !state.exists {
		return true
	}
	if state.version == SchemaVersion {
		return true
	}
	return state.version == 0 && !state.hasTables
}

// openReadOnly 以只读方式打开库（file: URI + mode=ro），绝不会创建文件或写库。
// 调用方负责 Close。mode=ro 下 SQLite 会直接拒绝任何写语句，是比「只读事务」更硬的保证。
func openReadOnly(path string) (*sql.DB, error) {
	// filepath.ToSlash 让 Windows 的 `C:\a\b.db` 变成 URI 路径 `C:/a/b.db`。
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		return nil, fmt.Errorf("只读打开会话库 %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("只读打开会话库 %s: %w", path, err)
	}
	return db, nil
}

// applySchema 在单个事务里建表 / 补表，并写入 user_version。
// 表定义全是 IF NOT EXISTS，所以对同版本的库是幂等的增量迁移；
// 对新库则是「建表 + 写版本」同一事务（§11.1 第 5 条——不能出现建了一半、版本没写的库）。
func applySchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开始 schema 事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, part := range []struct {
		name string
		ddl  string
	}{
		{"会话库基础表", schema},
		{"work 账本", workSchema},
		{"A2A 队列", a2aSchema},
		{"记忆中心 v2", v2Schema},
	} {
		if _, err := tx.Exec(part.ddl); err != nil {
			return fmt.Errorf("建表失败（%s）: %w", part.name, err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		return fmt.Errorf("写入 schema 版本 %d: %w", SchemaVersion, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 schema 事务: %w", err)
	}
	return nil
}

// v2Schema 是 P1 需要的 v2 表（S-001 §4.3 / §4.5 / §4.7）。
// 只做加法：既有表的新列在 migrate 里用 PRAGMA table_info 判断后补，不在这里 ALTER。
const v2Schema = `
CREATE TABLE IF NOT EXISTS store_receipts (
  work           TEXT NOT NULL,
  client_item_id TEXT NOT NULL,
  payload_hash   TEXT NOT NULL,
  item_id        TEXT NOT NULL,
  created_at     TEXT NOT NULL,
  PRIMARY KEY (work, client_item_id)
);
CREATE TABLE IF NOT EXISTS report_receipts (
  work           TEXT NOT NULL,
  source_service TEXT NOT NULL,
  report_id      TEXT NOT NULL,
  payload_hash   TEXT NOT NULL,
  item_id        TEXT NOT NULL,
  call_id        TEXT NOT NULL,
  report_seq     INTEGER NOT NULL,
  phase          TEXT NOT NULL DEFAULT '',
  final          INTEGER NOT NULL DEFAULT 0,
  data           BLOB,
  created_at     TEXT NOT NULL,
  provenance     TEXT NOT NULL DEFAULT 'legacy',
  source_kind    TEXT NOT NULL DEFAULT '',
  raw_phase      TEXT NOT NULL DEFAULT '',
  remote_item_id TEXT NOT NULL DEFAULT '',
  raw_text_sha256 TEXT NOT NULL DEFAULT '',
  sig_alg        TEXT NOT NULL DEFAULT '',
  sig            BLOB NULL,
  signer_key_fp  TEXT NOT NULL DEFAULT '',
  inbound_witness_json TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (work, source_service, report_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_report_seq
  ON report_receipts(work, source_service, call_id, report_seq);
CREATE TABLE IF NOT EXISTS report_admission_unknown (
  unknown_key        TEXT NOT NULL UNIQUE,
  attempt_id         TEXT NOT NULL,
  first_seen_at      TEXT NOT NULL,
  auth_mode          TEXT NOT NULL DEFAULT '',
  authenticated      INTEGER NOT NULL DEFAULT 0,
  peer_id            TEXT NOT NULL DEFAULT '',
  claimed_id         TEXT NOT NULL DEFAULT '',
  method             TEXT NOT NULL DEFAULT '',
  frame_id           TEXT NOT NULL DEFAULT '',
  stamp_work_id      TEXT NOT NULL DEFAULT '',
  stamp_call_id      TEXT NOT NULL DEFAULT '',
  work               TEXT NOT NULL,
  call_id            TEXT NOT NULL DEFAULT '',
  source_kind        TEXT NOT NULL DEFAULT '',
  source_service     TEXT NOT NULL,
  report_id          TEXT NOT NULL,
  report_seq         INTEGER NOT NULL DEFAULT 0,
  remote_item_id     TEXT NOT NULL DEFAULT '',
  raw_phase          TEXT NOT NULL DEFAULT '',
  final              INTEGER NOT NULL DEFAULT 0,
  raw_text_sha256    TEXT NOT NULL DEFAULT '',
  data_wire_sha256   TEXT NOT NULL DEFAULT '',
  data               BLOB,
  sig                BLOB,
  claimed_fp         TEXT NOT NULL DEFAULT '',
  roster_fp          TEXT NOT NULL DEFAULT '',
  reason             TEXT NOT NULL,
  class              TEXT NOT NULL DEFAULT 'unknown'
);
CREATE TABLE IF NOT EXISTS report_admission_unknown_buckets (
  work           TEXT NOT NULL,
  source_service TEXT NOT NULL,
  window_start   INTEGER NOT NULL,
  count          INTEGER NOT NULL DEFAULT 0,
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (work, source_service, window_start)
);
CREATE TABLE IF NOT EXISTS local_judgments (
  judgment_id        TEXT PRIMARY KEY,
  idempotency_key    TEXT NOT NULL UNIQUE,
  work               TEXT NOT NULL,
  call_id            TEXT,
  kind               TEXT NOT NULL,
  producer           TEXT NOT NULL DEFAULT 'session',
  policy_key         TEXT NOT NULL DEFAULT '',
  policy_value       TEXT NOT NULL DEFAULT '',
  basis_json         TEXT NOT NULL DEFAULT '',
  uncertainty        TEXT NOT NULL DEFAULT '',
  recommended_action TEXT NOT NULL DEFAULT '',
  revises_id         TEXT,
  created_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_local_judgments_work
  ON local_judgments(work, judgment_id);
CREATE INDEX IF NOT EXISTS idx_local_judgments_call
  ON local_judgments(work, call_id, kind);
CREATE TABLE IF NOT EXISTS context_snapshots (
  snapshot_id  TEXT PRIMARY KEY,
  work         TEXT NOT NULL,
  trigger_kind TEXT NOT NULL,
  trigger_item TEXT NOT NULL,
  payload      BLOB NOT NULL,
  schema       TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  UNIQUE(work, trigger_kind, trigger_item)
);
CREATE TABLE IF NOT EXISTS trigger_states (
  work         TEXT NOT NULL,
  trigger_kind TEXT NOT NULL,
  trigger_item TEXT NOT NULL,
  state        TEXT NOT NULL,
  snapshot_id  TEXT,
  completed_at TEXT,
  claim_id     TEXT NOT NULL DEFAULT '',
  lease_until  TEXT NOT NULL DEFAULT '',
  redispatch_count INTEGER NOT NULL DEFAULT 0,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  PRIMARY KEY (work, trigger_kind, trigger_item)
);
CREATE TABLE IF NOT EXISTS deliveries (
  deliver_id   TEXT PRIMARY KEY,
  work         TEXT NOT NULL,
  trigger_kind TEXT NOT NULL,
  trigger_item TEXT NOT NULL,
  payload      BLOB NOT NULL,
  state        TEXT NOT NULL DEFAULT 'pending',
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  UNIQUE(work, trigger_kind, trigger_item)
);
CREATE TABLE IF NOT EXISTS step_calls (
  work         TEXT NOT NULL,
  trigger_kind TEXT NOT NULL,
  trigger_item TEXT NOT NULL,
  call_index   INTEGER NOT NULL,
  call_id      TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  PRIMARY KEY (work, trigger_kind, trigger_item, call_index)
);
CREATE INDEX IF NOT EXISTS idx_step_calls_call
  ON step_calls(work, call_id);
CREATE TABLE IF NOT EXISTS step_a2a (
  work         TEXT NOT NULL,
  trigger_kind TEXT NOT NULL,
  trigger_item TEXT NOT NULL,
  message_id   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  PRIMARY KEY (work, trigger_kind, trigger_item, message_id)
);
CREATE TABLE IF NOT EXISTS calls (
  id                  TEXT PRIMARY KEY,
  work                TEXT NOT NULL,
  service             TEXT NOT NULL,
  action              TEXT NOT NULL DEFAULT '',
  mode                TEXT NOT NULL DEFAULT 'once',
  pausable            INTEGER NOT NULL DEFAULT 0,
  ttl_ms              INTEGER NOT NULL DEFAULT 0,
  exec_deadline_ms    INTEGER NOT NULL DEFAULT 0,
  remote_item_id      TEXT,
  observe_state       TEXT NOT NULL DEFAULT 'waiting',
  exec_state          TEXT NOT NULL DEFAULT 'created',
  phase               TEXT,
  reason              TEXT NOT NULL DEFAULT '',
  result_ref          TEXT NOT NULL DEFAULT '',
  remote_may_continue INTEGER NOT NULL DEFAULT 0,
  wake                TEXT NOT NULL DEFAULT 'each',
  sync                INTEGER NOT NULL DEFAULT 0,
  redispatch_until_ms INTEGER,
  input               BLOB,
  created_at          TEXT NOT NULL,
  updated_at          TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_calls_remote
  ON calls(service, work, remote_item_id) WHERE remote_item_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_calls_owner_handle
  ON calls(service, remote_item_id) WHERE remote_item_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS call_controls (
  control_id TEXT PRIMARY KEY,
  call_id    TEXT NOT NULL,
  work       TEXT NOT NULL DEFAULT '',
  op         TEXT NOT NULL,
  ttl_ms     INTEGER NOT NULL DEFAULT 0,
  observe    TEXT NOT NULL DEFAULT '',
  exec       TEXT NOT NULL DEFAULT '',
  reason     TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_control_cancel ON call_controls(call_id, work) WHERE op = 'cancel';
CREATE TABLE IF NOT EXISTS seq_counters (
  conversation_id TEXT PRIMARY KEY,
  last_seq        INTEGER NOT NULL DEFAULT 0
);
`
