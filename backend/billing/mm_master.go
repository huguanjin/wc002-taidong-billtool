package billing

import (
	"database/sql"
	"fmt"
	"strings"
)

// Key / 模型 / 系列主数据的查询与维护。

// MMSeries 系列。
type MMSeries struct {
	Code       string `json:"code"`
	Name       string `json:"name"`
	Sort       int    `json:"sort"`
	ModelCount int    `json:"modelCount"`
	RuleCount  int    `json:"ruleCount"` // 按该系列设置的折扣规则数（官方 + 客户）
	Builtin    bool   `json:"builtin"`   // 系统保留（未分类），不能改名或删除
}

// MMModel 模型。
type MMModel struct {
	ModelName  string `json:"modelName"`
	SeriesCode string `json:"seriesCode"`
	UnitType   string `json:"unitType"`
	Status     string `json:"status"`
	LineCount  int    `json:"lineCount"`
	Classified bool   `json:"classified"`
}

// MMKeyUsage 某个 Key 在某个账户下的消费汇总（金额按账户币种，永不跨币种合并）。
type MMKeyUsage struct {
	Account   string `json:"account"`
	Currency  string `json:"currency"`
	Rows      int    `json:"rows"`
	ListTotal string `json:"listTotal"`
}

// MMKey Key 主数据。
type MMKey struct {
	KeyID        string       `json:"keyId"`
	LatestName   string       `json:"latestName"`
	Aliases      []string     `json:"aliases"`     // 曾用名（不含现名）
	DisplayName  string       `json:"displayName"` // 现名 / 曾用名
	FirstPeriod  string       `json:"firstPeriod"`
	LastPeriod   string       `json:"lastPeriod"`
	Status       string       `json:"status"`
	CustomerID   int64        `json:"customerId"`
	CustomerName string       `json:"customerName"`
	Usage        []MMKeyUsage `json:"usage"`
}

// MMKeyDisplayName 账单展示用的名称：现名 / 曾用名。
func MMKeyDisplayName(latest string, aliases []string) string {
	parts := []string{latest}
	for _, a := range aliases {
		if a != "" && a != latest {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " / ")
}

// MMKeyFilter Key 列表的筛选条件。
type MMKeyFilter struct {
	Query      string // 按 Key ID / 名称（含曾用名）模糊匹配
	CustomerID int64
	Unbound    bool // 只看「有消费但未绑定客户」的 Key
	Limit      int
}

// ListMMKeys 查询 Key 主数据，附消费汇总与归属客户。
func ListMMKeys(cfg PGConfig, f MMKeyFilter) ([]MMKey, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return listMMKeys(db, f)
}

func listMMKeys(db *sql.DB, f MMKeyFilter) ([]MMKey, error) {
	where := []string{"1=1"}
	args := []interface{}{}
	add := func(cond string, v interface{}) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	// 多个关键字（空格分隔）需同时命中：Key ID、现名或任一曾用名里包含即可，不区分大小写。
	for _, tok := range strings.Fields(f.Query) {
		args = append(args, "%"+tok+"%")
		n := len(args)
		where = append(where, fmt.Sprintf(`(k.key_id ILIKE $%d OR k.latest_name ILIKE $%d OR EXISTS (SELECT 1 FROM mm_key_alias a WHERE a.key_id=k.key_id AND a.name ILIKE $%d))`, n, n, n))
	}
	if f.CustomerID > 0 {
		add("k.customer_id = ?", f.CustomerID)
	}
	if f.Unbound {
		where = append(where, "k.customer_id IS NULL AND EXISTS (SELECT 1 FROM mm_bill_line l WHERE l.key_id = k.key_id)")
	}
	limit := f.Limit
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	rows, err := db.Query(`
		SELECT k.key_id, k.latest_name, COALESCE(k.first_period::text,''), COALESCE(k.last_period::text,''), k.status,
		       COALESCE(k.customer_id,0), COALESCE(c.name,'')
		FROM mm_key k LEFT JOIN mm_customer c ON c.id = k.customer_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY k.last_period DESC NULLS LAST, k.key_id LIMIT `+fmt.Sprint(limit), args...)
	if err != nil {
		return nil, fmt.Errorf("查询 Key 失败: %w", err)
	}
	out := []MMKey{}
	idx := map[string]int{}
	for rows.Next() {
		var k MMKey
		if err := rows.Scan(&k.KeyID, &k.LatestName, &k.FirstPeriod, &k.LastPeriod, &k.Status, &k.CustomerID, &k.CustomerName); err != nil {
			rows.Close()
			return nil, err
		}
		k.Aliases, k.Usage = []string{}, []MMKeyUsage{}
		idx[k.KeyID] = len(out)
		out = append(out, k)
	}
	rows.Close()
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(out))
	for _, k := range out {
		ids = append(ids, k.KeyID)
	}

	arows, err := db.Query(`SELECT key_id, name FROM mm_key_alias WHERE key_id = ANY($1) ORDER BY period DESC, name`, ids)
	if err != nil {
		return nil, fmt.Errorf("查询 Key 曾用名失败: %w", err)
	}
	for arows.Next() {
		var id, name string
		if err := arows.Scan(&id, &name); err != nil {
			arows.Close()
			return nil, err
		}
		if i, ok := idx[id]; ok && name != out[i].LatestName {
			out[i].Aliases = append(out[i].Aliases, name)
		}
	}
	arows.Close()
	for i := range out {
		out[i].DisplayName = MMKeyDisplayName(out[i].LatestName, out[i].Aliases)
	}

	urows, err := db.Query(`
		SELECT l.key_id, i.account, i.currency, COUNT(*), COALESCE(SUM(l.list_amount),0)::text
		FROM mm_bill_line l JOIN mm_bill_import i ON i.id = l.import_id
		WHERE l.key_id = ANY($1) GROUP BY l.key_id, i.account, i.currency ORDER BY i.account`, ids)
	if err != nil {
		return nil, fmt.Errorf("查询 Key 消费汇总失败: %w", err)
	}
	defer urows.Close()
	for urows.Next() {
		var id string
		var u MMKeyUsage
		var total string
		if err := urows.Scan(&id, &u.Account, &u.Currency, &u.Rows, &total); err != nil {
			return nil, err
		}
		u.ListTotal = MustMMDec(total).Fixed(4)
		if i, ok := idx[id]; ok {
			out[i].Usage = append(out[i].Usage, u)
		}
	}
	return out, urows.Err()
}

// ListMMSeries 系列列表（含各系列下的模型数、按系列设置的折扣规则数）。
func ListMMSeries(cfg PGConfig) ([]MMSeries, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT s.code, s.name, s.sort,
			(SELECT COUNT(*) FROM mm_model m WHERE m.series_code = s.code),
			(SELECT COUNT(*) FROM mm_discount_rule r WHERE r.scope = 'series' AND r.target = s.code)
		FROM mm_series s ORDER BY s.sort, s.code`)
	if err != nil {
		return nil, fmt.Errorf("查询系列失败: %w", err)
	}
	defer rows.Close()
	out := []MMSeries{}
	for rows.Next() {
		var s MMSeries
		if err := rows.Scan(&s.Code, &s.Name, &s.Sort, &s.ModelCount, &s.RuleCount); err != nil {
			return nil, err
		}
		s.Builtin = s.Code == MMSeriesUnclassified
		out = append(out, s)
	}
	return out, rows.Err()
}

// 系列的「名称」就是它的标识（code）：模型归类、按系列的折扣规则都按它引用。
// 所以改名不是只改一个展示字段，而是连同引用它的模型与规则一起改，全部在一个事务里。

func mmSeriesName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("系列名称不能为空")
	}
	if len([]rune(name)) > 40 {
		return "", fmt.Errorf("系列名称不能超过 40 个字")
	}
	return name, nil
}

// CreateMMSeries 新增系列；名称已存在时报错（不会悄悄覆盖已有系列的排序）。
func CreateMMSeries(cfg PGConfig, name string, sort int, actor string) error {
	name, err := mmSeriesName(name)
	if err != nil {
		return err
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO mm_series (code, name, sort) VALUES ($1,$1,$2) ON CONFLICT (code) DO NOTHING`, name, sort)
	if err != nil {
		return fmt.Errorf("新增系列失败: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("系列「%s」已存在", name)
	}
	if err := mmAudit(tx, actor, "series.create", "series:"+name, nil, map[string]interface{}{"name": name, "sort": sort}); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateMMSeries 修改系列的名称与排序。改名时，该系列下的模型、按该系列设置的折扣规则（官方与所有客户）一并改到新名称；
// 已出账单的快照不动（那是当时的历史事实）。
func UpdateMMSeries(cfg PGConfig, code, newName string, sort int, actor string) error {
	code = strings.TrimSpace(code)
	newName, err := mmSeriesName(newName)
	if err != nil {
		return err
	}
	if code == MMSeriesUnclassified && newName != code {
		return fmt.Errorf("「%s」是系统保留的系列，不能改名", MMSeriesUnclassified)
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return err
	}
	var oldSort int
	if err := tx.QueryRow(`SELECT sort FROM mm_series WHERE code=$1 FOR UPDATE`, code).Scan(&oldSort); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("系列「%s」不存在（可能已被删除）", code)
		}
		return err
	}
	before := map[string]interface{}{"name": code, "sort": oldSort}
	after := map[string]interface{}{"name": newName, "sort": sort}
	if newName == code {
		if _, err := tx.Exec(`UPDATE mm_series SET sort=$2 WHERE code=$1`, code, sort); err != nil {
			return fmt.Errorf("保存系列失败: %w", err)
		}
		if err := mmAudit(tx, actor, "series.update", "series:"+code, before, after); err != nil {
			return err
		}
		return tx.Commit()
	}

	// 先建新系列，再把引用挪过去，最后删旧的：mm_model 上有指向系列的外键。
	res, err := tx.Exec(`INSERT INTO mm_series (code, name, sort) VALUES ($1,$1,$2) ON CONFLICT (code) DO NOTHING`, newName, sort)
	if err != nil {
		return fmt.Errorf("保存系列失败: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("系列「%s」已存在；如果想合并两个系列，请到「账单信息提取 → 模型归类」把模型挪过去，再删除空的那个", newName)
	}
	mres, err := tx.Exec(`UPDATE mm_model SET series_code=$2, updated_at=now() WHERE series_code=$1`, code, newName)
	if err != nil {
		return fmt.Errorf("更新模型的系列失败: %w", err)
	}
	rres, err := tx.Exec(`UPDATE mm_discount_rule SET target=$2, updated_at=now(), updated_by=$3 WHERE scope='series' AND target=$1`, code, newName, actor)
	if err != nil {
		return fmt.Errorf("更新折扣规则的系列失败: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM mm_series WHERE code=$1`, code); err != nil {
		return fmt.Errorf("删除旧系列失败: %w", err)
	}
	models, _ := mres.RowsAffected()
	rules, _ := rres.RowsAffected()
	after["modelsMoved"], after["rulesMoved"] = models, rules
	if err := mmAudit(tx, actor, "series.rename", "series:"+code, before, after); err != nil {
		return err
	}
	return tx.Commit()
}

// MMSeriesInUseError 系列还在被使用，删除需要显式确认。
type MMSeriesInUseError struct {
	Name   string
	Models int
	Rules  int
}

func (e *MMSeriesInUseError) Error() string {
	return fmt.Sprintf("系列「%s」下还有 %d 个模型、%d 条按系列的折扣规则；确认删除后模型会回到「%s」，这些折扣规则会一并删除",
		e.Name, e.Models, e.Rules, MMSeriesUnclassified)
}

// DeleteMMSeries 删除系列。系列下还有模型或折扣规则时必须 force：模型回到「未分类」，按该系列设置的折扣规则
// （官方与所有客户，含子规则）一并删除，每条都留审计。已出账单的快照不受影响。
func DeleteMMSeries(cfg PGConfig, code string, force bool, actor string) error {
	code = strings.TrimSpace(code)
	if code == MMSeriesUnclassified {
		return fmt.Errorf("「%s」是系统保留的系列，不能删除", MMSeriesUnclassified)
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return err
	}
	var sort int
	if err := tx.QueryRow(`SELECT sort FROM mm_series WHERE code=$1 FOR UPDATE`, code).Scan(&sort); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("系列「%s」不存在（可能已被删除）", code)
		}
		return err
	}
	var models []string
	mrows, err := tx.Query(`SELECT model_name FROM mm_model WHERE series_code=$1 ORDER BY model_name`, code)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var m string
		if err := mrows.Scan(&m); err != nil {
			mrows.Close()
			return err
		}
		models = append(models, m)
	}
	mrows.Close()
	rrows, err := tx.Query(mmRuleSelect+" WHERE scope='series' AND target=$1 ORDER BY id", code)
	if err != nil {
		return err
	}
	rules, err := scanMMRules(rrows)
	if err != nil {
		return err
	}
	if (len(models) > 0 || len(rules) > 0) && !force {
		return &MMSeriesInUseError{Name: code, Models: len(models), Rules: len(rules)}
	}

	if _, err := tx.Exec(`UPDATE mm_model SET series_code=$2, updated_at=now() WHERE series_code=$1`, code, MMSeriesUnclassified); err != nil {
		return fmt.Errorf("把模型移回未分类失败: %w", err)
	}
	for _, r := range rules {
		if _, err := tx.Exec(`DELETE FROM mm_discount_rule WHERE id=$1`, r.ID); err != nil {
			return fmt.Errorf("删除折扣规则失败: %w", err)
		}
		if err := mmAudit(tx, actor, "rule.delete", fmt.Sprintf("rule#%d", r.ID), mmRuleAudit(r), nil); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM mm_series WHERE code=$1`, code); err != nil {
		return fmt.Errorf("删除系列失败: %w", err)
	}
	if err := mmAudit(tx, actor, "series.delete", "series:"+code,
		map[string]interface{}{"name": code, "sort": sort, "models": models, "rulesDeleted": len(rules)}, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// ListMMModels 模型列表。unclassifiedOnly 只返回「未分类」的。
func ListMMModels(cfg PGConfig, unclassifiedOnly bool) ([]MMModel, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := `SELECT m.model_name, m.series_code, m.unit_type, m.status,
		(SELECT COUNT(*) FROM mm_bill_line l WHERE l.model = m.model_name)
		FROM mm_model m`
	if unclassifiedOnly {
		q += ` WHERE m.series_code = '` + MMSeriesUnclassified + `'`
	}
	q += ` ORDER BY m.series_code, m.model_name`
	rows, err := db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("查询模型失败: %w", err)
	}
	defer rows.Close()
	out := []MMModel{}
	for rows.Next() {
		var m MMModel
		if err := rows.Scan(&m.ModelName, &m.SeriesCode, &m.UnitType, &m.Status, &m.LineCount); err != nil {
			return nil, err
		}
		m.Classified = m.SeriesCode != MMSeriesUnclassified
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClassifyMMModels 批量归类：把一批模型挪到某个系列。
func ClassifyMMModels(cfg PGConfig, models []string, seriesCode, actor string) (int, error) {
	if len(models) == 0 {
		return 0, fmt.Errorf("没有选择模型")
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM mm_series WHERE code=$1)`, seriesCode).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, fmt.Errorf("系列「%s」不存在", seriesCode)
	}
	changed := 0
	for _, m := range models {
		var old string
		err := tx.QueryRow(`SELECT series_code FROM mm_model WHERE model_name=$1 FOR UPDATE`, m).Scan(&old)
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("模型「%s」不存在", m)
		} else if err != nil {
			return 0, err
		}
		if old == seriesCode {
			continue
		}
		if _, err := tx.Exec(`UPDATE mm_model SET series_code=$2, updated_at=now() WHERE model_name=$1`, m, seriesCode); err != nil {
			return 0, fmt.Errorf("归类模型失败: %w", err)
		}
		if err := mmAudit(tx, actor, "model.classify", "model:"+m,
			map[string]string{"series": old}, map[string]string{"series": seriesCode}); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, tx.Commit()
}

// UpdateMMModel 修改模型的计量单位 / 状态。
func UpdateMMModel(cfg PGConfig, name, unitType, status, actor string) error {
	switch unitType {
	case "token", "char", "call", "video":
	default:
		return fmt.Errorf("计量单位不合法：%s", unitType)
	}
	if status != "active" && status != "disabled" {
		return fmt.Errorf("状态不合法：%s", status)
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldUnit, oldStatus string
	if err := tx.QueryRow(`SELECT unit_type, status FROM mm_model WHERE model_name=$1 FOR UPDATE`, name).Scan(&oldUnit, &oldStatus); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("模型「%s」不存在", name)
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE mm_model SET unit_type=$2, status=$3, updated_at=now() WHERE model_name=$1`, name, unitType, status); err != nil {
		return err
	}
	if err := mmAudit(tx, actor, "model.update", "model:"+name,
		map[string]string{"unitType": oldUnit, "status": oldStatus}, map[string]string{"unitType": unitType, "status": status}); err != nil {
		return err
	}
	return tx.Commit()
}

// mmLoadModelSeries 模型→系列映射。不在表里的模型按「未分类」处理。
func mmLoadModelSeries(db *sql.DB) (map[string]string, error) {
	rows, err := db.Query(`SELECT model_name, series_code FROM mm_model`)
	if err != nil {
		return nil, fmt.Errorf("读取模型系列失败: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var m, s string
		if err := rows.Scan(&m, &s); err != nil {
			return nil, err
		}
		out[m] = s
	}
	return out, rows.Err()
}
