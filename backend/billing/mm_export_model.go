package billing

import (
	"fmt"
	"sort"
	"strings"

	"github.com/xuri/excelize/v2"
)

// 客户账单的「按模型汇总」表：每个账户一张，按模型名称汇总行数、用量、结算原价与客户结算金额。
// 数字都按模型名称从该账户的明细表汇总（公式 + 缓存值），客户可以点开核对。

type mmModelAgg struct {
	name           string
	rows           int
	in, out, total MMDec
	list, settle   MMDec
}

// mmModelSheetName 账户的按模型汇总表名。
func mmModelSheetName(accountLabel string) string { return accountLabel + "按模型汇总" }

// mmAggModels 按模型汇总一组明细行，按结算原价从高到低排。
func mmAggModels(lines []MMBillLine) []mmModelAgg {
	byModel := map[string]*mmModelAgg{}
	for _, l := range lines {
		m := byModel[l.Model]
		if m == nil {
			m = &mmModelAgg{name: l.Model}
			byModel[l.Model] = m
		}
		m.rows++
		m.in, m.out, m.total = m.in.Add(l.InQty), m.out.Add(l.OutQty), m.total.Add(l.TotalQty)
		m.list, m.settle = m.list.Add(l.List), m.settle.Add(l.R)
	}
	out := make([]mmModelAgg, 0, len(byModel))
	for _, m := range byModel {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if c := out[i].list.Cmp(out[j].list); c != 0 {
			return c > 0
		}
		return out[i].name < out[j].name
	})
	return out
}

func mmWriteModelSheet(f *excelize.File, st *mmBillStyles, info MMBatchInfo, a *mmAccSheet, fx MMDec) error {
	sw, err := f.NewStreamWriter(mmModelSheetName(a.acc.AccountLabel))
	if err != nil {
		return err
	}
	widths := []float64{36, 10, 22, 22, 22, 18, 18, 12}
	if a.conv {
		widths = append(widths, 10, 18)
	}
	ncol := len(widths)
	for i, w := range widths {
		if err := sw.SetColWidth(i+1, i+1, w); err != nil {
			return err
		}
	}
	const headRow, firstRow = mmDetailHeadRow, mmDetailFirstRow
	if err := sw.SetPanes(&excelize.Panes{Freeze: true, YSplit: headRow, TopLeftCell: mmCellName(1, firstRow), ActivePane: "bottomLeft"}); err != nil {
		return err
	}
	banner := func(row, style int, text string, height float64) error {
		cells := append([]interface{}{mmV(style, text)}, mmBlanks(style, ncol-1)...)
		var opts []excelize.RowOpts
		if height > 0 {
			opts = append(opts, excelize.RowOpts{Height: height})
		}
		if err := sw.SetRow(mmCellName(1, row), cells, opts...); err != nil {
			return err
		}
		return sw.MergeCell(mmCellName(1, row), mmCellName(ncol, row))
	}
	if err := banner(1, st.titleSm, info.CustomerName+" MiniMax 消耗账单按模型汇总", 28); err != nil {
		return err
	}
	sub := fmt.Sprintf("账期：%s 至 %s%s币种：%s %s%s客户：%s", info.PeriodStart, info.PeriodEnd, mmSep,
		mmCurrencyName(a.acc.Currency), a.acc.Currency, mmSep, info.CustomerName)
	if a.conv {
		sub += mmSep + fmt.Sprintf("按汇率 %s 折算为 %s 结算", fx.Trim(6), a.acc.SettleCurrency)
	}
	if err := banner(2, st.sub, sub, 0); err != nil {
		return err
	}
	titles := []string{"模型", "明细行数", "输入用量\n（token/字符/search）", "输出用量\n（token/字符/search）", "总用量\n（token/字符/search）",
		"结算原价", "客户结算金额", "综合折扣"}
	if a.conv {
		titles = append(titles, "汇率", "折算后金额")
	}
	hdr := make([]interface{}, len(titles))
	for i, t := range titles {
		hdr[i] = mmV(st.head, t)
	}
	if err := sw.SetRow(mmCellName(1, headRow), hdr, excelize.RowOpts{Height: 36}); err != nil {
		return err
	}

	// 按模型名称从明细表汇总。用 EXACT 做区分大小写的整串比较：SUMIF 会把模型名里的 * ? 当通配符，
	// 且不分大小写，名字只差大小写的两个模型会被算到一起。
	q := strings.ReplaceAll(a.sheet, "'", "''")
	rng := func(col string) string { return fmt.Sprintf("'%s'!$%s$%d:$%s$%d", q, col, a.first, col, a.last) }
	sumBy := func(row int, col string) string {
		return fmt.Sprintf("SUMPRODUCT(EXACT(%s,A%d)*%s)", rng("F"), row, rng(col))
	}
	qtyStyle := func(d MMDec) int {
		if d.Equal(d.Round(0)) {
			return st.dQty
		}
		return st.dQtyFrac
	}
	models := mmAggModels(a.normal)
	row := firstRow
	for _, m := range models {
		cells := []interface{}{
			mmV(st.dText, m.name),
			mmF(st.dCenter, fmt.Sprintf("SUMPRODUCT(EXACT(%s,A%d)*1)", rng("F"), row), MMDecFromInt(int64(m.rows))),
			mmF(qtyStyle(m.in), sumBy(row, "G"), m.in), mmF(qtyStyle(m.out), sumBy(row, "H"), m.out), mmF(qtyStyle(m.total), sumBy(row, "I"), m.total),
			mmF(st.dMoney, sumBy(row, "J"), m.list), mmF(st.dMoney, sumBy(row, "L"), m.settle),
			mmF(st.dDisc4, fmt.Sprintf("IF(F%d=0,0,G%d/F%d)", row, row, row), mmRatio(m.settle, m.list)),
		}
		if a.conv {
			cells = append(cells, mmV(st.dFx, fx.Float64()), mmF(st.dMoney, fmt.Sprintf("G%d*I%d", row, row), m.settle.Mul(fx)))
		}
		if err := sw.SetRow(mmCellName(1, row), cells); err != nil {
			return err
		}
		row++
	}

	// 合计：不同模型的用量单位不同（token / 字符 / 次），用量不做跨模型合计。
	tot := []interface{}{mmV(st.tLabel, "合计")}
	if len(models) > 0 {
		sum := func(col string, cached MMDec, style int) excelize.Cell {
			return mmF(style, fmt.Sprintf("SUM(%s%d:%s%d)", col, firstRow, col, row-1), cached)
		}
		tot = append(tot, sum("B", MMDecFromInt(int64(len(a.normal))), st.tInt), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil),
			sum("F", a.list, st.tMoney), sum("G", a.settle, st.tMoney),
			mmF(st.tRate, fmt.Sprintf("IF(F%d=0,0,G%d/F%d)", row, row, row), mmRatio(a.settle, a.list)))
	} else {
		tot = append(tot, mmV(st.tInt, 0), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, 0), mmV(st.tMoney, 0), mmV(st.tRate, 0))
	}
	if a.conv {
		tot = append(tot, mmV(st.tFx, fx.Float64()), mmF(st.tMoney, fmt.Sprintf("G%d*I%d", row, row), a.settle.Mul(fx)))
	}
	if err := sw.SetRow(mmCellName(1, row), tot); err != nil {
		return err
	}
	row++

	if len(a.adjust) > 0 {
		cells := []interface{}{
			mmV(st.dText, "调账 / 退款（单独列示，不计入合计）"), mmV(st.dCenter, len(a.adjust)), mmV(st.dQty, nil), mmV(st.dQty, nil), mmV(st.dQty, nil),
			mmF(st.dMoney, fmt.Sprintf("'%s'!J%d", q, a.adjTotalRow), a.adjList),
			mmF(st.dMoney, fmt.Sprintf("'%s'!L%d", q, a.adjTotalRow), a.adjSettle),
			mmV(st.dDisc4, nil),
		}
		if a.conv {
			cells = append(cells, mmV(st.dFx, nil), mmV(st.dMoney, nil))
		}
		if err := sw.SetRow(mmCellName(1, row), cells); err != nil {
			return err
		}
		row++
	}
	row++
	note := fmt.Sprintf("核对说明：各模型的行数、用量与金额，按模型名称从「%s」汇总，均为公式，可点开查看并自行验算；综合折扣 = 客户结算金额 ÷ 结算原价。"+
		"不同模型的用量单位不同（token / 字符 / 次），用量不做跨模型合计。", a.sheet)
	if err := banner(row, st.note, note, 30); err != nil {
		return err
	}
	return sw.Flush()
}
