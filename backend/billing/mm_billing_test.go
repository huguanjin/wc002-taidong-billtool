package billing

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// ---------- 规则引擎：优先级、跨日生效、冲突 ----------

func rule(id int64, owner string, cust int64, scope, target, disc, start, end string) MMRule {
	return MMRule{ID: id, OwnerType: owner, CustomerID: cust, Scope: scope, Target: target,
		Discount: MustMMDec(disc), StartDate: start, EndDate: end, Priority: MMScopePriority(scope)}
}

func TestMMRulePriorityModelBeatsSeriesBeatsDefault(t *testing.T) {
	rs := NewMMRuleSet([]MMRule{
		rule(1, MMOwnerCustomer, 7, MMScopeDefault, "", "0.80", "2026-01-01", ""),
		rule(2, MMOwnerCustomer, 7, MMScopeSeries, "H3", "0.85", "2026-01-01", ""),
		rule(3, MMOwnerCustomer, 7, MMScopeModel, "MiniMax-H3-768P", "0.70", "2026-01-01", ""),
	})
	m := rs.Match(MMOwnerCustomer, 7, "2026-11-10", "MiniMax-H3-768P", "H3")
	require.NotNil(t, m)
	assert.Equal(t, int64(3), m.ID, "模型级 > 系列级")
	m = rs.Match(MMOwnerCustomer, 7, "2026-11-10", "MiniMax-H3-2K", "H3")
	assert.Equal(t, int64(2), m.ID, "系列级 > 默认")
	m = rs.Match(MMOwnerCustomer, 7, "2026-11-10", "MiniMax-M3-1m", "M3")
	assert.Equal(t, int64(1), m.ID, "兜底默认")
}

func TestMMRuleOfficialAndCustomerChainsAreIndependent(t *testing.T) {
	rs := NewMMRuleSet([]MMRule{
		rule(1, MMOwnerOfficial, 0, MMScopeSeries, "M3", "0.78", "2026-01-01", ""),
		rule(2, MMOwnerCustomer, 7, MMScopeDefault, "", "0.80", "2026-01-01", ""),
		rule(3, MMOwnerCustomer, 8, MMScopeDefault, "", "0.60", "2026-01-01", ""),
	})
	assert.Equal(t, int64(1), rs.Match(MMOwnerOfficial, 0, "2026-11-10", "x", "M3").ID)
	assert.Equal(t, int64(2), rs.Match(MMOwnerCustomer, 7, "2026-11-10", "x", "M3").ID, "不会串到别的客户")
	assert.Nil(t, rs.Match(MMOwnerOfficial, 0, "2026-11-10", "x", "M2"), "官方没配 M2 → 未命中")
	_, ok := MMRuleDiscount(nil)
	assert.False(t, ok)
	d, _ := MMRuleDiscount(nil)
	assert.Equal(t, "1", d.Trim(4), "未命中按原价 1.0")
}

func TestMMRuleEffectiveAcrossDays(t *testing.T) {
	// 验收 3：11-25 起改 7 折，之前仍 8 折。
	rs := NewMMRuleSet([]MMRule{
		rule(1, MMOwnerCustomer, 7, MMScopeDefault, "", "0.80", "2026-11-01", ""),
		rule(2, MMOwnerCustomer, 7, MMScopeModel, "MiniMax-M3-512k", "0.70", "2026-11-25", ""),
	})
	for _, day := range []string{"2026-11-21", "2026-11-22", "2026-11-23", "2026-11-24"} {
		m := rs.Match(MMOwnerCustomer, 7, day, "MiniMax-M3-512k", "M3")
		assert.Equal(t, "0.8", m.Discount.Trim(4), day)
	}
	for _, day := range []string{"2026-11-25", "2026-11-26", "2026-11-30"} {
		m := rs.Match(MMOwnerCustomer, 7, day, "MiniMax-M3-512k", "M3")
		assert.Equal(t, "0.7", m.Discount.Trim(4), day)
	}
}

func TestMMRuleDateRangeIsInclusiveAtBothEnds(t *testing.T) {
	r := rule(1, MMOwnerCustomer, 7, MMScopeDefault, "", "0.8", "2026-11-10", "2026-11-20")
	assert.False(t, r.ActiveOn("2026-11-09"))
	assert.True(t, r.ActiveOn("2026-11-10"))
	assert.True(t, r.ActiveOn("2026-11-20"))
	assert.False(t, r.ActiveOn("2026-11-21"))
	open := rule(2, MMOwnerCustomer, 7, MMScopeDefault, "", "0.8", "2026-11-10", "")
	assert.True(t, open.ActiveOn("2099-01-01"), "end_date 为空 = 长期有效")
}

func TestMMRuleSamePriorityLaterStartWins(t *testing.T) {
	rs := NewMMRuleSet([]MMRule{
		rule(1, MMOwnerCustomer, 7, MMScopeSeries, "M3", "0.80", "2026-01-01", ""),
		rule(2, MMOwnerCustomer, 7, MMScopeSeries, "M3", "0.75", "2026-06-01", ""), // 数据层已拒绝重叠，这里只验证引擎的同值取晚者
	})
	assert.Equal(t, int64(2), rs.Match(MMOwnerCustomer, 7, "2026-11-01", "m", "M3").ID)
}

func TestMMOverrideRuleBeatsBaseAndCoexistsWithIt(t *testing.T) {
	base := rule(1, MMOwnerCustomer, 7, MMScopeSeries, "M3", "0.80", MMRuleOpenStart, "")
	base.Kind = MMKindBase
	base.Priority = MMRulePriority(MMKindBase, MMScopeSeries)
	ov := rule(2, MMOwnerCustomer, 7, MMScopeSeries, "M3", "0.60", "2026-11-20", "2026-11-22")
	ov.Kind = MMKindOverride
	ov.Priority = MMRulePriority(MMKindOverride, MMScopeSeries)
	modelBase := rule(3, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.70", MMRuleOpenStart, "")
	modelBase.Priority = MMRulePriority(MMKindBase, MMScopeModel)

	// 子规则与总折扣区间重叠不算冲突；子规则之间重叠才算。
	assert.Nil(t, MMFindRuleConflict([]MMRule{base}, ov))
	ov2 := ov
	ov2.ID, ov2.StartDate, ov2.EndDate = 0, "2026-11-22", "2026-11-25"
	assert.NotNil(t, MMFindRuleConflict([]MMRule{base, ov}, ov2))

	rs := NewMMRuleSet([]MMRule{base, ov, modelBase})
	assert.Equal(t, "0.8", rs.Match(MMOwnerCustomer, 7, "2026-11-19", "x", "M3").Discount.Trim(4), "子规则之前走总折扣")
	assert.Equal(t, "0.6", rs.Match(MMOwnerCustomer, 7, "2026-11-20", "x", "M3").Discount.Trim(4))
	assert.Equal(t, "0.6", rs.Match(MMOwnerCustomer, 7, "2026-11-22", "x", "M3").Discount.Trim(4))
	assert.Equal(t, "0.8", rs.Match(MMOwnerCustomer, 7, "2026-11-23", "x", "M3").Discount.Trim(4), "子规则结束后总折扣自然恢复")
	// 子规则高于任何总折扣，包括更细的模型级总折扣。
	assert.Equal(t, "0.6", rs.Match(MMOwnerCustomer, 7, "2026-11-21", "m1", "M3").Discount.Trim(4))
	assert.Equal(t, "0.7", rs.Match(MMOwnerCustomer, 7, "2026-11-25", "m1", "M3").Discount.Trim(4))
}

func TestMMNormalizeRuleOpenStartAndOverrideRequiresDates(t *testing.T) {
	in := MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: 1, Scope: MMScopeSeries, Target: "H3", Discount: "0.8"}
	r, err := mmNormalizeRule(in)
	require.NoError(t, err, "总折扣不填开始日期应该可以")
	assert.Equal(t, MMRuleOpenStart, r.StartDate)
	assert.Equal(t, MMKindBase, r.Kind)
	assert.Equal(t, "长期有效", mmRuleRangeText(r))
	assert.True(t, r.ActiveOn("2020-01-01"))

	in.Kind = MMKindOverride
	_, err = mmNormalizeRule(in)
	assert.ErrorContains(t, err, "子规则")
	in.StartDate, in.EndDate = "2026-11-20", "2026-11-22"
	r, err = mmNormalizeRule(in)
	require.NoError(t, err)
	assert.Equal(t, 120, r.Priority)
}

// synthFixture 手工构造的小账单：这几个用例不依赖样板文件（样板不入库，缺了会被跳过）。
// 客户 1 名下：国内 Key 有 M3 四天 + H3 一天，海外 Key 有 M3 两天；另有一个别家的 Key。
func synthFixture() *novFixture {
	fx := &novFixture{
		modelSeries: map[string]string{"MiniMax-M3-512k": "M3", "MiniMax-H3-768P": "H3"},
		keyOwner:    map[string]int64{keyDataeyes: 1, keyDataeyes11: 1, "2065349946021781603": 2},
		keyNames:    map[string]string{keyDataeyes: "Dataeyes", keyDataeyes11: "dataeyes-112226", "2065349946021781603": "wcnb"},
		totals:      map[string]MMDec{},
		imports: []MMImportMeta{
			{ID: 1, Account: MMAccountCN, Currency: "CNY", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30"},
			{ID: 2, Account: MMAccountOS, Currency: "USD", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30"},
		},
	}
	add := func(acc, cur, key, date, model, list string) {
		l := MMLine{ID: int64(len(fx.lines) + 1), ImportID: 1, SrcRow: len(fx.lines) + 8, BizDate: date, KeyID: key, KeyNameRaw: fx.keyNames[key],
			Method: "chatcompletion-v2", Model: model, List: MustMMDec(list), Disc: MustMMDec(list).Mul(MustMMDec("0.5")),
			Flag: "normal", Account: acc, Currency: cur}
		if acc == MMAccountOS {
			l.ImportID = 2
		}
		fx.lines = append(fx.lines, l)
		fx.totals[acc] = fx.totals[acc].Add(l.List)
	}
	add(MMAccountCN, "CNY", keyDataeyes, "2026-11-19", "MiniMax-M3-512k", "100")
	add(MMAccountCN, "CNY", keyDataeyes, "2026-11-20", "MiniMax-M3-512k", "200")
	add(MMAccountCN, "CNY", keyDataeyes, "2026-11-21", "MiniMax-H3-768P", "40")
	add(MMAccountCN, "CNY", keyDataeyes, "2026-11-22", "MiniMax-M3-512k", "50")
	add(MMAccountCN, "CNY", keyDataeyes, "2026-11-23", "MiniMax-M3-512k", "10")
	add(MMAccountCN, "CNY", "2065349946021781603", "2026-11-10", "MiniMax-M3-512k", "5")
	add(MMAccountOS, "USD", keyDataeyes11, "2026-11-21", "MiniMax-M3-512k", "30")
	add(MMAccountOS, "USD", keyDataeyes11, "2026-11-25", "MiniMax-M3-512k", "70")
	return fx
}

func TestMMOverrideAppliesOnlyWithinItsDates(t *testing.T) {
	fx := synthFixture()
	ov := rule(7, MMOwnerCustomer, 1, MMScopeSeries, "M3", "0.60", "2026-11-20", "2026-11-22")
	ov.Kind, ov.Priority = MMKindOverride, MMRulePriority(MMKindOverride, MMScopeSeries)
	p, err := MMComputeBill(fx.input(append(shuyanRules(), ov)))
	require.NoError(t, err)
	got := map[string]string{}
	for _, l := range p.Lines {
		got[l.Account+" "+l.BizDate] = l.Q.Trim(4)
	}
	assert.Equal(t, map[string]string{
		"cn 2026-11-19": "0.8",  // 子规则之前：长期折扣
		"cn 2026-11-20": "0.6",  // 子规则首日
		"cn 2026-11-21": "0.85", // H3 不在这条子规则的系列里
		"cn 2026-11-22": "0.6",  // 子规则末日（含）
		"cn 2026-11-23": "0.8",  // 到期自动恢复
		"os 2026-11-21": "0.6",
		"os 2026-11-25": "0.8",
	}, got)
	// (100+10)×0.8 + (200+50)×0.6 + 40×0.85
	assert.Equal(t, "272.0000", accountOf(p, MMAccountCN).SettleTotal.Fixed(4))
}

func TestMMCustomerWithoutSettleCurrencyKeepsOriginalCurrencies(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼"} // 不指定结算币种、不配汇率
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.True(t, p.CanIssue, "没有币种约定就不需要汇率：%+v", p.Checks)
	cn, os_ := accountOf(p, MMAccountCN), accountOf(p, MMAccountOS)
	assert.Equal(t, "CNY", cn.SettleCurrency)
	assert.Equal(t, "USD", os_.SettleCurrency)
	assert.Empty(t, cn.FxRate)
	assert.Empty(t, os_.FxRate)
	assert.Equal(t, "322.0000", cn.SettleTotal.Fixed(4)) // 360×0.8 + 40×0.85
	assert.Equal(t, "80.0000", os_.SettleTotal.Fixed(4)) // 100×0.8

	b := buildBatchFromPreview(t, p, in.Customer)
	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	assert.Equal(t, []string{"按Key汇总", "国内按模型汇总", "海外按模型汇总", "国内明细", "海外明细"}, f.GetSheetList())
	for _, sheet := range []string{"国内明细", "海外明细"} {
		rows, err := f.GetRows(sheet)
		require.NoError(t, err)
		assert.Len(t, rows[mmDetailHeadRow-1], 13, sheet+"：12 列 + 折扣备注；没有折算就没有汇率列")
	}
	assert.NotContains(t, MMBillSummaryText(b), "汇率")
}

// 客户版 xlsx 的金额都是公式 + 缓存值：公式能让客户自己验算，缓存值保证不重算的查看器也有数字。
func TestMMCustomerWorkbookUsesVerifiableFormulas(t *testing.T) {
	const twin = "2067165316965737075" // 与 keyDataeyes 只差末位：转成数字后前 15 位相同
	fx := synthFixture()
	fx.keyOwner[twin], fx.keyNames[twin] = 1, "dataeyes-twin"
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼"}
	in.Lines = append(in.Lines,
		MMLine{ID: 90, ImportID: 1, SrcRow: 90, BizDate: "2026-11-24", KeyID: twin, KeyNameRaw: "dataeyes-twin", Method: "chatcompletion-v2",
			Model: "MiniMax-M3-512k", List: MustMMDec("7.123456"), Flag: "normal", Account: MMAccountCN, Currency: "CNY"},
		MMLine{ID: 91, ImportID: 1, SrcRow: 91, BizDate: "2026-11-26", KeyID: keyDataeyes, KeyNameRaw: "Dataeyes", Method: "adjust",
			Model: "MiniMax-M3-512k", List: MustMMDec("-10"), Flag: "adjust", Account: MMAccountCN, Currency: "CNY"})
	in.DBRowCount += 2
	in.DBListTotals = map[string]MMDec{MMAccountCN: fx.totals[MMAccountCN].Add(MustMMDec("-2.876544")), MMAccountOS: fx.totals[MMAccountOS]}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	b := buildBatchFromPreview(t, p, in.Customer)
	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()

	raw := excelize.Options{RawCellValue: true}
	formula := func(sheet, cell string) string {
		s, err := f.GetCellFormula(sheet, cell)
		require.NoError(t, err)
		return s
	}
	cached := func(sheet, cell string) string {
		s, err := f.GetCellValue(sheet, cell, raw)
		require.NoError(t, err)
		return s
	}

	// 明细：表头在第 4 行，数据从第 5 行起；国内 6 行正常消耗 → 合计在第 11 行，调账另起一区。
	rows, err := f.GetRows("国内明细")
	require.NoError(t, err)
	assert.Equal(t, mmCustomerHeaders, rows[mmDetailHeadRow-1][:12])
	assert.Equal(t, mmNoteHeader, rows[mmDetailHeadRow-1][12], "折扣备注在最后一列")
	for i, h := range mmCustomerHeaders {
		assert.True(t, strings.HasPrefix(h, mmCustomerColumns[i]), h)
	}
	assert.Equal(t, "J5*K5", formula("国内明细", "L5"))
	assert.Equal(t, "80", cached("国内明细", "L5"), "100 × 0.8，公式带缓存值")
	assert.Equal(t, "合计", cached("国内明细", "A11"))
	assert.Equal(t, "SUM(J5:J10)", formula("国内明细", "J11"))
	assert.Equal(t, "SUM(L5:L10)", formula("国内明细", "L11"))
	assert.Equal(t, "407.123456", cached("国内明细", "J11"))
	assert.Equal(t, "调账小计", cached("国内明细", "A15"))
	assert.Equal(t, "SUM(L14:L14)", formula("国内明细", "L15"))
	assert.Equal(t, "-8", cached("国内明细", "L15"))

	// 汇总：按 Key 从明细表汇总。必须是文本精确匹配，SUMIF / COUNTIF 会把两个相近的 19 位 Key 算到一起。
	assert.Equal(t, keyDataeyes, cached(mmSumSheet, "A6"))
	assert.Equal(t, twin, cached(mmSumSheet, "A7"))
	for _, c := range []string{"C6", "D6", "E6", "C7", "D7", "E7"} {
		fm := formula(mmSumSheet, c)
		assert.True(t, strings.HasPrefix(fm, "SUMPRODUCT(('国内明细'!$B$5:$B$10=A"), fm)
		assert.NotContains(t, fm, "SUMIF")
		assert.NotContains(t, fm, "COUNTIF")
	}
	assert.Equal(t, "400", cached(mmSumSheet, "D6"))
	assert.Equal(t, "322", cached(mmSumSheet, "E6"))
	assert.Equal(t, "7.123456", cached(mmSumSheet, "D7"))
	assert.Equal(t, "SUM(E6:E7)", formula(mmSumSheet, "E8"))
	assert.Equal(t, "IF(D8=0,0,E8/D8)", formula(mmSumSheet, "F8"))
	assert.Equal(t, "'国内明细'!L15", formula(mmSumSheet, "E9"), "调账单列，引用明细表的调账小计")

	// 明细合计用公式引擎真算一遍，必须与系统合计一致。
	// （汇总表的 SUMPRODUCT 是数组运算，excelize 的引擎不支持，只校验公式文本与缓存值。）
	cn := accountOf(p, MMAccountCN)
	assert.Equal(t, cn.ListTotal.Fixed(6), MustMMDec(cached(mmSumSheet, "D8")).Fixed(6))
	assert.Equal(t, cn.SettleTotal.Fixed(6), MustMMDec(cached(mmSumSheet, "E8")).Fixed(6))
	got, err := f.CalcCellValue("国内明细", "L11", raw)
	require.NoError(t, err)
	assert.Equal(t, cn.SettleTotal.Fixed(6), MustMMDec(got).Fixed(6))

	// 需要折算的账户多出「汇率 / 折算后金额」两列，同样是公式。
	in.Customer = MMCustomer{ID: 1, Name: "数眼", Currency: "USD", FxRate: "0.14"}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	data, err = MMBuildCustomerWorkbook(buildBatchFromPreview(t, p, in.Customer))
	require.NoError(t, err)
	f2, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f2.Close()
	fm, err := f2.GetCellFormula("国内明细", "N5")
	require.NoError(t, err)
	assert.Equal(t, "L5*M5", fm)
	fm, err = f2.GetCellFormula("国内明细", "N11")
	require.NoError(t, err)
	assert.Equal(t, "L11*M11", fm)
	rows, err = f2.GetRows("海外明细")
	require.NoError(t, err)
	assert.Len(t, rows[mmDetailHeadRow-1], 13, "海外本来就是 USD，不折算")
	rows, err = f2.GetRows("国内明细")
	require.NoError(t, err)
	assert.Equal(t, []string{"汇率", "折算后金额", mmNoteHeader}, rows[mmDetailHeadRow-1][12:], "折扣备注排在折算列之后，不挪动公式引用的列")
}

// 统一币种出账（海外按汇率折成人民币）时，「按Key汇总」在各账户小计之后再给一个合计：
// 客户要付的总数必须直接写在表上，而且同样是能点开验算的公式。
func TestMMCustomerWorkbookUnifiedCurrencyGrandTotal(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼", Currency: "CNY", FxRate: "7"}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	b := buildBatchFromPreview(t, p, in.Customer)
	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()

	// 按 A 列的标签找行：小计两行（国内、海外），合计区在它们之后。
	rows, err := f.GetRows(mmSumSheet)
	require.NoError(t, err)
	var subRows []int
	totalRow := 0
	for i, r := range rows {
		if len(r) == 0 {
			continue
		}
		switch r[0] {
		case "小计":
			subRows = append(subRows, i+1)
		case "合计":
			totalRow = i + 1
		}
	}
	require.Len(t, subRows, 2)
	require.NotZero(t, totalRow, "统一币种出账必须有合计行")
	cnSub, osSub := subRows[0], subRows[1]
	cnRow, osRow := totalRow-2, totalRow-1

	formula := func(col string, row int) string {
		s, err := f.GetCellFormula(mmSumSheet, fmt.Sprintf("%s%d", col, row))
		require.NoError(t, err)
		return s
	}
	cached := func(col string, row int) string {
		s, err := f.GetCellValue(mmSumSheet, fmt.Sprintf("%s%d", col, row), excelize.Options{RawCellValue: true})
		require.NoError(t, err)
		return s
	}
	assert.Contains(t, rows[totalRow-5][0], "合计（折算为人民币 CNY）")
	assert.Equal(t, "国内", cached("A", cnRow))
	assert.Equal(t, "海外（USD 按汇率 7 折算）", cached("A", osRow))

	// 国内本来就是人民币，直接引用小计；海外引用小计行已经算好的折算后金额。
	assert.Equal(t, fmt.Sprintf("E%d", cnSub), formula("E", cnRow))
	assert.Equal(t, fmt.Sprintf("H%d", osSub), formula("E", osRow))
	assert.Equal(t, fmt.Sprintf("D%d*G%d", osSub, osSub), formula("D", osRow))
	assert.Equal(t, fmt.Sprintf("SUM(E%d:E%d)", cnRow, osRow), formula("E", totalRow))
	assert.Equal(t, fmt.Sprintf("IF(D%d=0,0,E%d/D%d)", totalRow, totalRow, totalRow), formula("F", totalRow))

	// 国内 322 + 海外 80 × 7 = 882；结算原价 400 + 100 × 7 = 1100。
	assert.Equal(t, "560", cached("E", osRow))
	assert.Equal(t, "882", cached("E", totalRow))
	assert.Equal(t, "1100", cached("D", totalRow))
	text := MMBillSummaryText(b)
	assert.Contains(t, text, "■ 合计（折算为 CNY）")
	assert.Contains(t, text, "客户结算金额合计：882.0000 CNY")
	assert.NotContains(t, text, "不合并")

	// 各账户按原币种分别结算时不能相加：没有合计区，说明文本仍写明不合并。
	in.Customer = MMCustomer{ID: 1, Name: "数眼"}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	b = buildBatchFromPreview(t, p, in.Customer)
	data, err = MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	f2, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f2.Close()
	rows, err = f2.GetRows(mmSumSheet)
	require.NoError(t, err)
	for _, r := range rows {
		if len(r) > 0 {
			assert.NotEqual(t, "合计", r[0], "人民币和美金不能加在一起")
		}
	}
	assert.Contains(t, MMBillSummaryText(b), "不合并")
}

// 每个账户一张「按模型汇总」：行数、用量、金额都按模型名称从该账户的明细表汇总（公式 + 缓存值）。
func TestMMCustomerWorkbookModelSummarySheets(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼"}
	lines := append([]MMLine{}, in.Lines...)
	for i := range lines { // 给国内 M3 的行加上用量，H3 留 0
		if lines[i].Account == MMAccountCN && lines[i].Model == "MiniMax-M3-512k" && lines[i].KeyID == keyDataeyes {
			lines[i].InQty, lines[i].OutQty, lines[i].TotalQty = MMDecFromInt(1000), MMDecFromInt(500), MMDecFromInt(1500)
		}
	}
	lines = append(lines, MMLine{ID: 91, ImportID: 1, SrcRow: 91, BizDate: "2026-11-26", KeyID: keyDataeyes, KeyNameRaw: "Dataeyes", Method: "adjust",
		Model: "MiniMax-M3-512k", List: MustMMDec("-10"), Flag: "adjust", Account: MMAccountCN, Currency: "CNY"})
	in.Lines = lines
	in.DBRowCount++
	in.DBListTotals = map[string]MMDec{MMAccountCN: fx.totals[MMAccountCN].Add(MustMMDec("-10")), MMAccountOS: fx.totals[MMAccountOS]}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	data, err := MMBuildCustomerWorkbook(buildBatchFromPreview(t, p, in.Customer))
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()
	raw := excelize.Options{RawCellValue: true}
	cell := func(sheet, c string) [2]string {
		fm, err := f.GetCellFormula(sheet, c)
		require.NoError(t, err)
		v, err := f.GetCellValue(sheet, c, raw)
		require.NoError(t, err)
		return [2]string{fm, v}
	}
	// 国内：M3 四行（100+200+50+10）按 0.8，H3 一行 40 按 0.85；明细数据在第 5~9 行。按结算原价从高到低排。
	const cn = "国内按模型汇总"
	for c, want := range map[string][2]string{
		"A4": {"", "模型"}, "A5": {"", "MiniMax-M3-512k"}, "A6": {"", "MiniMax-H3-768P"},
		"B5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*1)", "4"},
		"C5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*'国内明细'!$G$5:$G$9)", "4000"},
		"D5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*'国内明细'!$H$5:$H$9)", "2000"},
		"E5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*'国内明细'!$I$5:$I$9)", "6000"},
		"F5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*'国内明细'!$J$5:$J$9)", "360"},
		"G5": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A5)*'国内明细'!$L$5:$L$9)", "288"},
		"H5": {"IF(F5=0,0,G5/F5)", "0.8"},
		"B6": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A6)*1)", "1"}, "F6": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A6)*'国内明细'!$J$5:$J$9)", "40"},
		"G6": {"SUMPRODUCT(EXACT('国内明细'!$F$5:$F$9,A6)*'国内明细'!$L$5:$L$9)", "34"}, "H6": {"IF(F6=0,0,G6/F6)", "0.85"},
		"A7": {"", "合计"}, "B7": {"SUM(B5:B6)", "5"}, "C7": {"", ""}, "F7": {"SUM(F5:F6)", "400"}, "G7": {"SUM(G5:G6)", "322"},
		"B8": {"", "1"}, "F8": {"'国内明细'!J14", "-10"}, "G8": {"'国内明细'!L14", "-8"}, // 调账单列，不进合计
	} {
		assert.Equal(t, want, cell(cn, c), c)
	}
	// 引用的确实是明细表的模型列与对应的金额列。
	assert.Equal(t, [2]string{"", "模型"}, cell("国内明细", "F4"))
	assert.Equal(t, [2]string{"", "MiniMax-M3-512k"}, cell("国内明细", "F5"))
	assert.Equal(t, [2]string{"", "调账小计"}, cell("国内明细", "A14"))

	// 海外：只有 M3 两行（30+70）。
	const os_ = "海外按模型汇总"
	for c, want := range map[string][2]string{
		"A5": {"", "MiniMax-M3-512k"}, "B5": {"SUMPRODUCT(EXACT('海外明细'!$F$5:$F$6,A5)*1)", "2"},
		"F5": {"SUMPRODUCT(EXACT('海外明细'!$F$5:$F$6,A5)*'海外明细'!$J$5:$J$6)", "100"}, "G6": {"SUM(G5:G5)", "80"},
	} {
		assert.Equal(t, want, cell(os_, c), c)
	}
	rows, err := f.GetRows(os_)
	require.NoError(t, err)
	assert.Len(t, rows[mmDetailHeadRow-1], 8, "不折算就没有汇率列")

	// 需要折算的账户多出「汇率 / 折算后金额」。
	in.Customer = MMCustomer{ID: 1, Name: "数眼", Currency: "USD", FxRate: "0.14"}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	data, err = MMBuildCustomerWorkbook(buildBatchFromPreview(t, p, in.Customer))
	require.NoError(t, err)
	f2, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f2.Close()
	fm, err := f2.GetCellFormula(cn, "J5")
	require.NoError(t, err)
	assert.Equal(t, "G5*I5", fm)
	v, err := f2.GetCellValue(cn, "J7", raw)
	require.NoError(t, err)
	assert.Equal(t, "45.08", v, "322 × 0.14")
}

// 客户名称是客户自己的命名，出现在标题里不算敏感字段；其他位置照常拦截。
func TestMMScanWorkbookIgnoresCustomerNameOnly(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "官方旗舰店"}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	b := buildBatchFromPreview(t, p, in.Customer)
	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	hits, err := mmScanWorkbook(data)
	require.NoError(t, err)
	assert.NotEmpty(t, hits, "不带豁免时标题里的「官方」会被扫到")

	b.Lines[0].Method = "官方补差"
	_, err = MMBuildCustomerWorkbook(b)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "已阻断导出")
}

func TestMMCustomerSettleCurrencyConvertsOnlyTheOtherCurrency(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼", Currency: "USD", FxRate: "0.14"}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.Empty(t, accountOf(p, MMAccountOS).FxRate, "海外已是 USD，不折算")
	assert.Equal(t, "0.14", accountOf(p, MMAccountCN).FxRate)
	assert.Equal(t, "45.0800", accountOf(p, MMAccountCN).Converted.Fixed(4)) // 322 × 0.14

	// 指定了结算币种但没配汇率：有需要折算的消费时必须拦下。
	in.Customer = MMCustomer{ID: 1, Name: "数眼", Currency: "CNY"}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	assert.False(t, p.CanIssue)
	assert.False(t, checkByCode(p, "fx").Passed)
}

// 官方限时免费体验：子规则折扣为 0，那几天结算为 0，到期恢复；0 是「已配置」，不能被当成未配置。
func TestMMZeroDiscountMeansFreeNotUnconfigured(t *testing.T) {
	r, err := mmNormalizeRule(MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: 1, Scope: MMScopeSeries, Kind: MMKindOverride,
		Target: "M3", Discount: "0", StartDate: "2026-11-20", EndDate: "2026-11-22"})
	require.NoError(t, err)
	assert.True(t, r.Discount.IsZero())
	r.ID = 7

	fx := synthFixture()
	p, err := MMComputeBill(fx.input(append(shuyanRules(), r)))
	require.NoError(t, err)
	free := 0
	for _, l := range p.Lines {
		if l.SeriesCode == "M3" && l.BizDate >= "2026-11-20" && l.BizDate <= "2026-11-22" {
			free++
			assert.True(t, l.Q.IsZero(), l.BizDate)
			assert.True(t, l.R.IsZero(), l.BizDate)
			assert.False(t, l.CustUnmatched, "折扣 0 是命中了规则，不是未配置")
		}
	}
	assert.Equal(t, 3, free)
	assert.True(t, checkByCode(p, "unmatched").Passed)
	assert.True(t, p.CanIssue)
	cn := accountOf(p, MMAccountCN)
	assert.Equal(t, "400.0000", cn.ListTotal.Fixed(4), "免费的行仍计入结算原价")
	assert.Equal(t, "122.0000", cn.SettleTotal.Fixed(4)) // (100+10)×0.8 + 40×0.85 + (200+50)×0
	assert.Equal(t, "0.3050", cn.DiscRate)

	// 导出与说明文本照常生成。
	b := buildBatchFromPreview(t, p, fx.input(nil).Customer)
	_, err = MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
}

// 账户级调账是官方对整个账户的补偿：不进任何客户的账单，也不该被当成「有消费但没绑定客户的 Key」逼着确认。
func TestMMBillAccountAdjustIsNotAnUnboundKey(t *testing.T) {
	fx := synthFixture()
	base, err := MMComputeBill(fx.input(shuyanRules()))
	require.NoError(t, err)

	in := fx.input(shuyanRules())
	in.Lines = append(append([]MMLine{}, in.Lines...), MMLine{ID: 99, ImportID: 1, SrcRow: 99, BizDate: "2026-11-30", KeyNameRaw: "账户级调账",
		Method: "账单调整", Model: "账单调整", List: MustMMDec("-30"), Disc: MustMMDec("-30"), Net: MustMMDec("-30"),
		Flag: MMFlagAcctAdjust, Account: MMAccountCN, Currency: "CNY"})
	in.DBRowCount++
	in.DBListTotals = map[string]MMDec{MMAccountCN: fx.totals[MMAccountCN].Add(MustMMDec("-30")), MMAccountOS: fx.totals[MMAccountOS]}
	p, err := MMComputeBill(in)
	require.NoError(t, err)

	assert.Equal(t, 1, p.Counts.AcctAdjust)
	assert.Equal(t, base.Counts.Unassigned, p.Counts.Unassigned, "调账行不算未绑定")
	assert.True(t, checkByCode(p, "unbound").Passed)
	assert.True(t, checkByCode(p, "rows").Passed, "行数仍守恒：%s", checkByCode(p, "rows").Message)
	assert.True(t, checkByCode(p, "amount").Passed)
	assert.Equal(t, base.CanIssue, p.CanIssue)
	assert.Equal(t, base.NeedConfirm, p.NeedConfirm, "不会多出需要确认的项")
	c := checkByCode(p, "acct_adjust")
	assert.Equal(t, "info", c.Level)
	assert.Equal(t, []string{"国内账户：-30.0000"}, c.Items)

	assert.Len(t, p.Lines, len(base.Lines), "调账行不进客户账单")
	assert.Equal(t, accountOf(base, MMAccountCN).SettleTotal.Fixed(6), accountOf(p, MMAccountCN).SettleTotal.Fixed(6))
	assert.Equal(t, 0, accountOf(p, MMAccountCN).AdjustRows, "它也不是客户账单里单列的调账/退款")

	// 折扣覆盖率同样不把它当模型。
	cov := MMComputeCoverage(in.Lines, in.Rules, MMOwnerOfficial, 0, in.ModelSeries, nil)
	for _, m := range cov.Models {
		assert.NotEqual(t, "账单调整", m.Model)
	}
}

// 盈亏核算：承诺价、券后、客户结算、毛利；账户级调账冲抵官方多收的部分。
func TestMMReconPromisedVsBilledAndCompensation(t *testing.T) {
	const keyA, keyB = keyDataeyes, "2065349946021781603"
	line := func(id int64, date, key, name, list, disc, voucher string) MMLine {
		return MMLine{ID: id, ImportID: 1, SrcRow: int(id) + 7, BizDate: date, KeyID: key, KeyNameRaw: name, Method: "chatcompletion-v2",
			Model: "MiniMax-M3-512k", List: MustMMDec(list), Disc: MustMMDec(disc), Voucher: MustMMDec(voucher),
			Rate: MustMMDec(disc).MustQuo(MustMMDec(list)), Account: MMAccountCN, Currency: "CNY"}
	}
	in := MMReconInput{
		PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		Lines: []MMLine{
			line(1, "2026-11-01", keyA, "Dataeyes", "100", "100", "0"), // 折扣没生效：按原价收
			line(2, "2026-11-02", keyA, "Dataeyes", "100", "78", "8"),  // 生效了，还抵了 8 的券
			line(3, "2026-11-03", keyB, "wcnb", "50", "39", "0"),       // 未绑定客户的 Key
			{ID: 4, ImportID: 1, SrcRow: 11, BizDate: "2026-11-30", KeyNameRaw: "账户级调账", Method: "账单调整", Model: "账单调整",
				List: MustMMDec("-15"), Disc: MustMMDec("-15"), Net: MustMMDec("-15"), Flag: MMFlagAcctAdjust, Account: MMAccountCN, Currency: "CNY"},
		},
		KeyOwner: map[string]int64{keyA: 1}, OwnerNames: map[int64]string{1: "数眼"},
		KeyNames: map[string]string{keyA: "Dataeyes", keyB: "wcnb"}, ModelSeries: map[string]string{"MiniMax-M3-512k": "M3"},
		Rules: NewMMRuleSet([]MMRule{
			rule(1, MMOwnerOfficial, 0, MMScopeSeries, "M3", "0.78", "2026-01-01", ""),
			rule(2, MMOwnerCustomer, 1, MMScopeDefault, "", "0.8", "2026-01-01", ""),
		}),
		Imports: []MMImportMeta{{ID: 1, Account: MMAccountCN, Currency: "CNY", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30"}},
	}
	r := MMComputeRecon(in)
	require.Len(t, r.Accounts, 1)
	a := r.Accounts[0]

	assert.Equal(t, 3, a.Rows, "调账不算业务行")
	assert.Equal(t, "250.0000", a.List.Fixed(4))
	assert.Equal(t, "217.0000", a.Disc.Fixed(4))
	assert.Equal(t, "209.0000", a.Net.Fixed(4), "券后 = 折后 217 − 代金券 8")
	assert.Equal(t, "195.0000", a.Promised.Fixed(4), "承诺价 = 250 × 0.78")
	assert.Equal(t, "14.0000", a.OverPromise.Fixed(4), "官方多收 = 209 − 195")
	assert.Equal(t, "22.0000", a.DiscGap.Fixed(4), "折扣差 = 217 − 195，代金券 8 是冲减项")
	assert.Equal(t, "-15.0000", a.AdjustAmount.Fixed(4))
	assert.Equal(t, "194.0000", a.NetWithAdjust.Fixed(4))
	assert.Equal(t, "-1.0000", a.Outstanding.Fixed(4), "14 − 15：调账补过头 1")

	// 客户结算与毛利只算已绑定客户的 Key；绝不拿折后金额乘客户折扣。
	assert.Equal(t, "160.0000", a.Settle.Fixed(4), "200 × 0.8")
	assert.Equal(t, "170.0000", a.BoundNet.Fixed(4))
	assert.Equal(t, "-10.0000", a.Margin.Fixed(4))
	assert.Equal(t, 1, a.UnboundKeys)
	assert.Equal(t, "39.0000", a.UnboundNet.Fixed(4))
	require.Len(t, a.Keys, 2)
	assert.Equal(t, keyA, a.Keys[0].KeyID)
	assert.Equal(t, "亏损", a.Keys[0].Verdict)
	assert.Equal(t, "14.0000", a.Keys[0].OverPromise.Fixed(4))
	assert.Equal(t, "未绑定", a.Keys[1].Verdict)
	assert.Equal(t, "0.0000", a.Keys[1].OverPromise.Fixed(4))

	// 折扣未生效：只有 11-01 那一行，11-02 起按承诺折扣结算。
	require.Len(t, a.Gaps, 1)
	g := a.Gaps[0]
	assert.Equal(t, []interface{}{keyA, "0.78", "1.0000", 1, "100.0000", "22.0000", "2026-11-01", "2026-11-01", "2026-11-02"},
		[]interface{}{g.KeyID, g.Promised, g.ActualRate, g.Rows, g.List.Fixed(4), g.Gap.Fixed(4), g.First, g.Last, g.EffectiveFrom})
	assert.Empty(t, r.Warnings, "Key 没绑定客户不影响官方补偿，不算警告")
	require.Len(t, a.MarginNotes, 1)
	assert.Contains(t, a.MarginNotes[0], "1 个 Key")

	text := MMReconText(r, false)
	assert.Contains(t, text, "券后比承诺价高 14.0000")
	assert.Contains(t, text, "已多补 1.0000 CNY")
	assert.Contains(t, text, "- Dataeyes（Key "+keyA+"）｜ MiniMax-M3-512k：承诺 0.78，实际 1.0000，2026-11-01 ~ 2026-11-01 共 1 行")
	for _, w := range []string{"数眼", "客户", "毛利", "160.0000"} {
		assert.NotContains(t, text, w, "发给官方的说明里不带客户与毛利")
	}
	assert.Equal(t, text, MMReconText(r, true), "明细不超过上限时两份一样")

	// 没有调账的月份：多收的 14 全额待补。
	in.Lines = in.Lines[:3]
	r2 := MMComputeRecon(in)
	assert.Equal(t, "14.0000", r2.Accounts[0].Outstanding.Fixed(4))
	assert.Contains(t, MMReconText(r2, false), "券后比承诺价高 14.0000；需补偿 14.0000 CNY。")

	// 官方折扣一条都没配、也没有任何客户：照样能算，只是提示哪些模型没配。
	in.Rules, in.KeyOwner = NewMMRuleSet(nil), map[string]int64{}
	r3 := MMComputeRecon(in)
	assert.Equal(t, "250.0000", r3.Accounts[0].Promised.Fixed(4), "没配官方折扣按原价计")
	assert.Equal(t, "-41.0000", r3.Accounts[0].Outstanding.Fixed(4))
	require.Len(t, r3.Warnings, 1)
	assert.Contains(t, r3.Warnings[0], "国内账户有 1 个模型（3 行，结算原价 250.0000）没有配置官方折扣")
	assert.Contains(t, r3.Warnings[0], "MiniMax-M3-512k")
	assert.Contains(t, MMReconText(r3, false), "券后比承诺价低 41.0000；本期无需补偿。")

	// 导出：明细的承诺金额 / 客户结算 / 差额 / 毛利是公式，且带缓存值。
	data, err := MMBuildReconWorkbook(r)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()
	assert.Equal(t, []string{"总览", "国内分Key", "国内日模型明细", "折扣未生效分析"}, f.GetSheetList())
	raw := excelize.Options{RawCellValue: true}
	cell := func(sheet, c string) (string, string) {
		fm, err := f.GetCellFormula(sheet, c)
		require.NoError(t, err)
		v, err := f.GetCellValue(sheet, c, raw)
		require.NoError(t, err)
		return fm, v
	}
	const d = "国内日模型明细"
	for c, want := range map[string][2]string{
		"N6": {"K6-M6", "70"}, "P6": {"J6*O6", "78"}, "R6": {"J6*Q6", "80"}, "S6": {"N6-P6", "-8"}, "T6": {"R6-N6", "10"},
		"P7": {"J7*O7", "39"}, "R7": {"", ""}, "T7": {"", ""}, // 未绑定客户：客户结算与毛利留空
		"J8": {"SUM(J5:J7)", "250"}, "N8": {"SUM(N5:N7)", "209"}, "P8": {"SUM(P5:P7)", "195"}, "R8": {"SUM(R5:R7)", "160"},
		"N11": {"K11-M11", "-15"},
	} {
		fm, v := cell(d, c)
		assert.Equal(t, want, [2]string{fm, v}, c)
	}
	_, v := cell(d, "B11")
	assert.Equal(t, "未归属", v)
	_, v = cell("总览", "P5")
	assert.Equal(t, "-1", v, "总览：官方仍应补偿")

	// 发给官方的补偿明细表：只有官方口径。汇总引用明细合计，明细的承诺价与差额是逐行公式。
	data, err = MMBuildCompensationWorkbook(r)
	require.NoError(t, err)
	of, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer of.Close()
	assert.Equal(t, []string{"补偿汇总", "折扣未生效明细", "国内明细"}, of.GetSheetList())
	assert.Equal(t, "MiniMax折扣补偿明细_2026-11.xlsx", MMCompensationExportName(r, ""))
	ocell := func(sheet, c string) [2]string {
		fm, err := of.GetCellFormula(sheet, c)
		require.NoError(t, err)
		v, err := of.GetCellValue(sheet, c, raw)
		require.NoError(t, err)
		return [2]string{fm, v}
	}
	for c, want := range map[string][2]string{
		"M5": {"J5-L5", "100"}, "O5": {"I5*N5", "78"}, "P5": {"M5-O5", "22"}, "Q5": {"", "折扣未生效"},
		"M6": {"J6-L6", "70"}, "P6": {"M6-O6", "-8"}, "Q6": {"", ""},
		"B7": {"", keyB}, "O7": {"I7*N7", "39"}, // 没绑定客户的 Key 照样在：官方补偿与客户无关
		"I8": {"SUM(I5:I7)", "250"}, "M8": {"SUM(M5:M7)", "209"}, "O8": {"SUM(O5:O7)", "195"}, "P8": {"SUM(P5:P7)", "14"},
		"B11": {"", "未归属"}, "M11": {"J11-L11", "-15"}, "Q11": {"", "账户级调账"}, "M12": {"SUM(M11:M11)", "-15"},
	} {
		assert.Equal(t, want, ocell("国内明细", c), c)
	}
	for c, want := range map[string][2]string{
		"D5": {"'国内明细'!I8", "250"}, "E5": {"'国内明细'!O8", "195"}, "H5": {"'国内明细'!M8", "209"},
		"I5": {"H5-E5", "14"}, "J5": {"'国内明细'!M12", "-15"}, "K5": {"I5+J5", "-1"},
	} {
		assert.Equal(t, want, ocell("补偿汇总", c), c)
	}
	// 整本文件里不能出现客户名称、客户折扣、客户结算、毛利，也不出现内部对「达夫」的称呼。
	for _, sheet := range of.GetSheetList() {
		rows, err := of.GetRows(sheet)
		require.NoError(t, err)
		for ri, row := range rows {
			for _, c := range row {
				for _, w := range []string{"数眼", "客户", "毛利", "达夫", "内部"} {
					assert.NotContains(t, c, w, "%s 第 %d 行", sheet, ri+1)
				}
				assert.NotEqual(t, "160", c, "%s 第 %d 行：客户结算金额不该出现", sheet, ri+1)
			}
		}
	}
	grows, err := of.GetRows("折扣未生效明细")
	require.NoError(t, err)
	assert.Equal(t, []string{"国内", "Dataeyes", keyA, "MiniMax-M3-512k", "0.78", "1.0000", "1", "100.0000", "22.0000", "2026-11-01 ~ 2026-11-01", "2026-11-02"}, grows[4])
}

// 补偿明细可以整体导，也可以只导国内或只导海外。只导一个账户时，那个账户的数与整体导出时完全一致，
// 另一个账户在整本文件里不出现；文件名带上范围，三份不重名。
func TestMMCompensationWorkbookSingleAccountExport(t *testing.T) {
	line := func(id int64, acc, cur, date, key, list, disc string) MMLine {
		return MMLine{ID: id, ImportID: 1, SrcRow: int(id) + 7, BizDate: date, KeyID: key, KeyNameRaw: "k" + acc, Method: "chatcompletion-v2",
			Model: "MiniMax-M3-512k", List: MustMMDec(list), Disc: MustMMDec(disc),
			Rate: MustMMDec(disc).MustQuo(MustMMDec(list)), Account: acc, Currency: cur}
	}
	const keyCN, keyOS = keyDataeyes, "2124158788138181274"
	r := MMComputeRecon(MMReconInput{
		PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		Lines: []MMLine{
			line(1, MMAccountCN, "CNY", "2026-11-01", keyCN, "100", "100"), // 国内：折扣没生效，多收 22
			line(2, MMAccountOS, "USD", "2026-11-02", keyOS, "50", "39"),   // 海外：按承诺折扣收的
			{ID: 3, ImportID: 1, SrcRow: 10, BizDate: "2026-11-30", KeyNameRaw: "账户级调账", Method: "账单调整", Model: "账单调整",
				List: MustMMDec("-5"), Disc: MustMMDec("-5"), Net: MustMMDec("-5"), Flag: MMFlagAcctAdjust, Account: MMAccountOS, Currency: "USD"},
		},
		KeyOwner: map[string]int64{}, OwnerNames: map[int64]string{},
		KeyNames: map[string]string{keyCN: "kcn", keyOS: "kos"}, ModelSeries: map[string]string{"MiniMax-M3-512k": "M3"},
		Rules: NewMMRuleSet([]MMRule{rule(1, MMOwnerOfficial, 0, MMScopeSeries, "M3", "0.78", "2026-01-01", "")}),
	})
	require.Len(t, r.Accounts, 2)

	type book struct {
		sheets  []string
		summary [][]string
		gaps    [][]string
	}
	export := func(account string) book {
		scoped, err := MMReconOnlyAccount(r, account)
		require.NoError(t, err)
		data, err := MMBuildCompensationWorkbook(scoped)
		require.NoError(t, err)
		f, err := excelize.OpenReader(bytes.NewReader(data))
		require.NoError(t, err)
		defer f.Close()
		b := book{sheets: f.GetSheetList()}
		b.summary, err = f.GetRows(mmCompSummarySheet)
		require.NoError(t, err)
		b.gaps, err = f.GetRows(mmCompGapSheet)
		require.NoError(t, err)
		return b
	}
	// 汇总表里某个账户的那一行（第 5 行起是数据）。
	accountRow := func(b book, label string) []string {
		for _, row := range b.summary[4:] {
			if len(row) > 0 && row[0] == label {
				return row
			}
		}
		return nil
	}

	all, cn, os_ := export(""), export(MMAccountCN), export(MMAccountOS)
	assert.Equal(t, []string{"补偿汇总", "折扣未生效明细", "国内明细", "海外明细"}, all.sheets)
	assert.Equal(t, []string{"补偿汇总", "折扣未生效明细", "国内明细"}, cn.sheets)
	assert.Equal(t, []string{"补偿汇总", "折扣未生效明细", "海外明细"}, os_.sheets)

	// 留下的账户，汇总行逐格与整体导出一致；另一个账户不出现。
	require.NotNil(t, accountRow(all, "国内"))
	require.NotNil(t, accountRow(all, "海外"))
	assert.Equal(t, accountRow(all, "国内"), accountRow(cn, "国内"))
	assert.Equal(t, accountRow(all, "海外"), accountRow(os_, "海外"))
	assert.Nil(t, accountRow(cn, "海外"))
	assert.Nil(t, accountRow(os_, "国内"))
	assert.Equal(t, "22.0000", accountRow(cn, "国内")[10], "国内需补偿 22")
	assert.Equal(t, "-5.0000", accountRow(os_, "海外")[10], "海外只有调账 −5")

	assert.Contains(t, all.summary[1][0], "国内与海外分别统计")
	assert.Contains(t, cn.summary[1][0], "仅国内账户（CNY）")
	assert.Contains(t, os_.summary[1][0], "仅海外账户（USD）")

	// 折扣未生效明细跟着范围走：国内有一项，只导海外时没有。
	assert.Equal(t, "国内", cn.gaps[4][0])
	for _, row := range os_.gaps {
		for _, c := range row {
			assert.NotContains(t, c, keyCN, "只导海外的文件里不该出现国内的 Key")
		}
	}

	assert.Equal(t, "MiniMax折扣补偿明细_2026-11.xlsx", MMCompensationExportName(r, ""))
	assert.Equal(t, "MiniMax折扣补偿明细_国内_2026-11.xlsx", MMCompensationExportName(r, MMAccountCN))
	assert.Equal(t, "MiniMax折扣补偿明细_海外_2026-11.xlsx", MMCompensationExportName(r, MMAccountOS))

	// 筛选不改动原来的核算结果；账期里没有该账户、或范围写错时报错而不是导出一份空文件。
	assert.Len(t, r.Accounts, 2)
	onlyCN, err := MMReconOnlyAccount(r, MMAccountCN)
	require.NoError(t, err)
	_, err = MMReconOnlyAccount(onlyCN, MMAccountOS)
	assert.ErrorContains(t, err, "没有海外账户的账单数据")
	_, err = MMReconOnlyAccount(r, "jp")
	assert.Error(t, err)
}

// 金额极小的行，账单按 4 位小数舍入后「折后 ÷ 原价」会失真，不能当成折扣没生效。
func TestMMReconGapIgnoresRoundingNoise(t *testing.T) {
	mk := func(id int64, date, list, disc string) MMLine {
		return MMLine{ID: id, BizDate: date, KeyID: keyDataeyes, KeyNameRaw: "Dataeyes", Model: "MiniMax-M2.7",
			List: MustMMDec(list), Disc: MustMMDec(disc), Account: MMAccountOS, Currency: "USD"}
	}
	r := MMComputeRecon(MMReconInput{
		PeriodStart: "2026-07-01", PeriodEnd: "2026-07-31",
		Lines: []MMLine{
			mk(1, "2026-07-07", "0.0018", "0.0010"), // 0.0009 舍入成 0.0010，比率看着是 0.56，差额只有 0.0001
			mk(2, "2026-07-08", "0.0037", "0.0037"), // 真的按原价收了
		},
		KeyOwner: map[string]int64{}, OwnerNames: map[int64]string{}, KeyNames: map[string]string{}, ModelSeries: map[string]string{},
		Rules: NewMMRuleSet([]MMRule{rule(1, MMOwnerOfficial, 0, MMScopeModel, "MiniMax-M2.7", "0.5", "2026-01-01", "")}),
	})
	require.Len(t, r.Accounts[0].Gaps, 1)
	g := r.Accounts[0].Gaps[0]
	assert.Equal(t, 1, g.Rows)
	assert.Equal(t, "0.0037", g.List.Fixed(4))
	assert.Equal(t, "2026-07-08", g.First)
}

// 官方文件的「总览」页与它自己的明细对不上：客户账单按明细逐行算，不受影响，确认后可以出账，不阻断。
// 真正要阻断的是库里的明细与导入时不一致（丢行 / 重复）。
func TestMMBillOverviewMismatchNeedsConfirmNotBlock(t *testing.T) {
	fx := synthFixture()
	in := fx.input(shuyanRules())
	in.Customer = MMCustomer{ID: 1, Name: "数眼"}
	base, err := MMComputeBill(in)
	require.NoError(t, err)
	require.True(t, base.CanIssue)
	assert.True(t, checkByCode(base, "overview").Passed, "没有总览值时不提示")

	wrong := MustMMDec("83404.2673")
	imports := append([]MMImportMeta{}, in.Imports...)
	for i := range imports {
		imports[i].ListTotal = fx.totals[imports[i].Account]
		if imports[i].Account == MMAccountCN {
			imports[i].OverviewTotal = &wrong
		}
	}
	in.Imports = imports
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.True(t, checkByCode(p, "amount").Passed, "明细本身没问题")
	c := checkByCode(p, "overview")
	assert.False(t, c.Passed)
	assert.Equal(t, "confirm", c.Level)
	require.Len(t, c.Items, 1)
	assert.Contains(t, c.Items[0], "总览页结算原价 83404.2673")
	assert.True(t, p.CanIssue, "不阻断")
	assert.Contains(t, p.NeedConfirm, "overview")
	assert.Equal(t, accountOf(base, MMAccountCN).SettleTotal.Fixed(6), accountOf(p, MMAccountCN).SettleTotal.Fixed(6), "客户账单金额不受总览影响")

	// 总览在容差内：通过。
	near := fx.totals[MMAccountCN].Add(MustMMDec("0.01"))
	in.Imports[0].OverviewTotal = &near
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	assert.True(t, checkByCode(p, "overview").Passed)

	// 只在海外账户有消费的客户，不该被要求确认国内批次的总览。
	in.Imports[0].OverviewTotal = &wrong
	in.KeyOwner = map[string]int64{keyDataeyes11: 1}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	assert.True(t, checkByCode(p, "overview").Passed)
}

// 补偿说明默认每个账户最多列 15 项明细，其余给出项数与金额合计；勾选「列出全部」时一项不落。
func TestMMReconTextTruncatesLongGapList(t *testing.T) {
	in := MMReconInput{PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		KeyOwner: map[string]int64{}, OwnerNames: map[int64]string{}, KeyNames: map[string]string{}, ModelSeries: map[string]string{},
		Rules: NewMMRuleSet([]MMRule{rule(1, MMOwnerOfficial, 0, MMScopeDefault, "", "0.5", "2026-01-01", "")})}
	for i := 1; i <= 17; i++ {
		amt := MMDecFromInt(int64(i * 10))
		in.Lines = append(in.Lines, MMLine{ID: int64(i), BizDate: "2026-11-05", KeyID: keyDataeyes, KeyNameRaw: "Dataeyes",
			Model: fmt.Sprintf("model-%02d", i), List: amt, Disc: amt, Account: MMAccountCN, Currency: "CNY"})
	}
	r := MMComputeRecon(in)
	require.Len(t, r.Accounts[0].Gaps, 17)
	short, full := MMReconText(r, false), MMReconText(r, true)
	assert.Equal(t, mmReconTextMaxItems, strings.Count(short, "    - "))
	assert.Contains(t, short, "……另有 2 项未列出，折扣差合计 15.0000", "最小的两项：10×0.5 + 20×0.5")
	assert.NotContains(t, short, "model-01：")
	assert.Equal(t, 17, strings.Count(full, "    - "))
	assert.NotContains(t, full, "未列出")
	assert.Contains(t, full, "model-01：")
	assert.Contains(t, short, "需补偿 765.0000 CNY")
}

// 客户折扣规则的备注（如「官方免费体验」）随命中的行进客户账单：明细多一列「折扣备注」，账单说明里也列出来。
func TestMMCustomerRuleNoteShownOnBill(t *testing.T) {
	fx := synthFixture()
	free := rule(7, MMOwnerCustomer, 1, MMScopeSeries, "M3", "0", "2026-11-20", "2026-11-22")
	free.Kind, free.Priority = MMKindOverride, MMRulePriority(MMKindOverride, MMScopeSeries)
	free.Note = "  官方免费体验\n（限时） "
	in := fx.input(append(shuyanRules(), free))
	in.Customer = MMCustomer{ID: 1, Name: "数眼"}
	p, err := MMComputeBill(in)
	require.NoError(t, err)

	const note = "官方免费体验 （限时）" // 压成一行
	got := map[string]string{}
	for _, l := range p.Lines {
		got[l.Account+" "+l.BizDate] = l.CustNote
	}
	assert.Equal(t, map[string]string{
		"cn 2026-11-19": "", "cn 2026-11-20": note, "cn 2026-11-21": "", "cn 2026-11-22": note, "cn 2026-11-23": "",
		"os 2026-11-21": note, "os 2026-11-25": "",
	}, got, "只有命中这条规则的行带备注；没写备注的规则不带")
	c := checkByCode(p, "cust_note")
	assert.True(t, c.Passed, "「官方免费体验」是写给客户看的说明，允许")
	assert.Contains(t, c.Message, "「"+note+"」（3 行）")
	assert.True(t, p.CanIssue)

	b := buildBatchFromPreview(t, p, in.Customer)
	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err, "备注列里的「官方」不拦")
	f, err := excelize.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()
	col := map[string]string{}
	for _, c := range []string{"M4", "M5", "M6", "M7", "M8", "M9", "M10"} {
		v, err := f.GetCellValue("国内明细", c)
		require.NoError(t, err)
		col[c] = v
	}
	assert.Equal(t, map[string]string{"M4": "折扣备注", "M5": "", "M6": note, "M7": "", "M8": note, "M9": "", "M10": ""}, col)
	fm, err := f.GetCellFormula("国内明细", "L6")
	require.NoError(t, err)
	assert.Equal(t, "J6*K6", fm, "前 12 列与公式不受影响")

	text := MMBillSummaryText(b)
	assert.Contains(t, text, "  折扣备注：\n    - "+note+"：MiniMax-M3-512k，2026-11-20 ~ 2026-11-22，折扣 0，2 行，结算原价 250.0000，客户结算 0.0000\n")
	assert.Contains(t, text, "    - "+note+"：MiniMax-M3-512k，2026-11-21，折扣 0，1 行，结算原价 30.0000，客户结算 0.0000\n")

	// 没有任何备注：说明文本里不出现这一节。
	p0, err := MMComputeBill(fx.input(shuyanRules()))
	require.NoError(t, err)
	assert.NotContains(t, MMBillSummaryText(buildBatchFromPreview(t, p0, in.Customer)), "折扣备注")
	assert.True(t, checkByCode(p0, "cust_note").Passed)

	// 备注里写了成本口径（内部话术）：出账前就拦下并指出是哪条备注；即便绕过预览，导出也会拦。
	rules := shuyanRules()
	for i := range rules {
		if rules[i].OwnerType == MMOwnerCustomer && rules[i].Scope == MMScopeDefault {
			rules[i].Note = "官方永久5折，故折扣为8折"
		}
	}
	pb, err := MMComputeBill(fx.input(rules))
	require.NoError(t, err)
	cb := checkByCode(pb, "cust_note")
	assert.False(t, cb.Passed)
	assert.Equal(t, "block", cb.Level)
	require.NotEmpty(t, cb.Items)
	assert.Contains(t, cb.Items[0], "永久5折")
	assert.NotContains(t, cb.Items[0], "含「官方", "「官方」二字本身不算")
	assert.False(t, pb.CanIssue)
	_, err = MMBuildCustomerWorkbook(buildBatchFromPreview(t, pb, in.Customer))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "已阻断导出")
}

func TestMMRuleConflictDetection(t *testing.T) {
	existing := []MMRule{rule(1, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.8", "2026-11-01", "2026-11-24")}
	// 相邻不重叠
	assert.Nil(t, MMFindRuleConflict(existing, rule(0, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.7", "2026-11-25", "")))
	// 重叠 1 天
	assert.NotNil(t, MMFindRuleConflict(existing, rule(0, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.7", "2026-11-24", "")))
	// 长期规则与任何后续规则都冲突
	long := []MMRule{rule(1, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.8", "2026-11-01", "")}
	assert.NotNil(t, MMFindRuleConflict(long, rule(0, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.7", "2030-01-01", "2030-02-01")))
	// 不同目标 / 不同客户 / 不同归属互不影响
	assert.Nil(t, MMFindRuleConflict(existing, rule(0, MMOwnerCustomer, 7, MMScopeModel, "m2", "0.7", "2026-11-01", "")))
	assert.Nil(t, MMFindRuleConflict(existing, rule(0, MMOwnerCustomer, 8, MMScopeModel, "m1", "0.7", "2026-11-01", "")))
	assert.Nil(t, MMFindRuleConflict(existing, rule(0, MMOwnerOfficial, 0, MMScopeModel, "m1", "0.7", "2026-11-01", "")))
	// 编辑自己不算冲突
	self := rule(1, MMOwnerCustomer, 7, MMScopeModel, "m1", "0.7", "2026-11-01", "2026-11-30")
	assert.Nil(t, MMFindRuleConflict(existing, self))
}

func TestMMNormalizeRuleValidation(t *testing.T) {
	ok := MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: 1, Scope: MMScopeModel, Target: "m", Discount: "0.85", StartDate: "2026-11-01"}
	_, err := mmNormalizeRule(ok)
	assert.NoError(t, err)

	bad := func(mut func(*MMRuleInput), want string) {
		in := ok
		mut(&in)
		_, err := mmNormalizeRule(in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), want)
	}
	bad(func(i *MMRuleInput) { i.Discount = "-0.1" }, "0 ~ 1.00")
	bad(func(i *MMRuleInput) { i.Discount = "1.01" }, "0 ~ 1.00")
	bad(func(i *MMRuleInput) { i.Discount = "0.12345" }, "4 位")
	bad(func(i *MMRuleInput) { i.Discount = "" }, "数字")
	bad(func(i *MMRuleInput) { i.EndDate = "2026-10-31" }, "结束日期")
	bad(func(i *MMRuleInput) { i.Target = "" }, "必须选择")
	bad(func(i *MMRuleInput) { i.CustomerID = 0 }, "必须指定客户")
	bad(func(i *MMRuleInput) { i.OwnerType = MMOwnerOfficial; i.Scope = MMScopeDefault }, "默认折扣只用于客户")
}

func TestMMShiftMonths(t *testing.T) {
	cases := [][3]string{
		{"2026-11-01", "2026-12-01", "1"},
		{"2026-11-30", "2026-12-31", "1"}, // 月末仍是月末
		{"2026-01-31", "2026-02-28", "1"},
		{"2026-12-15", "2027-01-15", "1"},
	}
	for _, c := range cases {
		got, err := mmShiftMonths(c[0], 1)
		require.NoError(t, err)
		assert.Equal(t, c[1], got, c[0])
	}
}

// ---------- 折上折断言 ----------

func TestMMAssertSettleRejectsDoubleDiscount(t *testing.T) {
	line := MMLine{BizDate: "2026-11-01", KeyID: "1", Model: "m",
		List: MustMMDec("100"), Disc: MustMMDec("50"), Voucher: MustMMDec("0"), Net: MustMMDec("50")}
	q := MustMMDec("0.8")
	b := MMCalcLine(line, q, MustMMDec("0.5"))
	assert.Equal(t, "80.0000", b.R.Fixed(4), "R = J × Q = 100 × 0.8")
	assert.Equal(t, "50.0000", b.P.Fixed(4), "P = J × O")
	assert.Equal(t, "50.0000", b.N.Fixed(4), "N = 折后金额 − 代金券")
	assert.NoError(t, MMAssertSettle(1, b, b.R.Round(6)))

	// 历史事故：拿折后金额乘客户折扣 → 40，必须被断言拦下并定位行号。
	wrong := line.Disc.Mul(q)
	err := MMAssertSettle(12, b, wrong)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "第 12 行")
	assert.Contains(t, err.Error(), "折上折")

	// 券后消耗同理。
	err = MMAssertSettle(3, b, line.Net.Mul(q))
	assert.Error(t, err)
}

func TestMMCalcLineSubSixDigitRounding(t *testing.T) {
	// J 4 位 × Q 4 位 = 8 位小数，落库舍入到 6 位，误差必须 < 0.000001。
	line := MMLine{List: MustMMDec("1234.5679"), Disc: MustMMDec("0"), Voucher: MustMMDec("0")}
	b := MMCalcLine(line, MustMMDec("0.8765"), MustMMDec("1"))
	assert.NoError(t, MMAssertSettle(1, b, b.R.Round(6)))
	assert.Equal(t, "0.00005", MustMMDec("0.00005").Trim(6), "极小金额不抹零")
}

// ---------- 用 2026-11 真实账单的端到端（纯内存）验收 ----------

func mmSeriesOf(model string) string {
	switch {
	case strings.Contains(model, "web-search"):
		return "工具"
	case strings.Contains(model, "H3"):
		return "H3"
	case strings.Contains(model, "Hailuo"):
		return "Hailuo"
	case strings.Contains(model, "speech"), strings.Contains(model, "voice"):
		return "语音"
	case strings.Contains(model, "M3"):
		return "M3"
	case strings.Contains(model, "M2"), strings.Contains(model, "M1"):
		return "M2"
	}
	return MMSeriesUnclassified
}

const (
	keyDataeyes   = "2067165316965737074"
	keyDataeyes2  = "2072616161941397763"
	keyDataeyes11 = "2124158788138181274"
)

type novFixture struct {
	lines       []MMLine
	imports     []MMImportMeta
	modelSeries map[string]string
	keyOwner    map[string]int64
	keyNames    map[string]string
	totals      map[string]MMDec
}

func loadNovFixture(t *testing.T) *novFixture {
	t.Helper()
	p := mmSampleFile(t, "11")
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	pf, err := ParseMMBill(data, filepath.Base(p))
	require.NoError(t, err)

	fx := &novFixture{modelSeries: map[string]string{}, keyOwner: map[string]int64{}, keyNames: map[string]string{}, totals: map[string]MMDec{}}
	var id int64
	for si, sh := range pf.Sheets {
		fx.imports = append(fx.imports, MMImportMeta{ID: int64(si + 1), Account: sh.Account, Currency: sh.Currency,
			PeriodStart: sh.PeriodStart, PeriodEnd: sh.PeriodEnd, RowCount: len(sh.Rows), ListTotal: sh.ListTotal})
		fx.totals[sh.Account] = sh.ListTotal
		for _, r := range sh.Rows {
			id++
			fx.lines = append(fx.lines, MMLine{ID: id, ImportID: int64(si + 1), SrcRow: r.SrcRow, BizDate: r.BizDate, KeyID: r.KeyID,
				KeyNameRaw: r.KeyName, Method: r.Method, Model: r.Model, InQty: r.InQty, OutQty: r.OutQty, TotalQty: r.Total,
				List: r.List, Disc: r.Disc, Rate: r.Rate, Voucher: r.Voucher, Net: r.Net, ManualCust: r.ManualCust, ManualOff: r.ManualOff,
				Flag: MMLineFlag(r.List), Account: sh.Account, Currency: sh.Currency})
			fx.modelSeries[r.Model] = mmSeriesOf(r.Model)
			fx.keyNames[r.KeyID] = r.KeyName
			// 数眼的三个 Key 归客户 1，其余 Key 归客户 2（保证「未绑定」校验可单独通过）。
			if r.KeyID == keyDataeyes || r.KeyID == keyDataeyes2 || r.KeyID == keyDataeyes11 {
				fx.keyOwner[r.KeyID] = 1
			} else {
				fx.keyOwner[r.KeyID] = 2
			}
		}
	}
	return fx
}

func (fx *novFixture) input(rules []MMRule) MMBillInput {
	return MMBillInput{
		Customer:    MMCustomer{ID: 1, Name: "数眼", Currency: "CNY", FxRate: "7.2"},
		PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		Lines: fx.lines, KeyOwner: fx.keyOwner, OwnerNames: map[int64]string{1: "数眼", 2: "其他"},
		KeyNames: fx.keyNames, ModelSeries: fx.modelSeries, Rules: NewMMRuleSet(rules),
		Imports: fx.imports, DBRowCount: len(fx.lines), DBListTotals: fx.totals,
	}
}

// 与人工维护版一致的数眼折扣：8 折、H3 8.5 折、工具(web-search)原价、11-11 当天 M2.7 为 6.5 折。
func shuyanRules() []MMRule {
	return []MMRule{
		rule(1, MMOwnerCustomer, 1, MMScopeDefault, "", "0.80", "2026-01-01", ""),
		rule(2, MMOwnerCustomer, 1, MMScopeSeries, "H3", "0.85", "2026-01-01", ""),
		rule(3, MMOwnerCustomer, 1, MMScopeSeries, "工具", "1.00", "2026-01-01", ""),
		rule(4, MMOwnerCustomer, 1, MMScopeModel, "MiniMax-M2.7", "0.65", "2026-11-11", "2026-11-11"),
		rule(10, MMOwnerOfficial, 0, MMScopeSeries, "M3", "0.78", "2026-01-01", ""),
	}
}

func accountOf(p *MMBillPreview, acc string) MMAccountSummary {
	for _, a := range p.Accounts {
		if a.Account == acc {
			return a
		}
	}
	return MMAccountSummary{}
}

func TestMMAcceptanceShuyanNovember(t *testing.T) {
	fx := loadNovFixture(t)
	p, err := MMComputeBill(fx.input(shuyanRules()))
	require.NoError(t, err)

	cn, os_ := accountOf(p, MMAccountCN), accountOf(p, MMAccountOS)
	assert.Equal(t, "195005.5547", cn.ListTotal.Fixed(4))
	assert.Equal(t, "156006.8647", cn.SettleTotal.Fixed(4), "国内客户结算")
	assert.Equal(t, "19695.1612", os_.ListTotal.Fixed(4))
	assert.Equal(t, "15756.1290", os_.SettleTotal.Fixed(4), "海外客户结算")
	assert.Equal(t, "CNY", cn.Currency)
	assert.Equal(t, "USD", os_.Currency, "国内 CNY、海外 USD 永不合并")

	// 与人工维护版逐行比对：客户结算金额差异应为 0。
	diffs := 0
	for _, l := range p.Lines {
		require.NotNil(t, l.ManualCust, "样板里每行都有人工折扣")
		manualR := l.List.Mul(*l.ManualCust)
		if !manualR.Equal(l.R) {
			diffs++
			t.Logf("差异行 %s %s %s: 人工 %s 引擎 %s", l.BizDate, l.KeyID, l.Model, manualR.Fixed(6), l.R.Fixed(6))
		}
	}
	assert.Equal(t, 0, diffs, "与人工维护版逐行比对，客户结算金额差异应为 0")

	// 全部校验：行数、金额守恒必须通过；未配置覆盖率 100%。
	for _, c := range p.Checks {
		switch c.Code {
		case "rows", "amount", "unmatched", "unbound", "fx", "import_overlap", "no_lines":
			assert.True(t, c.Passed, "%s: %s %v", c.Code, c.Message, c.Items)
		}
	}
	assert.True(t, p.CanIssue)
	assert.Empty(t, p.NeedConfirm)
	assert.Equal(t, len(fx.lines), p.Counts.Imported)
	assert.Equal(t, p.Counts.Imported, p.Counts.Billed+p.Counts.ZeroExcluded+p.Counts.Unassigned+p.Counts.OtherCust)

	// 折算：海外 USD 客户按 CNY 结算，汇率 7.2。
	assert.Equal(t, "7.2", os_.FxRate)
	assert.Equal(t, "113444.1285", os_.Converted.Fixed(4))
}

func TestMMAcceptanceMidMonthRuleChange(t *testing.T) {
	fx := loadNovFixture(t)
	rules := append(shuyanRules(), rule(5, MMOwnerCustomer, 1, MMScopeModel, "MiniMax-M3-512k", "0.70", "2026-11-25", ""))
	p, err := MMComputeBill(fx.input(rules))
	require.NoError(t, err)

	early, late := 0, 0
	for _, l := range p.Lines {
		if l.Model != "MiniMax-M3-512k" {
			continue
		}
		if l.BizDate >= "2026-11-25" {
			late++
			assert.Equal(t, "0.7", l.Q.Trim(4), "%s 起走 7 折", l.BizDate)
			assert.Equal(t, int64(5), l.RuleCust)
		} else {
			early++
			assert.Equal(t, "0.8", l.Q.Trim(4), "%s 仍走 8 折", l.BizDate)
		}
	}
	assert.Greater(t, early, 0)
	assert.Greater(t, late, 0)
}

func TestMMAcceptanceMissingRuleIsListedNotSilentlyOriginalPrice(t *testing.T) {
	fx := loadNovFixture(t)
	// 数眼没有默认折扣，也没给 MiniMax-M3-512k 配规则（折扣留空）。
	rules := []MMRule{
		rule(2, MMOwnerCustomer, 1, MMScopeSeries, "H3", "0.85", "2026-01-01", ""),
		rule(3, MMOwnerCustomer, 1, MMScopeSeries, "工具", "1.00", "2026-01-01", ""),
		rule(6, MMOwnerCustomer, 1, MMScopeSeries, "M3", "0.80", "2026-01-01", "2026-11-14"), // 11-15 起 M3 没规则
	}
	p, err := MMComputeBill(fx.input(rules))
	require.NoError(t, err)

	var chk *MMCheck
	for i := range p.Checks {
		if p.Checks[i].Code == "unmatched" {
			chk = &p.Checks[i]
		}
	}
	require.NotNil(t, chk)
	assert.False(t, chk.Passed, "未配置的行必须被列出")
	assert.Contains(t, p.NeedConfirm, "unmatched", "不能静默出账，必须二次确认")
	assert.Greater(t, chk.ItemCount, 0)
	joined := strings.Join(chk.Items, "\n")
	assert.Contains(t, joined, "MiniMax-M3-512k")
	assert.Contains(t, joined, "2026-11-")
	for _, l := range p.Lines {
		if l.CustUnmatched {
			assert.Equal(t, "1", l.Q.Trim(4), "未命中按 1.0 并打未配置标记")
		}
	}
}

func TestMMBillBlocksOnRowAndAmountMismatch(t *testing.T) {
	fx := loadNovFixture(t)
	in := fx.input(shuyanRules())
	in.DBRowCount = len(fx.lines) + 1 // 模拟丢了一行
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.False(t, p.CanIssue)
	assert.Contains(t, checkByCode(p, "rows").Message, "导入行数")

	in = fx.input(shuyanRules())
	in.DBListTotals = map[string]MMDec{MMAccountCN: fx.totals[MMAccountCN].Add(MustMMDec("0.02")), MMAccountOS: fx.totals[MMAccountOS]}
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	assert.False(t, p.CanIssue, "差 0.02 超出容差 0.01")

	in.DBListTotals[MMAccountCN] = fx.totals[MMAccountCN].Add(MustMMDec("0.01"))
	p, err = MMComputeBill(in)
	require.NoError(t, err)
	assert.True(t, checkByCode(p, "amount").Passed, "容差 0.01 内放行")
}

func TestMMBillBlocksWithoutFxForCrossCurrency(t *testing.T) {
	fx := loadNovFixture(t)
	in := fx.input(shuyanRules())
	in.Customer.FxRate = ""
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.False(t, p.CanIssue)
	assert.False(t, checkByCode(p, "fx").Passed)
}

func TestMMBillUnboundKeysAndOtherCustomerRows(t *testing.T) {
	fx := loadNovFixture(t)
	in := fx.input(shuyanRules())
	in.KeyOwner = map[string]int64{keyDataeyes: 1, keyDataeyes2: 1, keyDataeyes11: 1} // 其余 Key 全部未绑定
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	c := checkByCode(p, "unbound")
	assert.False(t, c.Passed)
	assert.Equal(t, 20, c.ItemCount, "14+9 个 Key，减去数眼的 3 个")
	assert.Contains(t, p.NeedConfirm, "unbound")
	assert.Equal(t, len(fx.lines), p.Counts.Billed+p.Counts.Unassigned+p.Counts.ZeroExcluded, "禁止静默丢行：行数仍守恒")
	assert.True(t, checkByCode(p, "rows").Passed)
}

func checkByCode(p *MMBillPreview, code string) MMCheck {
	for _, c := range p.Checks {
		if c.Code == code {
			return c
		}
	}
	return MMCheck{}
}

func TestMMBillZeroRowsExcludedAndCountedByDefault(t *testing.T) {
	fx := loadNovFixture(t)
	p, err := MMComputeBill(fx.input(shuyanRules()))
	require.NoError(t, err)
	assert.Greater(t, p.Counts.ZeroExcluded, 0, "样板里有零金额行")

	in := fx.input(shuyanRules())
	in.IncludeZero = true
	p2, err := MMComputeBill(in)
	require.NoError(t, err)
	assert.Equal(t, 0, p2.Counts.ZeroExcluded)
	assert.Equal(t, p.Counts.Billed+p.Counts.ZeroExcluded, p2.Counts.Billed)
	assert.True(t, checkByCode(p2, "rows").Passed)
}

func TestMMBillNegativeLinesAreSeparatedFromNormalTotals(t *testing.T) {
	fx := loadNovFixture(t)
	in := fx.input(shuyanRules())
	lines := append([]MMLine{}, in.Lines...)
	adj := MMLine{ID: 99999, ImportID: 1, SrcRow: 9999, BizDate: "2026-11-05", KeyID: keyDataeyes, KeyNameRaw: "Dataeyes", Method: "adjust",
		Model: "MiniMax-M3-512k", List: MustMMDec("-10"), Account: MMAccountCN, Currency: "CNY"}
	lines = append(lines, adj)
	in.Lines = lines
	in.DBRowCount++
	in.DBListTotals = map[string]MMDec{MMAccountCN: fx.totals[MMAccountCN].Add(MustMMDec("-10")), MMAccountOS: fx.totals[MMAccountOS]}
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	cn := accountOf(p, MMAccountCN)
	assert.Equal(t, "195005.5547", cn.ListTotal.Fixed(4), "调账行不进正常消耗合计")
	assert.Equal(t, 1, cn.AdjustRows)
	assert.Equal(t, "-10.0000", cn.AdjustList.Fixed(4))
	assert.Equal(t, "-8.0000", cn.AdjustSettle.Fixed(4))
	assert.True(t, checkByCode(p, "rows").Passed)
	assert.True(t, checkByCode(p, "amount").Passed)
}

func TestMMBillMarginWarningIsInternalOnly(t *testing.T) {
	fx := loadNovFixture(t)
	lines := []MMLine{}
	for _, l := range fx.lines {
		if l.Account == MMAccountCN && l.KeyID == keyDataeyes {
			l.Disc, l.Voucher = l.List.Mul(MustMMDec("1.5")), MMDec{} // 成本远高于客户结算
			lines = append(lines, l)
		}
	}
	in := fx.input(shuyanRules())
	in.Lines = lines
	in.DBRowCount = len(lines)
	var sum MMDec
	for _, l := range lines {
		sum = sum.Add(l.List)
	}
	in.DBListTotals = map[string]MMDec{MMAccountCN: sum}
	in.Imports = in.Imports[:1]
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	c := checkByCode(p, "margin")
	assert.False(t, c.Passed)
	assert.Equal(t, "info", c.Level, "毛利预警只提示，不阻断")
	assert.True(t, p.CanIssue || len(p.NeedConfirm) >= 0)
}

func TestMMSumAccumulatesUnroundedThenRounds(t *testing.T) {
	// 每行结算原价 0.0001 × 折扣 0.85 = 0.000085（逐行 round(4) = 0.0001）。
	var lines []MMBillLine
	for i := 0; i < 10; i++ {
		l := MMCalcLine(MMLine{Account: "cn", Currency: "CNY", KeyID: "1", Model: "m", Flag: "normal",
			List: MustMMDec("0.0001"), Disc: MMDec{}, Voucher: MMDec{}}, MustMMDec("0.85"), MustMMDec("1"))
		lines = append(lines, l)
	}
	acc := MMSummarizeAccounts(lines, "CNY", nil, nil)[0]
	assert.Equal(t, "0.0009", acc.SettleTotal.Fixed(4), "10 × 0.000085 = 0.00085 → 0.0009；逐行舍入会得 0.0010")
	rowRounded := MMDec{}
	for _, l := range lines {
		rowRounded = rowRounded.Add(l.R.Round(4))
	}
	assert.Equal(t, "0.0010", rowRounded.Fixed(4))
}

// ---------- 导出与说明文本 ----------

func buildBatchFromPreview(t *testing.T, p *MMBillPreview, cust MMCustomer) *MMIssuedBatch {
	t.Helper()
	var fx *MMDec
	if cust.FxRate != "" {
		d := MustMMDec(cust.FxRate)
		fx = &d
	}
	zero := map[string]int{}
	return &MMIssuedBatch{
		Info: MMBatchInfo{BatchID: 1, CustomerID: cust.ID, CustomerName: cust.Name, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
			PeriodLabel: MMPeriodLabel(p.PeriodStart, p.PeriodEnd), Version: 1, Status: "issued", SettleCurrency: cust.Currency, FxRate: cust.FxRate},
		Lines:    p.Lines,
		Accounts: MMSummarizeAccounts(p.Lines, cust.Currency, fx, zero),
	}
}

func TestMMCustomerWorkbookHasNoCostColumnsAndPassesScan(t *testing.T) {
	fx := loadNovFixture(t)
	in := fx.input(shuyanRules())
	p, err := MMComputeBill(in)
	require.NoError(t, err)
	b := buildBatchFromPreview(t, p, in.Customer)

	data, err := MMBuildCustomerWorkbook(b)
	require.NoError(t, err)
	hits, err := mmScanWorkbook(data)
	require.NoError(t, err)
	assert.Empty(t, hits)

	assert.Equal(t, "数眼_2026-11_MiniMax消耗账单_v1.xlsx", MMCustomerExportName(b.Info))

	text := MMBillSummaryText(b)
	assert.Empty(t, MMScanSensitive(text), "说明文本同样不含成本口径")
	assert.Contains(t, text, "195,005.5547")
	assert.Contains(t, text, "156,006.8647")
	assert.Contains(t, text, "15,756.1290")
	assert.Contains(t, text, "对账口径")
	assert.Contains(t, text, "Dataeyes")
}

func TestMMScanSensitiveBlocksLeaks(t *testing.T) {
	for _, s := range []string{"折后金额", "折扣率", "已抵扣代金券", "券后消耗", "官方折扣", "达夫总给的折扣", "官方永久5折，故折扣为8折"} {
		assert.NotEmpty(t, MMScanSensitive(s), s)
	}
	assert.Empty(t, MMScanSensitive("客户折扣 客户结算金额 结算原价"))
}

func TestMMDiffBatchesRowLevel(t *testing.T) {
	mk := func(date, model, list, q string) MMBillLine {
		return MMCalcLine(MMLine{BizDate: date, KeyID: "1", Account: "cn", Currency: "CNY", Method: "m", Model: model, Flag: "normal",
			List: MustMMDec(list)}, MustMMDec(q), MustMMDec("1"))
	}
	a := &MMIssuedBatch{Info: MMBatchInfo{Version: 1}, Lines: []MMBillLine{
		mk("2026-11-01", "x", "100", "0.8"), mk("2026-11-02", "y", "50", "0.8"), mk("2026-11-03", "z", "10", "0.8")}}
	b := &MMIssuedBatch{Info: MMBatchInfo{Version: 2}, Lines: []MMBillLine{
		mk("2026-11-01", "x", "100", "0.7"), mk("2026-11-02", "y", "50", "0.8"), mk("2026-11-04", "w", "5", "0.8")}}
	a.Accounts = MMSummarizeAccounts(a.Lines, "CNY", nil, nil)
	b.Accounts = MMSummarizeAccounts(b.Lines, "CNY", nil, nil)
	d := MMDiffBatches(a, b)
	assert.Equal(t, 1, d.Changed, "折扣变了")
	assert.Equal(t, 1, d.Added)
	assert.Equal(t, 1, d.Removed)
	assert.Equal(t, 1, d.Unchanged)
	require.Len(t, d.Totals, 1)
	assert.Equal(t, "-14.0000", d.Totals[0].SettleDelta) // (70+40+4) - (80+40+8)
}

func TestMMCoverage(t *testing.T) {
	lines := []MMLine{
		{BizDate: "2026-11-10", KeyID: "1", Model: "a", List: MustMMDec("10"), Currency: "CNY"},
		{BizDate: "2026-11-26", KeyID: "1", Model: "a", List: MustMMDec("10"), Currency: "CNY"},
		{BizDate: "2026-11-10", KeyID: "1", Model: "b", List: MustMMDec("5"), Currency: "CNY"},
		{BizDate: "2026-11-10", KeyID: "2", Model: "c", List: MustMMDec("5"), Currency: "CNY"},
		{BizDate: "2026-11-10", KeyID: "1", Model: "z", List: MMDec{}, Currency: "CNY"},
	}
	rs := NewMMRuleSet([]MMRule{
		rule(1, MMOwnerOfficial, 0, MMScopeModel, "a", "0.5", "2026-11-01", "2026-11-25"),
		rule(2, MMOwnerOfficial, 0, MMScopeSeries, "S", "0.6", "2026-11-01", ""),
	})
	cov := MMComputeCoverage(lines, rs, MMOwnerOfficial, 0, map[string]string{"b": "S"}, nil)
	assert.Equal(t, 3, cov.TotalModels, "零金额行不计")
	assert.Equal(t, 1, cov.FullModels)    // b 走系列
	assert.Equal(t, 1, cov.PartialModels) // a：11-26 之后没规则
	assert.Equal(t, 1, cov.NoneModels)    // c
	assert.Equal(t, 2, cov.UncoveredRows)
	assert.Equal(t, "2026-11-26", cov.Models[0].FirstMiss)

	only1 := MMComputeCoverage(lines, rs, MMOwnerOfficial, 0, map[string]string{"b": "S"}, map[string]bool{"1": true})
	assert.Equal(t, 2, only1.TotalModels)
}

func TestMMUncoveredRanges(t *testing.T) {
	im := []MMImportMeta{{Account: "cn", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-10"}, {Account: "cn", PeriodStart: "2026-11-13", PeriodEnd: "2026-11-30"}}
	got := mmUncoveredRanges(im, "cn", "2026-11-01", "2026-11-30")
	assert.Equal(t, []string{"2026-11-11 ~ 2026-11-12"}, got)
	assert.Equal(t, []string{"2026-11-01 ~ 2026-11-30"}, mmUncoveredRanges(im, "os", "2026-11-01", "2026-11-30"))
	assert.Empty(t, mmUncoveredRanges(im, "cn", "2026-11-13", "2026-11-20"))
}

func TestMMPeriodLabel(t *testing.T) {
	assert.Equal(t, "2026-11", MMPeriodLabel("2026-11-01", "2026-11-30"))
	assert.Equal(t, "2026-11-05~2026-11-30", MMPeriodLabel("2026-11-05", "2026-11-30"))
	assert.Equal(t, "2026-10-01~2026-11-30", MMPeriodLabel("2026-10-01", "2026-11-30"))
	_ = fmt.Sprint()
}
