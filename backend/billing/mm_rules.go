package billing

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 折扣规则引擎。
//
// 匹配优先级（数值大者胜，同值取 start_date 晚者）：
//
//	模型级(30) > 系列级(20) > 默认(10)
//
// 官方、客户各走一条独立的链；全部未命中 → 折扣 1.0（原价）并打「未配置」标记。
// 同一 (owner_type, customer_id, scope, target) 在任一日期上命中多条规则时，保存即报错，
// 不允许模糊生效——这是出账时「同一行只可能有一个答案」的前提。

// MMScopePriority 规则范围对应的优先级。
func MMScopePriority(scope string) int {
	switch scope {
	case MMScopeModel:
		return 30
	case MMScopeSeries:
		return 20
	}
	return 10
}

const (
	// MMKindBase 总折扣：长期有效的常规折扣。
	MMKindBase = "base"
	// MMKindOverride 子规则：官方偶尔的短期优惠。优先级高于任何总折扣，
	// 这样总折扣不必为了一次临时调整拆成多个时间段，调整结束后总折扣自然恢复。
	MMKindOverride = "override"

	// MMRuleOpenStart 总折扣不填开始日期时的存储值，等价于「从最早起生效」。
	MMRuleOpenStart = "1970-01-01"

	mmOverrideBonus = 100
)

func mmKindOf(kind string) string {
	if kind == MMKindOverride {
		return MMKindOverride
	}
	return MMKindBase
}

// MMRulePriority 规则优先级：子规则一律高于总折扣；同类内仍是 模型 > 系列 > 默认。
func MMRulePriority(kind, scope string) int {
	p := MMScopePriority(scope)
	if mmKindOf(kind) == MMKindOverride {
		p += mmOverrideBonus
	}
	return p
}

// MMRule 一条折扣规则。日期为 YYYY-MM-DD 文本；EndDate 为空表示长期有效；区间含首含尾。
type MMRule struct {
	ID         int64  `json:"id"`
	OwnerType  string `json:"ownerType"`
	CustomerID int64  `json:"customerId"`
	Scope      string `json:"scope"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	Discount   MMDec  `json:"-"`
	StartDate  string `json:"startDate"`
	EndDate    string `json:"endDate"`
	Priority   int    `json:"priority"`
	Note       string `json:"note"`
	UpdatedAt  string `json:"updatedAt"`
	UpdatedBy  string `json:"updatedBy"`
}

// ActiveOn 规则在某天是否生效。
func (r MMRule) ActiveOn(date string) bool {
	return r.StartDate <= date && (r.EndDate == "" || date <= r.EndDate)
}

func (r MMRule) coversTarget(model, series string) bool {
	switch r.Scope {
	case MMScopeModel:
		return model != "" && r.Target == model
	case MMScopeSeries:
		return series != "" && r.Target == series
	case MMScopeDefault:
		return true
	}
	return false
}

// MMRuleSet 规则集合，只做内存匹配，便于单测。
type MMRuleSet struct{ rules []MMRule }

// NewMMRuleSet 构造规则集合。
func NewMMRuleSet(rules []MMRule) *MMRuleSet {
	cp := make([]MMRule, len(rules))
	copy(cp, rules)
	return &MMRuleSet{rules: cp}
}

// Match 返回某天、某模型（及所属系列）对该所有者命中的规则；未命中返回 nil。
func (s *MMRuleSet) Match(ownerType string, customerID int64, date, model, series string) *MMRule {
	var best *MMRule
	for i := range s.rules {
		r := &s.rules[i]
		if r.OwnerType != ownerType || r.CustomerID != customerID {
			continue
		}
		if !r.ActiveOn(date) || !r.coversTarget(model, series) {
			continue
		}
		if best == nil || mmRuleBeats(r, best) {
			best = r
		}
	}
	return best
}

func mmRuleBeats(a, b *MMRule) bool {
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	if a.StartDate != b.StartDate {
		return a.StartDate > b.StartDate
	}
	return a.ID > b.ID
}

// MMRuleDiscount 取折扣；未命中返回 1.0 与 false（调用方要打「未配置」标记）。
func MMRuleDiscount(r *MMRule) (MMDec, bool) {
	if r == nil {
		return MMDecFromInt(1), false
	}
	return r.Discount, true
}

func mmRangesOverlap(s1, e1, s2, e2 string) bool {
	if e1 == "" {
		e1 = "9999-12-31"
	}
	if e2 == "" {
		e2 = "9999-12-31"
	}
	return s1 <= e2 && s2 <= e1
}

// MMFindRuleConflict 在已有规则里找与候选规则「同一 owner/customer/scope/target/类型 且日期区间重叠」的那条。
// 总折扣与子规则互不冲突（子规则就是用来临时盖过总折扣的）；同类型之间仍不允许重叠。
func MMFindRuleConflict(existing []MMRule, cand MMRule) *MMRule {
	for i := range existing {
		r := &existing[i]
		if r.ID == cand.ID && cand.ID != 0 {
			continue
		}
		if r.OwnerType != cand.OwnerType || r.CustomerID != cand.CustomerID || r.Scope != cand.Scope || r.Target != cand.Target {
			continue
		}
		if mmKindOf(r.Kind) != mmKindOf(cand.Kind) {
			continue
		}
		if mmRangesOverlap(r.StartDate, r.EndDate, cand.StartDate, cand.EndDate) {
			return r
		}
	}
	return nil
}

func mmRuleRangeText(r MMRule) string {
	switch {
	case r.StartDate == MMRuleOpenStart && r.EndDate == "":
		return "长期有效"
	case r.StartDate == MMRuleOpenStart:
		return "截止 " + r.EndDate
	case r.EndDate == "":
		return r.StartDate + " 起长期有效"
	}
	return r.StartDate + " ~ " + r.EndDate
}

func mmScopeLabel(scope string) string {
	switch scope {
	case MMScopeModel:
		return "模型"
	case MMScopeSeries:
		return "系列"
	}
	return "默认"
}

// MMRuleInput 保存规则的入参。ID 为 0 表示新增。Kind 为空 = 总折扣。
type MMRuleInput struct {
	ID         int64  `json:"id"`
	OwnerType  string `json:"ownerType"`
	CustomerID int64  `json:"customerId"`
	Scope      string `json:"scope"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	Discount   string `json:"discount"`
	StartDate  string `json:"startDate"`
	EndDate    string `json:"endDate"`
	Note       string `json:"note"`
}

// mmNormalizeRule 校验并归一化一条规则（不查库）。
func mmNormalizeRule(in MMRuleInput) (MMRule, error) {
	r := MMRule{
		ID: in.ID, OwnerType: strings.TrimSpace(in.OwnerType), CustomerID: in.CustomerID,
		Scope: strings.TrimSpace(in.Scope), Kind: mmKindOf(strings.TrimSpace(in.Kind)), Target: strings.TrimSpace(in.Target),
		StartDate: strings.TrimSpace(in.StartDate), EndDate: strings.TrimSpace(in.EndDate), Note: strings.TrimSpace(in.Note),
	}
	switch r.OwnerType {
	case MMOwnerOfficial:
		r.CustomerID = 0
	case MMOwnerCustomer:
		if r.CustomerID <= 0 {
			return r, fmt.Errorf("客户折扣必须指定客户")
		}
	default:
		return r, fmt.Errorf("规则归属只能是官方或客户")
	}
	switch r.Scope {
	case MMScopeModel, MMScopeSeries:
		if r.Target == "" {
			return r, fmt.Errorf("按%s设置折扣时必须选择%s", mmScopeLabel(r.Scope), mmScopeLabel(r.Scope))
		}
	case MMScopeDefault:
		if r.OwnerType != MMOwnerCustomer {
			return r, fmt.Errorf("默认折扣只用于客户折扣；官方折扣请按模型或系列设置")
		}
		r.Target = ""
	default:
		return r, fmt.Errorf("规则范围只能是模型、系列或默认")
	}
	r.Priority = MMRulePriority(r.Kind, r.Scope)

	d, err := ParseMMDec(in.Discount)
	if err != nil {
		return r, fmt.Errorf("折扣必须是数字")
	}
	if d.Cmp(MustMMDec("0.01")) < 0 || d.Cmp(MustMMDec("1")) > 0 {
		return r, fmt.Errorf("折扣必须在 0.01 ~ 1.00 之间（1.00 = 原价）")
	}
	if !d.Equal(d.Round(4)) {
		return r, fmt.Errorf("折扣最多保留 4 位小数")
	}
	r.Discount = d

	if r.Kind == MMKindOverride {
		// 子规则是短期优惠，起止日期都必须给，否则就成了盖过总折扣的永久规则。
		if r.StartDate == "" || r.EndDate == "" {
			return r, fmt.Errorf("子规则（临时优惠）必须填写生效开始日期和结束日期；长期有效的折扣请建「总折扣」")
		}
	} else if r.StartDate == "" {
		r.StartDate = MMRuleOpenStart // 总折扣不填开始日期 = 一直有效
	}
	if !mmValidDate(r.StartDate) {
		return r, fmt.Errorf("生效开始日期不合法")
	}
	if r.EndDate != "" {
		if !mmValidDate(r.EndDate) {
			return r, fmt.Errorf("生效结束日期不合法")
		}
		if r.EndDate < r.StartDate {
			return r, fmt.Errorf("结束日期不能早于开始日期")
		}
	}
	return r, nil
}

const mmRuleSelect = `SELECT id, owner_type, customer_id, scope, target, discount::text, start_date::text, COALESCE(end_date::text,''),
	priority, note, to_char(updated_at,'YYYY-MM-DD HH24:MI:SS'), updated_by, kind FROM mm_discount_rule`

type mmQuerier interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

func scanMMRules(rows *sql.Rows) ([]MMRule, error) {
	defer rows.Close()
	out := []MMRule{}
	for rows.Next() {
		var r MMRule
		var disc string
		if err := rows.Scan(&r.ID, &r.OwnerType, &r.CustomerID, &r.Scope, &r.Target, &disc, &r.StartDate, &r.EndDate,
			&r.Priority, &r.Note, &r.UpdatedAt, &r.UpdatedBy, &r.Kind); err != nil {
			return nil, err
		}
		r.Discount = MustMMDec(disc)
		out = append(out, r)
	}
	return out, rows.Err()
}

// loadMMRules 读规则。ownerType 为空读全部；customerID<0 表示不限客户。
func loadMMRules(q mmQuerier, ownerType string, customerID int64) ([]MMRule, error) {
	where := []string{"1=1"}
	args := []interface{}{}
	if ownerType != "" {
		args = append(args, ownerType)
		where = append(where, fmt.Sprintf("owner_type=$%d", len(args)))
		if ownerType == MMOwnerCustomer && customerID >= 0 {
			args = append(args, customerID)
			where = append(where, fmt.Sprintf("customer_id=$%d", len(args)))
		}
	}
	rows, err := q.Query(mmRuleSelect+" WHERE "+strings.Join(where, " AND ")+" ORDER BY scope, target, start_date, id", args...)
	if err != nil {
		return nil, fmt.Errorf("读取折扣规则失败: %w", err)
	}
	return scanMMRules(rows)
}

// MMRuleView 规则列表项：附系列名、当前状态，以及（客户规则）与官方折扣的对比。
type MMRuleView struct {
	MMRule
	DiscountText   string `json:"discount"`
	SeriesCode     string `json:"seriesCode"` // 模型级规则所属系列
	State          string `json:"state"`      // active / expired / future
	OfficialText   string `json:"officialDiscount,omitempty"`
	OfficialNote   string `json:"officialNote,omitempty"`
	SpreadText     string `json:"spread,omitempty"` // 客户折扣 − 官方折扣
	Inverted       bool   `json:"inverted"`
	InvertedFrom   string `json:"invertedFrom,omitempty"`
	CustPer100Text string `json:"custPer100,omitempty"`
	OffPer100Text  string `json:"officialPer100,omitempty"`
}

// MMRuleFilter 规则列表筛选。
type MMRuleFilter struct {
	OwnerType  string
	CustomerID int64
	Scope      string
	Target     string
	Query      string // 目标关键字
	AsOf       string // 用于判定 active/expired/future，默认今天
}

// ListMMRules 规则列表（含历史规则，可按时间轴查看月中变更）。
func ListMMRules(cfg PGConfig, f MMRuleFilter) ([]MMRuleView, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if f.OwnerType == "" {
		f.OwnerType = MMOwnerOfficial
	}
	rules, err := loadMMRules(db, f.OwnerType, f.CustomerID)
	if err != nil {
		return nil, err
	}
	series, err := mmLoadModelSeries(db)
	if err != nil {
		return nil, err
	}
	var official *MMRuleSet
	if f.OwnerType == MMOwnerCustomer {
		offRules, err := loadMMRules(db, MMOwnerOfficial, 0)
		if err != nil {
			return nil, err
		}
		official = NewMMRuleSet(offRules)
	}
	asOf := f.AsOf
	if asOf == "" {
		asOf = time.Now().Format("2006-01-02")
	}
	out := []MMRuleView{}
	for _, r := range rules {
		if f.Scope != "" && r.Scope != f.Scope {
			continue
		}
		if f.Target != "" && r.Target != f.Target {
			continue
		}
		if q := strings.TrimSpace(f.Query); q != "" && !strings.Contains(strings.ToLower(r.Target), strings.ToLower(q)) {
			continue
		}
		v := MMRuleView{MMRule: r, DiscountText: r.Discount.Fixed(4)}
		if r.Scope == MMScopeModel {
			v.SeriesCode = series[r.Target]
			if v.SeriesCode == "" {
				v.SeriesCode = MMSeriesUnclassified
			}
		}
		switch {
		case asOf < r.StartDate:
			v.State = "future"
		case r.EndDate != "" && asOf > r.EndDate:
			v.State = "expired"
		default:
			v.State = "active"
		}
		if official != nil {
			mmFillInversion(&v, official, series)
		}
		out = append(out, v)
	}
	return out, nil
}

// mmFillInversion 对比客户规则与官方折扣：客户折扣系数低于官方（客户少付、官方多付）即倒挂。
//
// 注意口径：折扣是「价格系数」，0.8 = 付 8 成。客户付 J×Q，官方成本口径 J×O，
// Q < O 时客户付的比官方成本还少，即倒挂。（任务说明里写的是「客户折扣 > 官方折扣」，
// 那是按「折扣力度」说的，与价格系数方向相反；这里以系数口径为准。）
func mmFillInversion(v *MMRuleView, official *MMRuleSet, series map[string]string) {
	model, ser := "", ""
	switch v.Scope {
	case MMScopeModel:
		model, ser = v.Target, series[v.Target]
	case MMScopeSeries:
		ser = v.Target
	}
	dates := []string{v.StartDate}
	for _, o := range official.rules {
		if o.OwnerType == MMOwnerOfficial && o.StartDate > v.StartDate && (v.EndDate == "" || o.StartDate <= v.EndDate) {
			dates = append(dates, o.StartDate)
		}
	}
	sort.Strings(dates)
	for i, d := range dates {
		off := official.Match(MMOwnerOfficial, 0, d, model, ser)
		if off == nil {
			if i == 0 {
				v.OfficialNote = "官方未配置折扣"
			}
			continue
		}
		if i == 0 {
			v.OfficialText = off.Discount.Fixed(4)
			v.SpreadText = v.Discount.Sub(off.Discount).Fixed(4)
			v.CustPer100Text = v.Discount.Mul(MMDecFromInt(100)).Fixed(2)
			v.OffPer100Text = off.Discount.Mul(MMDecFromInt(100)).Fixed(2)
		}
		if v.Discount.Cmp(off.Discount) < 0 && !v.Inverted {
			v.Inverted, v.InvertedFrom = true, d
		}
	}
}

// ---------- 保存 / 删除 ----------

func mmCheckRuleTarget(q interface {
	QueryRow(string, ...interface{}) *sql.Row
}, r MMRule) error {
	var exists bool
	switch r.Scope {
	case MMScopeModel:
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM mm_model WHERE model_name=$1)`, r.Target).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("模型「%s」不存在", r.Target)
		}
	case MMScopeSeries:
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM mm_series WHERE code=$1)`, r.Target).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("系列「%s」不存在", r.Target)
		}
	}
	if r.OwnerType == MMOwnerCustomer {
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM mm_customer WHERE id=$1)`, r.CustomerID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("客户不存在")
		}
	}
	return nil
}

func mmConflictError(c *MMRule, cand MMRule) error {
	target := cand.Target
	if target == "" {
		target = "默认"
	}
	return fmt.Errorf("折扣规则冲突：「%s」在 %s 已有规则 #%d（折扣 %s），与新规则的生效区间 %s 重叠，同一目标同一天只能有一条规则；请先调整或结束原规则",
		target, mmRuleRangeText(*c), c.ID, c.Discount.Trim(4), mmRuleRangeText(cand))
}

// saveMMRuleTx 在事务内保存一条规则（含冲突检查与审计）。existing 会被就地追加，便于批量保存时互相检查。
func saveMMRuleTx(tx *sql.Tx, in MMRuleInput, actor string, existing *[]MMRule) (*MMRule, error) {
	r, err := mmNormalizeRule(in)
	if err != nil {
		return nil, err
	}
	if err := mmCheckRuleTarget(tx, r); err != nil {
		return nil, err
	}
	if c := MMFindRuleConflict(*existing, r); c != nil {
		return nil, mmConflictError(c, r)
	}
	var before interface{}
	if r.ID == 0 {
		err = tx.QueryRow(`INSERT INTO mm_discount_rule (owner_type, customer_id, scope, target, discount, start_date, end_date, priority, note, updated_by, kind)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
			r.OwnerType, r.CustomerID, r.Scope, r.Target, r.Discount.Fixed(4), r.StartDate, nullStr(r.EndDate), r.Priority, r.Note, actor, r.Kind).Scan(&r.ID)
		if err != nil {
			return nil, fmt.Errorf("保存折扣规则失败: %w", err)
		}
		if err := mmAudit(tx, actor, "rule.create", fmt.Sprintf("rule#%d", r.ID), nil, mmRuleAudit(r)); err != nil {
			return nil, err
		}
	} else {
		var old []MMRule
		rows, err := tx.Query(mmRuleSelect+" WHERE id=$1 FOR UPDATE", r.ID)
		if err != nil {
			return nil, err
		}
		old, err = scanMMRules(rows)
		if err != nil {
			return nil, err
		}
		if len(old) == 0 {
			return nil, fmt.Errorf("折扣规则不存在（可能已被删除）")
		}
		if old[0].OwnerType != r.OwnerType || old[0].CustomerID != r.CustomerID {
			return nil, fmt.Errorf("不能把规则转给其他所有者")
		}
		before = mmRuleAudit(old[0])
		if _, err := tx.Exec(`UPDATE mm_discount_rule SET scope=$2, target=$3, discount=$4, start_date=$5, end_date=$6, priority=$7, note=$8,
			updated_at=now(), updated_by=$9, kind=$10 WHERE id=$1`,
			r.ID, r.Scope, r.Target, r.Discount.Fixed(4), r.StartDate, nullStr(r.EndDate), r.Priority, r.Note, actor, r.Kind); err != nil {
			return nil, fmt.Errorf("保存折扣规则失败: %w", err)
		}
		if err := mmAudit(tx, actor, "rule.update", fmt.Sprintf("rule#%d", r.ID), before, mmRuleAudit(r)); err != nil {
			return nil, err
		}
		for i := range *existing {
			if (*existing)[i].ID == r.ID {
				*existing = append((*existing)[:i], (*existing)[i+1:]...)
				break
			}
		}
	}
	*existing = append(*existing, r)
	return &r, nil
}

func nullStr(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func mmRuleAudit(r MMRule) map[string]interface{} {
	return map[string]interface{}{
		"ownerType": r.OwnerType, "customerId": r.CustomerID, "scope": r.Scope, "kind": r.Kind, "target": r.Target,
		"discount": r.Discount.Fixed(4), "startDate": r.StartDate, "endDate": r.EndDate, "priority": r.Priority, "note": r.Note,
	}
}

// lockMMRules 串行化规则写入：冲突检查是「读后写」，不加锁并发时两个请求都可能通过检查。
func lockMMRules(tx *sql.Tx) error {
	if _, err := tx.Exec(`LOCK TABLE mm_discount_rule IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("锁定折扣规则表失败: %w", err)
	}
	return nil
}

// SaveMMRule 新增或修改一条规则；同目标日期区间重叠时报错。
func SaveMMRule(cfg PGConfig, in MMRuleInput, actor string) (*MMRule, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return nil, err
	}
	all, err := loadMMRules(tx, "", -1)
	if err != nil {
		return nil, err
	}
	saved, err := saveMMRuleTx(tx, in, actor, &all)
	if err != nil {
		return nil, err
	}
	return saved, tx.Commit()
}

// SaveMMRulesBatch 一批规则要么全部保存要么全部失败（按系列批量、批量补配用）。
func SaveMMRulesBatch(cfg PGConfig, inputs []MMRuleInput, actor string) ([]MMRule, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("没有要保存的规则")
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return nil, err
	}
	all, err := loadMMRules(tx, "", -1)
	if err != nil {
		return nil, err
	}
	out := make([]MMRule, 0, len(inputs))
	for _, in := range inputs {
		r, err := saveMMRuleTx(tx, in, actor, &all)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, tx.Commit()
}

// SaveMMSeriesRules 按系列批量设置：给该系列下全部模型各建一条模型级规则。
func SaveMMSeriesRules(cfg PGConfig, ownerType string, customerID int64, seriesCode, kind, discount, start, end, note, actor string) ([]MMRule, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT model_name FROM mm_model WHERE series_code=$1 ORDER BY model_name`, seriesCode)
	if err != nil {
		db.Close()
		return nil, err
	}
	var inputs []MMRuleInput
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		inputs = append(inputs, MMRuleInput{OwnerType: ownerType, CustomerID: customerID, Scope: MMScopeModel, Kind: kind, Target: m,
			Discount: discount, StartDate: start, EndDate: end, Note: note})
	}
	rows.Close()
	db.Close()
	if len(inputs) == 0 {
		return nil, fmt.Errorf("系列「%s」下还没有模型", seriesCode)
	}
	return SaveMMRulesBatch(cfg, inputs, actor)
}

// DeleteMMRule 删除规则（审计里保留删除前的内容）。
//
// 子规则挂在「同一目标的总折扣」下面：删掉某目标最后一条总折扣时，它名下的子规则会变成没有总折扣兜底的孤儿
// （子规则到期后该目标就走原价）。所以这种情况必须显式 cascade=true 连同子规则一起删，否则拒绝。
func DeleteMMRule(cfg PGConfig, id int64, cascade bool, actor string) (int, error) {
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
	if err := lockMMRules(tx); err != nil {
		return 0, err
	}
	rows, err := tx.Query(mmRuleSelect+" WHERE id=$1", id)
	if err != nil {
		return 0, err
	}
	old, err := scanMMRules(rows)
	if err != nil {
		return 0, err
	}
	if len(old) == 0 {
		return 0, fmt.Errorf("折扣规则不存在（可能已被删除）")
	}
	r := old[0]
	doomed := []MMRule{r}
	if mmKindOf(r.Kind) == MMKindBase {
		rows, err := tx.Query(mmRuleSelect+" WHERE owner_type=$1 AND customer_id=$2 AND scope=$3 AND target=$4 AND id<>$5 ORDER BY id",
			r.OwnerType, r.CustomerID, r.Scope, r.Target, r.ID)
		if err != nil {
			return 0, err
		}
		siblings, err := scanMMRules(rows)
		if err != nil {
			return 0, err
		}
		otherBase := false
		var overrides []MMRule
		for _, s := range siblings {
			if mmKindOf(s.Kind) == MMKindBase {
				otherBase = true
			} else {
				overrides = append(overrides, s)
			}
		}
		if !otherBase && len(overrides) > 0 {
			if !cascade {
				return 0, fmt.Errorf("该规则下还有 %d 条子规则，删除它会让子规则失去总折扣；请确认连同子规则一起删除", len(overrides))
			}
			doomed = append(doomed, overrides...)
		}
	}
	for _, d := range doomed {
		if _, err := tx.Exec(`DELETE FROM mm_discount_rule WHERE id=$1`, d.ID); err != nil {
			return 0, fmt.Errorf("删除折扣规则失败: %w", err)
		}
		if err := mmAudit(tx, actor, "rule.delete", fmt.Sprintf("rule#%d", d.ID), mmRuleAudit(d), nil); err != nil {
			return 0, err
		}
	}
	return len(doomed), tx.Commit()
}

// ---------- 复制 ----------

func mmLastDayOfMonth(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// mmShiftMonths 把日期平移若干个月：月末仍落在月末，其他日子超出当月天数时取当月最后一天。
func mmShiftMonths(date string, months int) (string, error) {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "", err
	}
	isLast := t.Day() == mmLastDayOfMonth(t)
	first := time.Date(t.Year(), t.Month()+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	last := mmLastDayOfMonth(first)
	day := t.Day()
	if isLast || day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), nil
}

// MMCopyResult 复制结果：创建了哪些、因冲突跳过了哪些。
type MMCopyResult struct {
	Created []MMRule `json:"-"`
	Skipped []string `json:"skipped"`
	Count   int      `json:"created"`
}

func mmMonthBounds(month string) (string, string, error) {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return "", "", fmt.Errorf("月份格式应为 YYYY-MM")
	}
	s, e := MMMonthRange(t.Year(), int(t.Month()))
	return s, e, nil
}

// CopyMMRulesToNextMonth 把某月的规则整体平移一个账期。
//
// 只复制「有结束日期」的规则：长期有效（end_date 为空）的规则下个月本来就在生效，复制反而冲突。
// 平移前先把规则裁剪到该月内；目标月份里已存在重叠规则的跳过并列出，所以重复执行是安全的。
func CopyMMRulesToNextMonth(cfg PGConfig, ownerType string, customerID int64, month, actor string) (*MMCopyResult, error) {
	ms, me, err := mmMonthBounds(month)
	if err != nil {
		return nil, err
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return nil, err
	}
	all, err := loadMMRules(tx, "", -1)
	if err != nil {
		return nil, err
	}
	res := &MMCopyResult{Skipped: []string{}}
	var src []MMRule
	for _, r := range all {
		if r.OwnerType != ownerType || (ownerType == MMOwnerCustomer && r.CustomerID != customerID) {
			continue
		}
		if r.EndDate == "" || !mmRangesOverlap(r.StartDate, r.EndDate, ms, me) {
			continue
		}
		src = append(src, r)
	}
	for _, r := range src {
		s, e := r.StartDate, r.EndDate
		if s < ms {
			s = ms
		}
		if e > me {
			e = me
		}
		ns, err1 := mmShiftMonths(s, 1)
		ne, err2 := mmShiftMonths(e, 1)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("平移规则 #%d 的日期失败", r.ID)
		}
		in := MMRuleInput{OwnerType: r.OwnerType, CustomerID: r.CustomerID, Scope: r.Scope, Kind: r.Kind, Target: r.Target,
			Discount: r.Discount.Fixed(4), StartDate: ns, EndDate: ne, Note: r.Note}
		cand, err := mmNormalizeRule(in)
		if err != nil {
			return nil, err
		}
		if c := MMFindRuleConflict(all, cand); c != nil {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s「%s」%s：已有规则 #%d", mmScopeLabel(r.Scope), r.Target, mmRuleRangeText(cand), c.ID))
			continue
		}
		saved, err := saveMMRuleTx(tx, in, actor, &all)
		if err != nil {
			return nil, err
		}
		res.Created = append(res.Created, *saved)
	}
	res.Count = len(res.Created)
	if err := mmAudit(tx, actor, "rule.copy_month", fmt.Sprintf("%s:%d:%s", ownerType, customerID, month), nil,
		map[string]interface{}{"created": res.Count, "skipped": len(res.Skipped)}); err != nil {
		return nil, err
	}
	return res, tx.Commit()
}

// CopyMMOfficialToCustomer 从官方折扣一键复制给客户：只复制与 month 重叠的官方规则，区间原样保留（月中生效的不丢）。
// ratio 为空或 1 表示直接同值；否则 客户折扣 = 官方折扣 × ratio（四舍五入到 4 位，封顶 1.0）。
func CopyMMOfficialToCustomer(cfg PGConfig, customerID int64, month, ratio, actor string) (*MMCopyResult, error) {
	factor := MMDecFromInt(1)
	if s := strings.TrimSpace(ratio); s != "" {
		f, err := ParseMMDec(s)
		if err != nil || f.Sign() <= 0 {
			return nil, fmt.Errorf("折算比例必须是大于 0 的数字")
		}
		factor = f
	}
	return copyMMRules(cfg, "official-to-customer", MMOwnerOfficial, 0, customerID, month, factor, actor)
}

// CopyMMCustomerRules 客户间复制折扣配置（新客户参照老客户）。month 为空表示复制全部历史规则。
func CopyMMCustomerRules(cfg PGConfig, fromCustomer, toCustomer int64, month, actor string) (*MMCopyResult, error) {
	if fromCustomer == toCustomer {
		return nil, fmt.Errorf("来源客户与目标客户不能相同")
	}
	return copyMMRules(cfg, "customer-to-customer", MMOwnerCustomer, fromCustomer, toCustomer, month, MMDecFromInt(1), actor)
}

func copyMMRules(cfg PGConfig, kind, srcOwner string, srcCustomer, dstCustomer int64, month string, factor MMDec, actor string) (*MMCopyResult, error) {
	var ms, me string
	if month != "" {
		var err error
		if ms, me, err = mmMonthBounds(month); err != nil {
			return nil, err
		}
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockMMRules(tx); err != nil {
		return nil, err
	}
	all, err := loadMMRules(tx, "", -1)
	if err != nil {
		return nil, err
	}
	res := &MMCopyResult{Skipped: []string{}}
	var src []MMRule
	for _, r := range all {
		if r.OwnerType != srcOwner || r.CustomerID != srcCustomer {
			continue
		}
		if month != "" && !mmRangesOverlap(r.StartDate, r.EndDate, ms, me) {
			continue
		}
		src = append(src, r)
	}
	one := MMDecFromInt(1)
	for _, r := range src {
		disc := r.Discount
		if !factor.Equal(one) {
			disc = disc.Mul(factor).Round(4)
			if disc.Cmp(one) > 0 {
				disc = one
			}
			if disc.Cmp(MustMMDec("0.01")) < 0 {
				disc = MustMMDec("0.01")
			}
		}
		scope := r.Scope
		if r.OwnerType == MMOwnerOfficial && scope == MMScopeDefault {
			continue
		}
		in := MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: dstCustomer, Scope: scope, Kind: r.Kind, Target: r.Target,
			Discount: disc.Fixed(4), StartDate: r.StartDate, EndDate: r.EndDate, Note: r.Note}
		cand, err := mmNormalizeRule(in)
		if err != nil {
			return nil, err
		}
		if c := MMFindRuleConflict(all, cand); c != nil {
			label := r.Target
			if label == "" {
				label = "默认"
			}
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s「%s」%s：目标客户已有规则 #%d", mmScopeLabel(r.Scope), label, mmRuleRangeText(cand), c.ID))
			continue
		}
		saved, err := saveMMRuleTx(tx, in, actor, &all)
		if err != nil {
			return nil, err
		}
		res.Created = append(res.Created, *saved)
	}
	res.Count = len(res.Created)
	if err := mmAudit(tx, actor, "rule.copy_"+kind, fmt.Sprintf("customer#%d<-%d", dstCustomer, srcCustomer), nil,
		map[string]interface{}{"month": month, "factor": factor.Trim(6), "created": res.Count, "skipped": len(res.Skipped)}); err != nil {
		return nil, err
	}
	return res, tx.Commit()
}
