package billing

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// mmIsUnique 判断是否唯一约束冲突（SQLSTATE 23505）。不靠错误文本：数据库的提示语言可能是中文。
func mmIsUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// MiniMax 账单模块的存储层。新表统一 mm_ 前缀，沿用本项目「每次 sql.Open(pgx)」与
// 「启动时 EnsureXxxSchema 幂等建表」的做法，不引入迁移框架。
//
// 金额列统一 NUMERIC(20,6)；Key ID 列统一 TEXT（19 位数字，绝不转数值）。

const (
	MMSeriesUnclassified = "未分类"

	MMOwnerOfficial = "official"
	MMOwnerCustomer = "customer"

	MMScopeModel   = "model"
	MMScopeSeries  = "series"
	MMScopeDefault = "default"
)

func mmOpen(cfg PGConfig) (*sql.DB, error) {
	db, err := sql.Open("pgx", cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("连接 PostgreSQL 失败: %w", err)
	}
	return db, nil
}

// EnsureMMSchema 建 MiniMax 账单的全部表（幂等）。
func EnsureMMSchema(cfg PGConfig) error {
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS mm_series (
			code TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			sort INT NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS mm_model (
			model_name TEXT PRIMARY KEY,
			series_code TEXT NOT NULL DEFAULT '` + MMSeriesUnclassified + `' REFERENCES mm_series(code),
			unit_type TEXT NOT NULL DEFAULT 'token' CHECK (unit_type IN ('token','char','call','video')),
			status TEXT NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE TABLE IF NOT EXISTS mm_customer (
			id BIGSERIAL PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			currency TEXT NOT NULL DEFAULT '',
			fx_rate NUMERIC(20,6),
			status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
			note TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		// currency：客户的结算币种，空 = 不指定（国内 CNY、海外 USD 各按原币种结算，默认）。老库放宽约束与默认值。
		`ALTER TABLE mm_customer DROP CONSTRAINT IF EXISTS mm_customer_currency_check`,
		`ALTER TABLE mm_customer DROP CONSTRAINT IF EXISTS mm_customer_currency_chk`,
		`ALTER TABLE mm_customer ADD CONSTRAINT mm_customer_currency_chk CHECK (currency IN ('','CNY','USD'))`,
		`ALTER TABLE mm_customer ALTER COLUMN currency SET DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS mm_key (
			key_id TEXT PRIMARY KEY,
			latest_name TEXT NOT NULL DEFAULT '',
			first_period DATE,
			last_period DATE,
			customer_id BIGINT REFERENCES mm_customer(id) ON DELETE SET NULL,
			status TEXT NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE TABLE IF NOT EXISTS mm_key_alias (
			key_id TEXT NOT NULL REFERENCES mm_key(key_id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			period TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (key_id, name)
		)`,
		// key_id 全局唯一：一个 Key 只能归属一个客户。
		`CREATE TABLE IF NOT EXISTS mm_customer_key (
			customer_id BIGINT NOT NULL REFERENCES mm_customer(id),
			key_id TEXT NOT NULL UNIQUE REFERENCES mm_key(key_id),
			bound_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (customer_id, key_id)
		)`,
		`CREATE TABLE IF NOT EXISTS mm_discount_rule (
			id BIGSERIAL PRIMARY KEY,
			owner_type TEXT NOT NULL CHECK (owner_type IN ('official','customer')),
			customer_id BIGINT NOT NULL DEFAULT 0,
			scope TEXT NOT NULL CHECK (scope IN ('model','series','default')),
			target TEXT NOT NULL DEFAULT '',
			discount NUMERIC(10,4) NOT NULL,
			start_date DATE NOT NULL,
			end_date DATE,
			priority INT NOT NULL,
			note TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_by TEXT NOT NULL DEFAULT '',
			CHECK (end_date IS NULL OR end_date >= start_date),
			CHECK ((owner_type = 'official' AND customer_id = 0) OR (owner_type = 'customer' AND customer_id > 0))
		)`,
		`CREATE INDEX IF NOT EXISTS mm_discount_rule_owner_idx ON mm_discount_rule (owner_type, customer_id, scope, target)`,
		// 折扣范围 0 ~ 1：0 = 免费（官方限时免费体验）。老库里的约束是 0.01 起，换掉。
		`ALTER TABLE mm_discount_rule DROP CONSTRAINT IF EXISTS mm_discount_rule_discount_check`,
		`ALTER TABLE mm_discount_rule DROP CONSTRAINT IF EXISTS mm_discount_rule_discount_chk`,
		`ALTER TABLE mm_discount_rule ADD CONSTRAINT mm_discount_rule_discount_chk CHECK (discount >= 0 AND discount <= 1)`,
		// kind：base 总折扣 / override 子规则（临时优惠，优先级高于总折扣）。老库补列，老规则都是总折扣。
		`ALTER TABLE mm_discount_rule ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'base' CHECK (kind IN ('base','override'))`,
		`CREATE TABLE IF NOT EXISTS mm_bill_import (
			id BIGSERIAL PRIMARY KEY,
			file_hash TEXT NOT NULL,
			file_name TEXT NOT NULL DEFAULT '',
			account TEXT NOT NULL CHECK (account IN ('cn','os')),
			currency TEXT NOT NULL,
			period TEXT NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			row_count INT NOT NULL,
			list_total NUMERIC(20,6) NOT NULL,
			overview_total NUMERIC(20,6),
			key_count INT NOT NULL DEFAULT 0,
			model_count INT NOT NULL DEFAULT 0,
			imported_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			imported_by TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'ok',
			UNIQUE (file_hash, account, period)
		)`,
		`CREATE TABLE IF NOT EXISTS mm_bill_line (
			id BIGSERIAL PRIMARY KEY,
			import_id BIGINT NOT NULL REFERENCES mm_bill_import(id) ON DELETE CASCADE,
			src_row INT NOT NULL DEFAULT 0,
			biz_date DATE NOT NULL,
			key_id TEXT REFERENCES mm_key(key_id),
			key_name_raw TEXT NOT NULL DEFAULT '',
			method TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			in_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			out_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			total_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			list_amount NUMERIC(20,6) NOT NULL,
			disc_amount NUMERIC(20,6) NOT NULL DEFAULT 0,
			disc_rate NUMERIC(12,6) NOT NULL DEFAULT 0,
			voucher NUMERIC(20,6) NOT NULL DEFAULT 0,
			net_amount NUMERIC(20,6) NOT NULL DEFAULT 0,
			q_cust NUMERIC(12,6),
			r_cust NUMERIC(20,6),
			o_off NUMERIC(12,6),
			p_off NUMERIC(20,6),
			rule_id_cust BIGINT,
			rule_id_off BIGINT,
			flag TEXT NOT NULL DEFAULT 'normal'
		)`,
		// key_id 为空 = 账户级调账行（不属于任何 Key）。老库去掉非空约束。
		`ALTER TABLE mm_bill_line ALTER COLUMN key_id DROP NOT NULL`,
		`CREATE INDEX IF NOT EXISTS mm_bill_line_import_idx ON mm_bill_line (import_id)`,
		`CREATE INDEX IF NOT EXISTS mm_bill_line_key_date_idx ON mm_bill_line (key_id, biz_date)`,
		`CREATE INDEX IF NOT EXISTS mm_bill_line_date_idx ON mm_bill_line (biz_date)`,
		`CREATE SEQUENCE IF NOT EXISTS mm_bill_batch_seq`,
		`CREATE TABLE IF NOT EXISTS mm_bill (
			id BIGSERIAL PRIMARY KEY,
			batch_id BIGINT NOT NULL,
			customer_id BIGINT NOT NULL REFERENCES mm_customer(id),
			account TEXT NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			currency TEXT NOT NULL,
			settle_currency TEXT NOT NULL,
			fx_rate NUMERIC(20,6),
			version INT NOT NULL,
			status TEXT NOT NULL DEFAULT 'issued' CHECK (status IN ('draft','issued','void')),
			line_count INT NOT NULL DEFAULT 0,
			zero_excluded INT NOT NULL DEFAULT 0,
			total_list NUMERIC(20,6) NOT NULL DEFAULT 0,
			total_settle NUMERIC(20,6) NOT NULL DEFAULT 0,
			adjust_list NUMERIC(20,6) NOT NULL DEFAULT 0,
			adjust_settle NUMERIC(20,6) NOT NULL DEFAULT 0,
			include_zero BOOLEAN NOT NULL DEFAULT FALSE,
			confirmed TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			issued_at TIMESTAMPTZ,
			created_by TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS mm_bill_customer_idx ON mm_bill (customer_id, period_start, period_end)`,
		`CREATE INDEX IF NOT EXISTS mm_bill_batch_idx ON mm_bill (batch_id)`,
		`CREATE TABLE IF NOT EXISTS mm_bill_line_snap (
			id BIGSERIAL PRIMARY KEY,
			bill_id BIGINT NOT NULL REFERENCES mm_bill(id) ON DELETE CASCADE,
			line_no INT NOT NULL,
			src_line_id BIGINT,
			import_id BIGINT,
			biz_date DATE NOT NULL,
			key_id TEXT NOT NULL,
			key_name_raw TEXT NOT NULL DEFAULT '',
			key_name_display TEXT NOT NULL DEFAULT '',
			account TEXT NOT NULL,
			method TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			series_code TEXT NOT NULL DEFAULT '',
			in_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			out_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			total_qty NUMERIC(24,6) NOT NULL DEFAULT 0,
			list_amount NUMERIC(20,6) NOT NULL,
			disc_amount NUMERIC(20,6) NOT NULL DEFAULT 0,
			disc_rate NUMERIC(12,6) NOT NULL DEFAULT 0,
			voucher NUMERIC(20,6) NOT NULL DEFAULT 0,
			net_amount NUMERIC(20,6) NOT NULL DEFAULT 0,
			q_cust NUMERIC(12,6) NOT NULL,
			r_cust NUMERIC(20,6) NOT NULL,
			o_off NUMERIC(12,6) NOT NULL,
			p_off NUMERIC(20,6) NOT NULL,
			rule_id_cust BIGINT,
			rule_id_off BIGINT,
			cust_unmatched BOOLEAN NOT NULL DEFAULT FALSE,
			off_unmatched BOOLEAN NOT NULL DEFAULT FALSE,
			flag TEXT NOT NULL DEFAULT 'normal'
		)`,
		`CREATE INDEX IF NOT EXISTS mm_bill_line_snap_bill_idx ON mm_bill_line_snap (bill_id)`,
		// cust_note：出账时命中的客户折扣规则的备注，随快照冻结，显示在客户账单的「折扣备注」列。老库补列。
		`ALTER TABLE mm_bill_line_snap ADD COLUMN IF NOT EXISTS cust_note TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS mm_audit_log (
			id BIGSERIAL PRIMARY KEY,
			actor TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			target TEXT NOT NULL DEFAULT '',
			before JSONB,
			after JSONB,
			at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS mm_audit_log_at_idx ON mm_audit_log (at DESC)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("创建 MiniMax 账单表失败: %w", err)
		}
	}

	if err := mmMigrateAcctAdjust(db); err != nil {
		return err
	}

	// 预置系列；已存在的不改（用户可能改过名称/排序）。
	seeds := []struct {
		code, name string
		sort       int
	}{
		{"M3", "M3", 10}, {"M2", "M2", 20}, {"Hailuo", "Hailuo", 30}, {"H3", "H3", 40},
		{"语音", "语音", 50}, {"工具", "工具", 60}, {MMSeriesUnclassified, MMSeriesUnclassified, 999},
	}
	for _, s := range seeds {
		if _, err := db.Exec(`INSERT INTO mm_series (code, name, sort) VALUES ($1,$2,$3) ON CONFLICT (code) DO NOTHING`,
			s.code, s.name, s.sort); err != nil {
			return fmt.Errorf("初始化 MiniMax 系列失败: %w", err)
		}
	}
	return nil
}

// mmMigrateAcctAdjust 修正老版本导入的账户级调账行：当时把 Key ID 一栏的「未归属」当成了一个 Key、
// 把「账单调整 / manual_refund」当成了模型。这里把这些行改成无 Key 的调账行，并清掉那个假 Key 与假模型。幂等。
func mmMigrateAcctAdjust(db *sql.DB) error {
	const legacyKey = "未归属"
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mm_key WHERE key_id = $1`, legacyKey).Scan(&n); err != nil {
		return fmt.Errorf("检查账户级调账历史数据失败: %w", err)
	}
	if n == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var models []string
	rows, err := tx.Query(`SELECT DISTINCT model FROM mm_bill_line WHERE key_id = $1`, legacyKey)
	if err != nil {
		return fmt.Errorf("迁移账户级调账失败: %w", err)
	}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return err
		}
		models = append(models, m)
	}
	rows.Close()
	res, err := tx.Exec(`UPDATE mm_bill_line SET key_id = NULL, flag = $2 WHERE key_id = $1`, legacyKey, MMFlagAcctAdjust)
	if err != nil {
		return fmt.Errorf("迁移账户级调账失败: %w", err)
	}
	moved, _ := res.RowsAffected()
	for _, q := range []string{
		`DELETE FROM mm_customer_key WHERE key_id = $1`,
		`DELETE FROM mm_key WHERE key_id = $1`,
	} {
		if _, err := tx.Exec(q, legacyKey); err != nil {
			return fmt.Errorf("迁移账户级调账失败: %w", err)
		}
	}
	// 只在调账行里出现过的「模型」不是模型；真有 Key 在用的不动。
	if _, err := tx.Exec(`DELETE FROM mm_model m WHERE m.model_name = ANY($1)
		AND NOT EXISTS (SELECT 1 FROM mm_bill_line l WHERE l.model = m.model_name AND l.key_id IS NOT NULL)`, models); err != nil {
		return fmt.Errorf("迁移账户级调账失败: %w", err)
	}
	if err := mmAudit(tx, "system", "migrate.acct_adjust", "key#"+legacyKey,
		map[string]interface{}{"lines": moved, "models": models}, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// mmExecer 抽象 *sql.DB / *sql.Tx，审计写入在调用方的事务里完成。
type mmExecer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

// mmAudit 写一条审计记录。所有增删改必须在同一事务里调用它：
// 操作成功但没留痕、或留痕了操作却回滚，都会让审计失去意义。
func mmAudit(tx mmExecer, actor, action, target string, before, after interface{}) error {
	enc := func(v interface{}) (interface{}, error) {
		if v == nil {
			return nil, nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	b, err := enc(before)
	if err != nil {
		return fmt.Errorf("写审计失败: %w", err)
	}
	a, err := enc(after)
	if err != nil {
		return fmt.Errorf("写审计失败: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO mm_audit_log (actor, action, target, before, after) VALUES ($1,$2,$3,$4::jsonb,$5::jsonb)`,
		actor, action, target, b, a); err != nil {
		return fmt.Errorf("写审计失败: %w", err)
	}
	return nil
}

// MMAuditEntry 审计记录（读取用）。
type MMAuditEntry struct {
	ID     int64           `json:"id"`
	Actor  string          `json:"actor"`
	Action string          `json:"action"`
	Target string          `json:"target"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
	At     string          `json:"at"`
}

// ListMMAudit 最近的审计记录，可按 action 前缀 / target 关键字过滤。
func ListMMAudit(cfg PGConfig, actionPrefix, targetLike string, limit int) ([]MMAuditEntry, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := db.Query(`
		SELECT id, actor, action, target, COALESCE(before::text,'null'), COALESCE(after::text,'null'), to_char(at,'YYYY-MM-DD HH24:MI:SS')
		FROM mm_audit_log
		WHERE ($1 = '' OR action LIKE $1 || '%') AND ($2 = '' OR target LIKE '%' || $2 || '%')
		ORDER BY id DESC LIMIT $3`, strings.TrimSpace(actionPrefix), strings.TrimSpace(targetLike), limit)
	if err != nil {
		return nil, fmt.Errorf("查询审计记录失败: %w", err)
	}
	defer rows.Close()
	out := []MMAuditEntry{}
	for rows.Next() {
		var e MMAuditEntry
		var b, a string
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.Target, &b, &a, &e.At); err != nil {
			return nil, err
		}
		e.Before, e.After = json.RawMessage(b), json.RawMessage(a)
		out = append(out, e)
	}
	return out, rows.Err()
}
