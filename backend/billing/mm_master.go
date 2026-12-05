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

// ListMMSeries 系列列表（含各系列下的模型数）。
func ListMMSeries(cfg PGConfig) ([]MMSeries, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT s.code, s.name, s.sort, COUNT(m.model_name)
		FROM mm_series s LEFT JOIN mm_model m ON m.series_code = s.code
		GROUP BY s.code, s.name, s.sort ORDER BY s.sort, s.code`)
	if err != nil {
		return nil, fmt.Errorf("查询系列失败: %w", err)
	}
	defer rows.Close()
	out := []MMSeries{}
	for rows.Next() {
		var s MMSeries
		if err := rows.Scan(&s.Code, &s.Name, &s.Sort, &s.ModelCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UpsertMMSeries 新增或改名系列。
func UpsertMMSeries(cfg PGConfig, s MMSeries, actor string) error {
	s.Code, s.Name = strings.TrimSpace(s.Code), strings.TrimSpace(s.Name)
	if s.Code == "" {
		return fmt.Errorf("系列编码不能为空")
	}
	if s.Name == "" {
		s.Name = s.Code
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
	var before interface{}
	var old MMSeries
	if err := tx.QueryRow(`SELECT code, name, sort FROM mm_series WHERE code=$1`, s.Code).Scan(&old.Code, &old.Name, &old.Sort); err == nil {
		before = old
	}
	if _, err := tx.Exec(`INSERT INTO mm_series (code, name, sort) VALUES ($1,$2,$3)
		ON CONFLICT (code) DO UPDATE SET name=EXCLUDED.name, sort=EXCLUDED.sort`, s.Code, s.Name, s.Sort); err != nil {
		return fmt.Errorf("保存系列失败: %w", err)
	}
	if err := mmAudit(tx, actor, "series.upsert", "series:"+s.Code, before, s); err != nil {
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
