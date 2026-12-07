package billing

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// MiniMax 出账核心计算。纯函数（不碰数据库），输入是已加载好的数据，便于单测。
//
// 口径（必须严格遵守）：
//
//	客户结算 R = 结算原价 J × 客户折扣 Q
//	官方/达夫金额 P = J × 官方折扣 O
//	成本 N = 折后金额 − 已抵扣代金券
//	毛利（内部）= R − N
//
// 禁止用「折后金额」或「券后消耗」去乘客户折扣：官方账单里的折后金额已含上游折扣，
// 再乘客户折扣就是折上折（历史事故：某客户账单因此少算 35,029.28 元）。

const mmSettleEpsilon = "0.000001"

// MMLine 官方账单的一行（已入库的明细）。
type MMLine struct {
	ID         int64
	ImportID   int64
	SrcRow     int
	BizDate    string
	KeyID      string
	KeyNameRaw string
	Method     string
	Model      string
	InQty      MMDec
	OutQty     MMDec
	TotalQty   MMDec
	List       MMDec // 结算原价 J
	Disc       MMDec // 折后金额
	Rate       MMDec // 官方折扣率
	Voucher    MMDec // 已抵扣代金券
	Net        MMDec // 券后消耗
	ManualCust *MMDec
	ManualOff  *MMDec
	Flag       string
	Account    string
	Currency   string
}

// MMBillLine 计算后的一行。
type MMBillLine struct {
	MMLine
	KeyDisplay    string
	SeriesCode    string
	Q             MMDec // 客户折扣
	R             MMDec // 客户结算 = J × Q（精确值，落库时舍入到 6 位）
	O             MMDec // 官方折扣
	P             MMDec // 官方金额 = J × O
	N             MMDec // 成本 = 折后金额 − 已抵扣代金券
	RuleCust      int64
	RuleOff       int64
	CustUnmatched bool
	OffUnmatched  bool
	// CustNote 命中的客户折扣规则的备注（如「官方免费体验」）。写给客户看：进客户账单明细的「折扣备注」列和账单说明。
	CustNote string
}

// mmCleanNote 备注压成一行：去首尾空白，中间的换行 / 连续空白并成一个空格。
func mmCleanNote(s string) string { return strings.Join(strings.Fields(s), " ") }

// MMCalcLine 按口径计算一行。第二个返回值是断言错误：R 必须等于 J×Q。
func MMCalcLine(l MMLine, q, o MMDec) MMBillLine {
	b := MMBillLine{MMLine: l, Q: q, O: o}
	b.R = l.List.Mul(q)
	b.P = l.List.Mul(o)
	b.N = l.Disc.Sub(l.Voucher)
	return b
}

// MMAssertSettle 出账时对每一行断言 |R − J×Q| < 0.000001；不成立说明有人拿别的金额乘了折扣，
// 直接报错并定位行号，不允许静默修正。stored 是将要落库的值（6 位小数）。
func MMAssertSettle(idx int, l MMBillLine, stored MMDec) error {
	want := l.List.Mul(l.Q)
	if stored.Sub(want).Abs().Cmp(MustMMDec(mmSettleEpsilon)) >= 0 {
		return fmt.Errorf("第 %d 行（%s / Key %s / %s）客户结算金额 %s ≠ 结算原价 %s × 客户折扣 %s = %s，疑似折上折，已拒绝出账",
			idx, l.BizDate, l.KeyID, l.Model, stored.Fixed(6), l.List.Fixed(6), l.Q.Trim(6), want.Fixed(6))
	}
	return nil
}

// MMLineView 接口输出用的行（金额 4 位小数、用量去尾零，一律字符串）。
type MMLineView struct {
	LineNo        int    `json:"lineNo"`
	BizDate       string `json:"bizDate"`
	KeyID         string `json:"keyId"`
	KeyName       string `json:"keyName"`
	Account       string `json:"account"`
	Currency      string `json:"currency"`
	Method        string `json:"method"`
	Model         string `json:"model"`
	Series        string `json:"series"`
	InQty         string `json:"inQty"`
	OutQty        string `json:"outQty"`
	TotalQty      string `json:"totalQty"`
	List          string `json:"list"`
	Q             string `json:"q"`
	R             string `json:"r"`
	O             string `json:"o"`
	P             string `json:"p"`
	Cost          string `json:"cost"`
	Margin        string `json:"margin"`
	Flag          string `json:"flag"`
	CustUnmatched bool   `json:"custUnmatched"`
	OffUnmatched  bool   `json:"offUnmatched"`
	ManualCust    string `json:"manualCust,omitempty"`
	CustNote      string `json:"custNote,omitempty"`
}

// View 转成接口输出行。
func (b MMBillLine) View(lineNo int) MMLineView {
	v := MMLineView{
		LineNo: lineNo, BizDate: b.BizDate, KeyID: b.KeyID, KeyName: b.KeyDisplay, Account: b.Account, Currency: b.Currency,
		Method: b.Method, Model: b.Model, Series: b.SeriesCode,
		InQty: b.InQty.Trim(4), OutQty: b.OutQty.Trim(4), TotalQty: b.TotalQty.Trim(4),
		List: b.List.Fixed(4), Q: b.Q.Trim(4), R: b.R.Fixed(4), O: b.O.Trim(4), P: b.P.Fixed(4),
		Cost: b.N.Fixed(4), Margin: b.R.Sub(b.N).Fixed(4), Flag: b.Flag,
		CustUnmatched: b.CustUnmatched, OffUnmatched: b.OffUnmatched, CustNote: b.CustNote,
	}
	if b.ManualCust != nil {
		v.ManualCust = b.ManualCust.Trim(4)
	}
	return v
}

// MMKeySummary 按 Key 汇总。
type MMKeySummary struct {
	KeyID     string `json:"keyId"`
	KeyName   string `json:"keyName"`
	Account   string `json:"account"`
	Currency  string `json:"currency"`
	Rows      int    `json:"rows"`
	List      MMDec  `json:"list"`
	Settle    MMDec  `json:"settle"`
	Cost      MMDec  `json:"cost"`
	Margin    MMDec  `json:"margin"`
	DiscRate  string `json:"discRate"` // 综合折扣 = Σ结算 / Σ原价
	NegMargin bool   `json:"negMargin"`
}

// MMModelSummary 按模型汇总（折扣明细）。
type MMModelSummary struct {
	Model    string `json:"model"`
	Series   string `json:"series"`
	Account  string `json:"account"`
	Currency string `json:"currency"`
	Rows     int    `json:"rows"`
	List     MMDec  `json:"list"`
	Settle   MMDec  `json:"settle"`
	DiscRate string `json:"discRate"`
}

// MMAccountSummary 一个账户（币种）的汇总；国内 CNY、海外 USD 永不合并。
type MMAccountSummary struct {
	Account        string           `json:"account"`
	AccountLabel   string           `json:"accountLabel"`
	Currency       string           `json:"currency"`
	SettleCurrency string           `json:"settleCurrency"`
	FxRate         string           `json:"fxRate"`
	Rows           int              `json:"rows"`
	ListTotal      MMDec            `json:"listTotal"`
	SettleTotal    MMDec            `json:"settleTotal"`
	Saved          MMDec            `json:"saved"`    // 优惠金额 = 原价 − 结算
	DiscRate       string           `json:"discRate"` // 综合折扣
	Converted      MMDec            `json:"converted"`
	AdjustRows     int              `json:"adjustRows"`
	AdjustList     MMDec            `json:"adjustList"`
	AdjustSettle   MMDec            `json:"adjustSettle"`
	ZeroExcluded   int              `json:"zeroExcluded"`
	CostTotal      MMDec            `json:"costTotal"`
	Margin         MMDec            `json:"margin"`
	NegMargin      bool             `json:"negMargin"`
	ByKey          []MMKeySummary   `json:"byKey"`
	ByModel        []MMModelSummary `json:"byModel"`
}

func mmRate(num, den MMDec) string {
	q, ok := num.Quo(den)
	if !ok {
		return ""
	}
	return q.Fixed(4)
}

// MMSummarizeAccounts 把已计算的行汇总成各账户的统计。lines 里 flag=adjust 的单列，不进正常消耗合计。
// 合计一律用未舍入值累加（J×Q 的精确值），展示时才舍入。
func MMSummarizeAccounts(lines []MMBillLine, settleCurrency string, fx *MMDec, zeroExcluded map[string]int) []MMAccountSummary {
	type kacc struct {
		sum  MMKeySummary
		name string
	}
	byAcc := map[string]*MMAccountSummary{}
	keyAgg := map[string]map[string]*MMKeySummary{}
	modAgg := map[string]map[string]*MMModelSummary{}
	order := []string{}
	get := func(acc, cur string) *MMAccountSummary {
		if s, ok := byAcc[acc]; ok {
			return s
		}
		sc := settleCurrency
		if sc == "" {
			sc = cur // 客户没指定结算币种：各账户按原币种结算
		}
		s := &MMAccountSummary{Account: acc, AccountLabel: MMAccountLabel(acc), Currency: cur, SettleCurrency: sc,
			ByKey: []MMKeySummary{}, ByModel: []MMModelSummary{}}
		byAcc[acc] = s
		keyAgg[acc] = map[string]*MMKeySummary{}
		modAgg[acc] = map[string]*MMModelSummary{}
		order = append(order, acc)
		return s
	}
	for _, l := range lines {
		s := get(l.Account, l.Currency)
		if l.Flag == "adjust" {
			s.AdjustRows++
			s.AdjustList = s.AdjustList.Add(l.List)
			s.AdjustSettle = s.AdjustSettle.Add(l.R)
			continue
		}
		s.Rows++
		s.ListTotal = s.ListTotal.Add(l.List)
		s.SettleTotal = s.SettleTotal.Add(l.R)
		s.CostTotal = s.CostTotal.Add(l.N)

		k := keyAgg[l.Account][l.KeyID]
		if k == nil {
			k = &MMKeySummary{KeyID: l.KeyID, KeyName: l.KeyDisplay, Account: l.Account, Currency: l.Currency}
			keyAgg[l.Account][l.KeyID] = k
		}
		k.Rows++
		k.List, k.Settle, k.Cost = k.List.Add(l.List), k.Settle.Add(l.R), k.Cost.Add(l.N)

		m := modAgg[l.Account][l.Model]
		if m == nil {
			m = &MMModelSummary{Model: l.Model, Series: l.SeriesCode, Account: l.Account, Currency: l.Currency}
			modAgg[l.Account][l.Model] = m
		}
		m.Rows++
		m.List, m.Settle = m.List.Add(l.List), m.Settle.Add(l.R)
	}
	for acc, n := range zeroExcluded {
		if s, ok := byAcc[acc]; ok {
			s.ZeroExcluded = n
		}
	}
	sort.Strings(order)
	out := make([]MMAccountSummary, 0, len(order))
	for _, acc := range order {
		s := byAcc[acc]
		s.Saved = s.ListTotal.Sub(s.SettleTotal)
		s.DiscRate = mmRate(s.SettleTotal, s.ListTotal)
		s.Margin = s.SettleTotal.Sub(s.CostTotal)
		s.NegMargin = s.Margin.Sign() < 0
		if fx != nil && settleCurrency != "" && s.Currency != settleCurrency {
			s.FxRate = fx.Trim(6)
			s.Converted = s.SettleTotal.Mul(*fx)
		}
		for _, k := range keyAgg[acc] {
			k.DiscRate = mmRate(k.Settle, k.List)
			k.Margin = k.Settle.Sub(k.Cost)
			k.NegMargin = k.Margin.Sign() < 0
			s.ByKey = append(s.ByKey, *k)
		}
		sort.Slice(s.ByKey, func(i, j int) bool {
			if c := s.ByKey[i].List.Cmp(s.ByKey[j].List); c != 0 {
				return c > 0
			}
			return s.ByKey[i].KeyID < s.ByKey[j].KeyID
		})
		for _, m := range modAgg[acc] {
			m.DiscRate = mmRate(m.Settle, m.List)
			s.ByModel = append(s.ByModel, *m)
		}
		sort.Slice(s.ByModel, func(i, j int) bool {
			if c := s.ByModel[i].List.Cmp(s.ByModel[j].List); c != 0 {
				return c > 0
			}
			return s.ByModel[i].Model < s.ByModel[j].Model
		})
		out = append(out, *s)
	}
	return out
}

// ---------- 出账输入与预览 ----------

// MMImportMeta 参与本次出账的导入批次元信息。
type MMImportMeta struct {
	ID            int64
	Account       string
	Currency      string
	PeriodStart   string
	PeriodEnd     string
	RowCount      int
	ListTotal     MMDec
	OverviewTotal *MMDec
	FileName      string
}

// MMBillInput 出账所需的全部输入。
type MMBillInput struct {
	Customer     MMCustomer
	PeriodStart  string
	PeriodEnd    string
	IncludeZero  bool
	Lines        []MMLine          // 账期内全部导入明细（含其他客户 / 未绑定的）
	KeyOwner     map[string]int64  // key_id → 客户 ID，未绑定的不在 map 里
	OwnerNames   map[int64]string  // 客户 ID → 名称
	KeyNames     map[string]string // key_id → 现名 / 曾用名
	ModelSeries  map[string]string
	Rules        *MMRuleSet
	Imports      []MMImportMeta
	DBRowCount   int              // 数据库对账期内明细行数的独立计数
	DBListTotals map[string]MMDec // 各账户账期内结算原价的独立汇总（整批在账期内用导入时记下的明细合计，部分覆盖用 SQL 汇总）
	// 与账期重叠、但区间不同的已出账单（提示用）。
	OverlappingBills []string
	PriorVersion     int // 同客户同账期已有的最高版本，0 表示首次出账
}

// MMCheck 出账前校验项。
type MMCheck struct {
	Code      string   `json:"code"`
	Title     string   `json:"title"`
	Level     string   `json:"level"` // block 阻断 / confirm 需二次确认 / info 仅提示（内部）
	Passed    bool     `json:"passed"`
	Message   string   `json:"message"`
	ItemCount int      `json:"itemCount"`
	Items     []string `json:"items"`
}

// MMRowCounts 行数守恒各项。
type MMRowCounts struct {
	Imported     int `json:"imported"`     // 账期内导入明细总行数（数据库独立计数）
	Billed       int `json:"billed"`       // 出账行数（含调账行）
	Adjust       int `json:"adjust"`       // 其中调账/退款行
	ZeroExcluded int `json:"zeroExcluded"` // 零金额排除行数
	Unassigned   int `json:"unassigned"`   // 未绑定客户的 Key 的行
	OtherCust    int `json:"otherCust"`    // 其他客户的行
	AcctAdjust   int `json:"acctAdjust"`   // 账户级调账行（官方补偿，不属于任何 Key / 客户）
}

// MMBillPreview 出账预览。
type MMBillPreview struct {
	CustomerID   int64              `json:"customerId"`
	CustomerName string             `json:"customerName"`
	PeriodStart  string             `json:"periodStart"`
	PeriodEnd    string             `json:"periodEnd"`
	IncludeZero  bool               `json:"includeZero"`
	Accounts     []MMAccountSummary `json:"accounts"`
	Counts       MMRowCounts        `json:"counts"`
	Checks       []MMCheck          `json:"checks"`
	CanIssue     bool               `json:"canIssue"`
	NeedConfirm  []string           `json:"needConfirm"`
	NextVersion  int                `json:"nextVersion"`

	Lines []MMBillLine `json:"-"` // 出账行（含调账行，不含被排除的零金额行）
}

const mmMaxCheckItems = 300

func mmCheckItems(items []string) ([]string, int) {
	n := len(items)
	if n > mmMaxCheckItems {
		items = append(items[:mmMaxCheckItems:mmMaxCheckItems], fmt.Sprintf("……另有 %d 条未列出", n-mmMaxCheckItems))
	}
	return items, n
}

// MMComputeBill 计算预览并执行出账前校验。任何一行断言失败（折上折）直接返回错误。
func MMComputeBill(in MMBillInput) (*MMBillPreview, error) {
	cust := in.Customer
	p := &MMBillPreview{CustomerID: cust.ID, CustomerName: cust.Name, PeriodStart: in.PeriodStart, PeriodEnd: in.PeriodEnd,
		IncludeZero: in.IncludeZero, NextVersion: in.PriorVersion + 1, Checks: []MMCheck{}, NeedConfirm: []string{}}

	var fx *MMDec
	if cust.FxRate != "" && cust.Currency != "" {
		d, err := ParseMMDec(cust.FxRate)
		if err != nil {
			return nil, fmt.Errorf("客户汇率不合法: %w", err)
		}
		fx = &d
	}

	zeroEx := map[string]int{}
	var unmatched, offUnmatched, unassignedItems []string
	unassignedKeys := map[string]bool{}
	billed := []MMBillLine{}
	mineAccounts := map[string]string{}
	allList := map[string]MMDec{}
	unclassified := map[string]bool{}

	acctAdj := map[string]MMDec{}
	for _, l := range in.Lines {
		allList[l.Account] = allList[l.Account].Add(l.List)
		if l.KeyID == "" {
			// 账户级调账：官方对整个账户的补偿，不进任何客户的账单，也不算「未绑定的 Key」。
			p.Counts.AcctAdjust++
			acctAdj[l.Account] = acctAdj[l.Account].Add(l.Net)
			continue
		}
		owner := in.KeyOwner[l.KeyID]
		switch {
		case owner == 0:
			p.Counts.Unassigned++
			if !unassignedKeys[l.KeyID] {
				unassignedKeys[l.KeyID] = true
			}
			continue
		case owner != cust.ID:
			p.Counts.OtherCust++
			continue
		}
		mineAccounts[l.Account] = l.Currency

		l.Flag = MMLineFlag(l.List)
		if l.Flag == "zero" && !in.IncludeZero {
			p.Counts.ZeroExcluded++
			zeroEx[l.Account]++
			continue
		}
		series := in.ModelSeries[l.Model]
		if series == "" {
			series = MMSeriesUnclassified
		}
		if series == MMSeriesUnclassified {
			unclassified[l.Model] = true
		}
		cr := in.Rules.Match(MMOwnerCustomer, cust.ID, l.BizDate, l.Model, series)
		or := in.Rules.Match(MMOwnerOfficial, 0, l.BizDate, l.Model, series)
		q, cok := MMRuleDiscount(cr)
		o, ook := MMRuleDiscount(or)

		b := MMCalcLine(l, q, o)
		b.SeriesCode = series
		b.KeyDisplay = in.KeyNames[l.KeyID]
		if b.KeyDisplay == "" {
			b.KeyDisplay = l.KeyNameRaw
		}
		b.CustUnmatched, b.OffUnmatched = !cok, !ook
		if cr != nil {
			b.RuleCust = cr.ID
			b.CustNote = mmCleanNote(cr.Note)
		}
		if or != nil {
			b.RuleOff = or.ID
		}
		if err := MMAssertSettle(len(billed)+1, b, b.R.Round(6)); err != nil {
			return nil, err
		}
		if b.CustUnmatched && l.Flag != "zero" {
			unmatched = append(unmatched, fmt.Sprintf("%s ｜ Key %s（%s）｜ %s ｜ %s", l.BizDate, l.KeyID, b.KeyDisplay, l.Model, MMAccountLabel(l.Account)))
		}
		if b.OffUnmatched && l.Flag != "zero" {
			offUnmatched = append(offUnmatched, fmt.Sprintf("%s ｜ %s", l.BizDate, l.Model))
		}
		if l.Flag == "adjust" {
			p.Counts.Adjust++
		}
		billed = append(billed, b)
	}
	p.Lines = billed
	p.Counts.Billed = len(billed)
	p.Counts.Imported = in.DBRowCount
	p.Accounts = MMSummarizeAccounts(billed, cust.Currency, fx, zeroEx)

	add := func(c MMCheck) {
		items, n := mmCheckItems(c.Items)
		c.Items, c.ItemCount = items, n
		if c.Items == nil {
			c.Items = []string{}
		}
		p.Checks = append(p.Checks, c)
		if c.Passed {
			return
		}
		switch c.Level {
		case "block":
			p.CanIssue = false
		case "confirm":
			p.NeedConfirm = append(p.NeedConfirm, c.Code)
		}
	}
	p.CanIssue = true

	// 0. 有没有可出账的行
	add(MMCheck{Code: "no_lines", Title: "有可出账的消费", Level: "block", Passed: len(billed) > 0,
		Message: map[bool]string{true: fmt.Sprintf("共 %d 行", len(billed)), false: "该客户在此账期内没有可出账的消费行（Key 未绑定或账单未导入）"}[len(billed) > 0]})

	// 1. 行数守恒
	c := p.Counts
	sumRows := c.Billed + c.ZeroExcluded + c.Unassigned + c.OtherCust + c.AcctAdjust
	rowsMsg := fmt.Sprintf("导入行数 %d = 出账 %d（含调账 %d）+ 零金额排除 %d + 未绑定客户 %d + 其他客户 %d",
		c.Imported, c.Billed, c.Adjust, c.ZeroExcluded, c.Unassigned, c.OtherCust)
	if c.AcctAdjust > 0 {
		rowsMsg += fmt.Sprintf(" + 账户级调账 %d", c.AcctAdjust)
	}
	add(MMCheck{Code: "rows", Title: "行数守恒", Level: "block", Passed: c.Imported == sumRows,
		Message: fmt.Sprintf("%s = %d", rowsMsg, sumRows)})

	// 2. 金额守恒（容差 0.01）
	tol := MustMMDec("0.01")
	var amountItems []string
	accs := make([]string, 0, len(allList))
	for a := range allList {
		accs = append(accs, a)
	}
	sort.Strings(accs)
	for _, a := range accs {
		exp, ok := in.DBListTotals[a]
		if !ok {
			continue
		}
		if diff := allList[a].Sub(exp).Abs(); diff.Cmp(tol) > 0 {
			amountItems = append(amountItems, fmt.Sprintf("%s：当前明细行合计 %s ≠ 导入时的明细合计 %s（差 %s）",
				MMAccountLabel(a), allList[a].Fixed(4), exp.Fixed(4), diff.Fixed(4)))
		}
	}
	add(MMCheck{Code: "amount", Title: "金额守恒（Σ行结算原价 = 导入时的明细合计，容差 0.01）", Level: "block", Passed: len(amountItems) == 0,
		Message: map[bool]string{true: "各账户明细行合计与导入时一致，没有丢行或重复", false: "明细行合计与导入时不一致，库里的明细可能有行丢失或重复，请重新导入该账期"}[len(amountItems) == 0], Items: amountItems})

	// 2.1 与官方「总览」页的结算原价比对：对不上只需确认，不阻断。
	// 客户账单是按明细逐行算的，总览页只是官方自己的汇总；它对不上说明官方文件的总览与明细不一致（或总览版式变了），不该卡住出账。
	var overviewItems []string
	for _, m := range in.Imports {
		if _, mine := mineAccounts[m.Account]; !mine || m.OverviewTotal == nil {
			continue
		}
		if diff := m.ListTotal.Sub(*m.OverviewTotal).Abs(); diff.Cmp(tol) > 0 {
			overviewItems = append(overviewItems, fmt.Sprintf("%s 批次 #%d（%s ~ %s）：明细行合计 %s，总览页结算原价 %s（差 %s）",
				MMAccountLabel(m.Account), m.ID, m.PeriodStart, m.PeriodEnd, m.ListTotal.Fixed(4), m.OverviewTotal.Fixed(4), diff.Fixed(4)))
		}
	}
	add(MMCheck{Code: "overview", Title: "明细合计与官方账单「总览」页一致", Level: "confirm", Passed: len(overviewItems) == 0,
		Message: map[bool]string{true: "与总览页的结算原价一致（或文件里没有总览页）",
			false: "明细行合计与官方账单「总览」页的结算原价对不上。客户账单按明细逐行计算，不受影响；请核对官方文件后确认放行"}[len(overviewItems) == 0], Items: overviewItems})

	// 3. 导入批次账期重叠（会重复记账）
	var overlapItems []string
	for i := range in.Imports {
		for j := i + 1; j < len(in.Imports); j++ {
			a, b := in.Imports[i], in.Imports[j]
			if a.Account == b.Account && mmRangesOverlap(a.PeriodStart, a.PeriodEnd, b.PeriodStart, b.PeriodEnd) {
				overlapItems = append(overlapItems, fmt.Sprintf("%s：批次 #%d（%s ~ %s）与批次 #%d（%s ~ %s）账期重叠，同一天的消费会被记两次，请删除其一",
					MMAccountLabel(a.Account), a.ID, a.PeriodStart, a.PeriodEnd, b.ID, b.PeriodStart, b.PeriodEnd))
			}
		}
	}
	add(MMCheck{Code: "import_overlap", Title: "导入批次账期不重叠", Level: "block", Passed: len(overlapItems) == 0,
		Message: map[bool]string{true: "无重叠", false: "存在账期重叠的导入批次，不处理会重复记账"}[len(overlapItems) == 0], Items: overlapItems})

	// 4. 币种与汇率
	var fxItems []string
	for a, cur := range mineAccounts {
		if cust.Currency != "" && cur != cust.Currency && fx == nil {
			fxItems = append(fxItems, fmt.Sprintf("%s账户为 %s，客户按 %s 结算，但客户未配置汇率", MMAccountLabel(a), cur, cust.Currency))
		}
	}
	sort.Strings(fxItems)
	add(MMCheck{Code: "fx", Title: "跨币种汇率已配置", Level: "block", Passed: len(fxItems) == 0,
		Message: map[bool]string{true: "币种一致，或已配置汇率", false: "需要折算的账户缺汇率"}[len(fxItems) == 0], Items: fxItems})

	// 5. 账期被导入数据覆盖
	var covItems []string
	accKeys := make([]string, 0, len(mineAccounts))
	for a := range mineAccounts {
		accKeys = append(accKeys, a)
	}
	sort.Strings(accKeys)
	for _, a := range accKeys {
		if missing := mmUncoveredRanges(in.Imports, a, in.PeriodStart, in.PeriodEnd); len(missing) > 0 {
			covItems = append(covItems, fmt.Sprintf("%s账户缺少 %s 的导入数据", MMAccountLabel(a), strings.Join(missing, "、")))
		}
	}
	add(MMCheck{Code: "coverage", Title: "账期被已导入的官方账单完整覆盖", Level: "confirm", Passed: len(covItems) == 0,
		Message: map[bool]string{true: "账期内每一天都有导入数据", false: "账期有部分日期没有导入官方账单，出账金额可能偏少"}[len(covItems) == 0], Items: covItems})

	// 6. 折扣覆盖率 100%
	cov := "100%"
	if len(billed) > 0 {
		hit := 0
		for _, b := range billed {
			if !b.CustUnmatched {
				hit++
			}
		}
		cov = fmt.Sprintf("%d / %d 行已命中客户折扣规则", hit, len(billed))
	}
	add(MMCheck{Code: "unmatched", Title: "客户折扣覆盖率 100%", Level: "confirm", Passed: len(unmatched) == 0,
		Message: map[bool]string{true: cov, false: cov + "；未命中的行会按原价 1.0 计并标「未配置」，请补配折扣，或确认按原价出账"}[len(unmatched) == 0], Items: unmatched})

	// 6.1 客户折扣备注：会原样出现在客户账单里，含成本口径字样的必须先改掉。
	type noteAgg struct {
		rows int
		hits []string
	}
	notes := map[string]*noteAgg{}
	var noteOrder []string
	for _, b := range billed {
		if b.CustNote == "" {
			continue
		}
		n := notes[b.CustNote]
		if n == nil {
			n = &noteAgg{hits: mmScanNote(b.CustNote)}
			notes[b.CustNote] = n
			noteOrder = append(noteOrder, b.CustNote)
		}
		n.rows++
	}
	var noteShown, noteBad []string
	for _, t := range noteOrder {
		n := notes[t]
		noteShown = append(noteShown, fmt.Sprintf("「%s」（%d 行）", t, n.rows))
		if len(n.hits) > 0 {
			noteBad = append(noteBad, fmt.Sprintf("「%s」含「%s」（%d 行）", t, strings.Join(n.hits, "、"), n.rows))
		}
	}
	noteMsg := "没有带备注的客户折扣规则"
	switch {
	case len(noteBad) > 0:
		noteMsg = "以下备注含成本口径的字样，会原样出现在客户账单里，请到「客户折扣管理」改掉该规则的备注后再出账"
	case len(noteShown) > 0:
		noteMsg = "这些备注会显示在客户账单明细的「折扣备注」列和账单说明里：" + strings.Join(noteShown, "；")
	}
	add(MMCheck{Code: "cust_note", Title: "客户折扣备注可以给客户看", Level: "block", Passed: len(noteBad) == 0, Message: noteMsg, Items: noteBad})

	// 7. 未绑定客户的 Key 有消费
	for k := range unassignedKeys {
		unassignedItems = append(unassignedItems, fmt.Sprintf("Key %s（%s）", k, in.KeyNames[k]))
	}
	sort.Strings(unassignedItems)
	add(MMCheck{Code: "unbound", Title: "无未绑定客户的 Key 有消费", Level: "confirm", Passed: len(unassignedItems) == 0,
		Message: map[bool]string{true: "所有有消费的 Key 都已归属客户", false: fmt.Sprintf("账期内有 %d 个 Key 的 %d 行消费未归属任何客户，不会出现在任何客户账单里", len(unassignedItems), c.Unassigned)}[len(unassignedItems) == 0], Items: unassignedItems})

	// 8. 同客户账期重叠的已出账单
	add(MMCheck{Code: "bill_overlap", Title: "与已出账单账期不重叠", Level: "confirm", Passed: len(in.OverlappingBills) == 0,
		Message: map[bool]string{true: "无重叠的已出账单", false: "该客户已有账期重叠但区间不同的有效账单，累计出账可能与单月账单重复收费"}[len(in.OverlappingBills) == 0], Items: in.OverlappingBills})

	// 9. 调账 / 负数行（仅提示）
	var adjItems []string
	for _, b := range billed {
		if b.Flag == "adjust" {
			adjItems = append(adjItems, fmt.Sprintf("%s ｜ Key %s ｜ %s ｜ %s", b.BizDate, b.KeyID, b.Model, b.List.Fixed(4)))
		}
	}
	add(MMCheck{Code: "adjust", Title: "负数 / 调账行（单独标区，不进正常消耗合计）", Level: "info", Passed: len(adjItems) == 0,
		Message: map[bool]string{true: "无调账行", false: fmt.Sprintf("%d 行调账/退款，已单列，不计入正常消耗合计", len(adjItems))}[len(adjItems) == 0], Items: adjItems})

	// 9.1 账户级调账（仅内部提示）：官方对整个账户的补偿，与客户无关。
	if c.AcctAdjust > 0 {
		var items []string
		for _, a := range accs {
			if d, ok := acctAdj[a]; ok {
				items = append(items, fmt.Sprintf("%s账户：%s", MMAccountLabel(a), d.Fixed(4)))
			}
		}
		add(MMCheck{Code: "acct_adjust", Title: "内部：账户级调账（官方补偿）", Level: "info", Passed: false,
			Message: fmt.Sprintf("账期内有 %d 行账户级调账，不归属任何 Key，不进客户账单；与官方承诺价的差额见「盈亏核算」", c.AcctAdjust), Items: items})
	}

	// 10. 内部预警：毛利 < 0（仅内部可见）
	var marginItems []string
	for _, a := range p.Accounts {
		if a.NegMargin {
			marginItems = append(marginItems, fmt.Sprintf("客户「%s」%s账户毛利 %s %s", cust.Name, a.AccountLabel, a.Margin.Fixed(4), a.Currency))
		}
		for _, k := range a.ByKey {
			if k.NegMargin {
				marginItems = append(marginItems, fmt.Sprintf("Key %s（%s）毛利 %s %s", k.KeyID, k.KeyName, k.Margin.Fixed(4), a.Currency))
			}
		}
	}
	add(MMCheck{Code: "margin", Title: "内部预警：毛利 < 0（仅内部可见，不进客户账单）", Level: "info", Passed: len(marginItems) == 0,
		Message: map[bool]string{true: "无毛利为负的客户或 Key", false: "存在毛利为负的客户/Key，请核对折扣是否倒挂"}[len(marginItems) == 0], Items: marginItems})

	// 11. 官方折扣未配置（仅内部，影响毛利口径）
	add(MMCheck{Code: "official_unmatched", Title: "内部：官方折扣覆盖", Level: "info", Passed: len(offUnmatched) == 0,
		Message: map[bool]string{true: "官方折扣均已配置", false: fmt.Sprintf("%d 行未命中官方折扣（官方金额 P 按原价计），仅影响内部对账", len(offUnmatched))}[len(offUnmatched) == 0], Items: offUnmatched})

	if len(unclassified) > 0 {
		var ms []string
		for m := range unclassified {
			ms = append(ms, m)
		}
		sort.Strings(ms)
		add(MMCheck{Code: "unclassified", Title: "内部：模型已归类", Level: "info", Passed: false,
			Message: "以下模型还是「未分类」，系列级折扣对它们不生效，请到「账单信息提取」里归类", Items: ms})
	}
	return p, nil
}

// mmUncoveredRanges 返回账期内某账户没有被任何导入批次覆盖的日期区间文本。
func mmUncoveredRanges(imports []MMImportMeta, account, start, end string) []string {
	s, err1 := time.Parse("2006-01-02", start)
	e, err2 := time.Parse("2006-01-02", end)
	if err1 != nil || err2 != nil || e.Before(s) {
		return nil
	}
	var out []string
	var runStart, runEnd string
	flush := func() {
		if runStart == "" {
			return
		}
		if runStart == runEnd {
			out = append(out, runStart)
		} else {
			out = append(out, runStart+" ~ "+runEnd)
		}
		runStart, runEnd = "", ""
	}
	for d := s; !d.After(e); d = d.AddDate(0, 0, 1) {
		ds := d.Format("2006-01-02")
		covered := false
		for _, im := range imports {
			if im.Account == account && im.PeriodStart <= ds && ds <= im.PeriodEnd {
				covered = true
				break
			}
		}
		if covered {
			flush()
			continue
		}
		if runStart == "" {
			runStart = ds
		}
		runEnd = ds
	}
	flush()
	return out
}

// MMPeriodLabel 账期展示：整月显示 2026-11，否则显示起止日期。
func MMPeriodLabel(start, end string) string {
	s, err1 := time.Parse("2006-01-02", start)
	e, err2 := time.Parse("2006-01-02", end)
	if err1 == nil && err2 == nil && s.Day() == 1 && s.Year() == e.Year() && s.Month() == e.Month() && e.Day() == mmLastDayOfMonth(e) {
		return s.Format("2006-01")
	}
	return start + "~" + end
}
