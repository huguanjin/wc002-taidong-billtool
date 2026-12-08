package billing

import (
	"fmt"
	"strings"

	"github.com/xuri/excelize/v2"
)

// 发给官方的补偿明细表：只有官方口径——官方账单原有的列，加上承诺折扣、承诺价与差额。
//
// 这份文件是要外发的，所以单独写一套、不复用内部盈亏核算表的写法：
// 这里永远不读客户名称、客户折扣、客户结算与毛利，内部表以后怎么加列都漏不到这里来。

const (
	mmCompSummarySheet = "补偿汇总"
	mmCompGapSheet     = "折扣未生效明细"
	mmCompHeadRow      = 4 // 明细表：1 标题 / 2 副标题 / 3 空行 / 4 表头
)

var mmCompDetailHeaders = []string{
	"日期", "Key ID", "Key 名称", "接口 method", "模型 model", "输入用量", "输出用量", "总用量",
	"结算原价", "折后金额", "折扣率", "已抵扣代金券", "券后消耗", "承诺折扣", "承诺价\n（结算原价×承诺折扣）", "券后 − 承诺价\n（正=多收）", "备注",
}

// MMCompensationExportName 导出文件名。account 是本次导出的范围（见 MMReconOnlyAccount）：
// 只导一个账户时文件名带上「国内 / 海外」，同一账期的三份文件下载下来不会重名、也分得清。
func MMCompensationExportName(r *MMRecon, account string) string {
	scope := ""
	if account != "" {
		scope = MMAccountLabel(account) + "_"
	}
	return fmt.Sprintf("MiniMax折扣补偿明细_%s%s.xlsx", scope, strings.ReplaceAll(r.PeriodLabel, "~", "至"))
}

// MMReconOnlyAccount 只保留一个账户的核算结果，供补偿明细「只导国内 / 只导海外」用。
// account 为空表示不筛选，原样返回。返回的是副本，不改动传入的核算结果。
//
// 各账户的数本来就是分开算的（国内 CNY、海外 USD 从不合并），所以筛选只是少导一部分，
// 留下的那个账户的每一个数都与整体导出时一致。
func MMReconOnlyAccount(r *MMRecon, account string) (*MMRecon, error) {
	if account == "" {
		return r, nil
	}
	if account != MMAccountCN && account != MMAccountOS {
		return nil, fmt.Errorf("导出范围不合法：%s", account)
	}
	out := *r
	out.Accounts, out.Lines = nil, nil
	for _, a := range r.Accounts {
		if a.Account == account {
			out.Accounts = append(out.Accounts, a)
		}
	}
	if len(out.Accounts) == 0 {
		return nil, fmt.Errorf("%s 至 %s 没有%s账户的账单数据，无法单独导出", r.PeriodStart, r.PeriodEnd, MMAccountLabel(account))
	}
	for _, l := range r.Lines {
		if l.Account == account {
			out.Lines = append(out.Lines, l)
		}
	}
	return &out, nil
}

// mmCompLayout 一个账户明细表的行号：汇总表的公式要引用它，所以先排好。
type mmCompLayout struct {
	acc         MMReconAccount
	sheet       string
	lines       []MMReconLine
	adjusts     []MMReconLine
	first, last int
	totalRow    int
	adjFirst    int
	adjLast     int
	adjTotalRow int
}

func mmCompLayoutOf(r *MMRecon, a MMReconAccount) *mmCompLayout {
	l := &mmCompLayout{acc: a, sheet: a.AccountLabel + "明细"}
	for _, x := range r.Lines {
		if x.Account != a.Account {
			continue
		}
		if x.KeyID == "" {
			l.adjusts = append(l.adjusts, x)
		} else {
			l.lines = append(l.lines, x)
		}
	}
	l.first = mmCompHeadRow + 1
	l.last = l.first + len(l.lines) - 1
	l.totalRow = l.last + 1
	if len(l.adjusts) > 0 {
		l.adjFirst = l.totalRow + 3 // 空一行 + 分区标题
		l.adjLast = l.adjFirst + len(l.adjusts) - 1
		l.adjTotalRow = l.adjLast + 1
	}
	return l
}

// MMBuildCompensationWorkbook 生成发给官方的补偿明细 xlsx：补偿汇总 / 折扣未生效明细 / 各账户逐行明细。
// 汇总表的金额引用明细表的合计，明细表的承诺价与差额是逐行公式，都带缓存值，官方可以点开核对。
func MMBuildCompensationWorkbook(r *MMRecon) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()
	st, err := mmNewBillStyles(f)
	if err != nil {
		return nil, err
	}
	layouts := make([]*mmCompLayout, 0, len(r.Accounts))
	names := []string{mmCompSummarySheet, mmCompGapSheet}
	for _, a := range r.Accounts {
		l := mmCompLayoutOf(r, a)
		layouts = append(layouts, l)
		names = append(names, l.sheet)
	}
	for _, n := range names {
		if _, err := f.NewSheet(n); err != nil {
			return nil, err
		}
	}
	_ = f.DeleteSheet("Sheet1")
	on, off := true, false
	if err := f.SetCalcProps(&excelize.CalcPropsOptions{FullCalcOnLoad: &on}); err != nil {
		return nil, err
	}
	if err := f.SetSheetView(mmCompSummarySheet, 0, &excelize.ViewOptions{ShowGridLines: &off}); err != nil {
		return nil, err
	}
	// Key ID 是按文本存的 19 位数字，关掉「以文本形式存储的数字」的绿色角标。
	if err := f.AddIgnoredErrors(mmCompGapSheet, "A1:D1048576", excelize.IgnoredErrorsNumberStoredAsText); err != nil {
		return nil, err
	}
	for _, l := range layouts {
		if err := f.AddIgnoredErrors(l.sheet, "A1:E1048576", excelize.IgnoredErrorsNumberStoredAsText); err != nil {
			return nil, err
		}
	}

	period := mmPeriodTitle(MMBatchInfo{PeriodLabel: r.PeriodLabel, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd})
	if err := mmCompSummary(f, st, r, layouts, period); err != nil {
		return nil, err
	}
	if err := mmCompGaps(f, st, r, period); err != nil {
		return nil, err
	}
	for _, l := range layouts {
		if err := mmCompDetail(f, st, r, l, period); err != nil {
			return nil, err
		}
	}
	f.SetActiveSheet(0)
	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, fmt.Errorf("生成 xlsx 失败: %w", err)
	}
	return buf.Bytes(), nil
}

func mmCompSummary(f *excelize.File, st *mmBillStyles, r *MMRecon, layouts []*mmCompLayout, period string) error {
	w, err := mmNewSheetWriter(f, mmCompSummarySheet, []float64{10, 8, 10, 18, 18, 18, 16, 18, 18, 16, 20}, 0)
	if err != nil {
		return err
	}
	if err := w.banner(st.title, fmt.Sprintf("MiniMax 折扣补偿明细（%s）", period), 32); err != nil {
		return err
	}
	// 副标题说清这份文件覆盖哪些账户：只有一个账户时写明是哪一个，
	// 收件人不会以为另一个账户「没有要补的」。
	scope := "国内与海外分别统计，不换汇合并"
	if len(layouts) == 1 {
		scope = fmt.Sprintf("仅%s账户（%s）", layouts[0].acc.AccountLabel, layouts[0].acc.Currency)
	}
	if err := w.banner(st.sub, fmt.Sprintf("账期：%s 至 %s%s%s", r.PeriodStart, r.PeriodEnd, mmSep, scope), 0); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 36, []string{"账户", "币种", "明细行数", "结算原价", "按承诺折扣应付\n（承诺价）", "账单折后金额", "已抵扣代金券",
		"券后消耗", "券后 − 承诺价", "账户级调账", "需补偿\n（负数为已多补）"}); err != nil {
		return err
	}
	for _, l := range layouts {
		a := l.acc
		n := w.row
		q := strings.ReplaceAll(l.sheet, "'", "''")
		ref := func(col string, row int, cached MMDec) excelize.Cell {
			return mmF(st.sMoney, fmt.Sprintf("'%s'!%s%d", q, col, row), cached)
		}
		cells := []interface{}{mmV(st.sCenter, a.AccountLabel), mmV(st.sCenter, a.Currency), mmV(st.sInt, a.Rows)}
		if len(l.lines) > 0 {
			cells = append(cells, ref("I", l.totalRow, a.List), ref("O", l.totalRow, a.Promised), ref("J", l.totalRow, a.Disc),
				ref("L", l.totalRow, a.Voucher), ref("M", l.totalRow, a.Net))
		} else {
			cells = append(cells, mmV(st.sMoney, 0), mmV(st.sMoney, 0), mmV(st.sMoney, 0), mmV(st.sMoney, 0), mmV(st.sMoney, 0))
		}
		cells = append(cells, mmF(st.sMoney, fmt.Sprintf("H%d-E%d", n, n), a.OverPromise))
		if len(l.adjusts) > 0 {
			cells = append(cells, ref("M", l.adjTotalRow, a.AdjustAmount))
		} else {
			cells = append(cells, mmV(st.sMoney, 0))
		}
		cells = append(cells, mmF(st.tMoney, fmt.Sprintf("I%d+J%d", n, n), a.Outstanding))
		if err := w.line(cells); err != nil {
			return err
		}
	}
	w.skip()
	for i, n := range []string{
		"口径说明",
		"承诺价 = 结算原价 × 承诺折扣，逐行计算，见各账户明细表的「承诺价」列。",
		"券后消耗 = 折后金额 − 已抵扣代金券，即账单实际收取的金额。",
		"需补偿 = 券后消耗 − 承诺价 + 账户级调账。账户级调账是账单里对整个账户的调整行（账单调整 / manual_refund），负数表示已退回。",
		"「折扣未生效明细」列出实际折扣高于承诺折扣的 Key × 模型及其日期区间；逐行数据见各账户明细表，备注列标了「折扣未生效」的行。",
		"本表金额引用明细表的合计，明细表的承诺价与差额为逐行公式，可点开单元格核对。",
	} {
		style := st.note
		if i == 0 {
			style = st.section
		}
		if err := w.banner(style, n, 0); err != nil {
			return err
		}
	}
	return w.sw.Flush()
}

func mmCompGaps(f *excelize.File, st *mmBillStyles, r *MMRecon, period string) error {
	w, err := mmNewSheetWriter(f, mmCompGapSheet, []float64{8, 24, 23, 32, 11, 13, 11, 16, 16, 27, 16}, 0)
	if err != nil {
		return err
	}
	if err := w.banner(st.titleSm, fmt.Sprintf("折扣未生效明细（%s）", period), 28); err != nil {
		return err
	}
	if err := w.banner(st.note, "口径：未生效 = 逐行的实际折扣（折后金额 ÷ 结算原价）高于承诺折扣超过 0.5 个百分点。"+
		"折扣差 = 折后金额 − 承诺价（未扣代金券）。「折扣生效日」是未生效区间之后第一个按承诺折扣结算的日期。", 30); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 36, []string{"账户", "Key 名称", "Key ID", "模型", "承诺折扣", "未生效行\n实际折扣", "未生效行数",
		"未生效结算原价", "折扣差", "未生效区间", "折扣生效日"}); err != nil {
		return err
	}
	found := false
	for _, a := range r.Accounts {
		if len(a.Gaps) == 0 {
			continue
		}
		found = true
		for _, g := range a.Gaps {
			eff := g.EffectiveFrom
			if eff == "" {
				eff = "账期内未生效"
			}
			if err := w.line([]interface{}{
				mmV(st.sCenter, a.AccountLabel), mmV(st.sText, g.KeyName), mmV(st.sCenter, g.KeyID), mmV(st.sText, g.Model),
				mmV(st.sCenter, g.Promised), mmRateCell(st.sRate, g.ActualRate), mmV(st.sInt, g.Rows),
				mmV(st.sMoney, g.List.Float64()), mmV(st.sMoney, g.Gap.Float64()), mmV(st.sCenter, g.First+" ~ "+g.Last), mmV(st.sCenter, eff),
			}); err != nil {
				return err
			}
		}
		r0 := w.row
		row := append([]interface{}{mmV(st.tLabel, fmt.Sprintf("%s小计（%s）", a.AccountLabel, a.Currency))}, mmBlanks(st.tLabel, 5)...)
		row = append(row, mmV(st.tInt, a.GapRows), mmV(st.tMoney, a.GapList.Float64()), mmV(st.tMoney, a.GapTotal.Float64()), mmV(st.tLabel, nil), mmV(st.tLabel, nil))
		if err := w.line(row); err != nil {
			return err
		}
		if err := w.sw.MergeCell(mmCellName(1, r0), mmCellName(6, r0)); err != nil {
			return err
		}
		w.skip()
	}
	if !found {
		if err := w.banner(st.note, "账期内没有实际折扣高于承诺折扣的行。", 0); err != nil {
			return err
		}
	}
	return w.sw.Flush()
}

func mmCompDetail(f *excelize.File, st *mmBillStyles, r *MMRecon, l *mmCompLayout, period string) error {
	a := l.acc
	w, err := mmNewSheetWriter(f, l.sheet, []float64{12, 23, 22, 18, 32, 16, 16, 16, 14, 14, 9, 13, 14, 10, 22, 15, 14}, mmCompHeadRow)
	if err != nil {
		return err
	}
	if err := w.banner(st.titleSm, fmt.Sprintf("%s账户每日模型消耗与承诺价（%s）", a.AccountLabel, period), 28); err != nil {
		return err
	}
	if err := w.banner(st.sub, fmt.Sprintf("币种 %s%s账期 %s 至 %s", a.Currency, mmSep, r.PeriodStart, r.PeriodEnd), 0); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 48, mmCompDetailHeaders); err != nil {
		return err
	}
	qty := func(d MMDec) excelize.Cell {
		if d.Equal(d.Round(0)) {
			return mmV(st.dQty, d.Float64())
		}
		return mmV(st.dQtyFrac, d.Float64())
	}
	// 前 13 列是官方账单原有的内容。
	base := func(x MMReconLine, n int, keyID string) []interface{} {
		return []interface{}{
			mmV(st.dCenter, x.BizDate), mmV(st.dCenter, keyID), mmV(st.dText, x.KeyDisplay), mmV(st.dText, x.Method), mmV(st.dText, x.Model),
			qty(x.InQty), qty(x.OutQty), qty(x.TotalQty),
			mmV(st.dMoney, x.List.Float64()), mmV(st.dMoney, x.Disc.Float64()), mmV(st.dDisc, x.Rate.Float64()),
			mmV(st.dMoney, x.Voucher.Float64()), mmF(st.dMoney, fmt.Sprintf("J%d-L%d", n, n), x.N),
		}
	}
	for _, x := range l.lines {
		n := w.row
		note := ""
		if x.Gap {
			note = "折扣未生效"
		}
		cells := append(base(x, n, x.KeyID),
			mmV(st.dDisc, x.O.Float64()), mmF(st.dMoney, fmt.Sprintf("I%d*N%d", n, n), x.P),
			mmF(st.dMoney, fmt.Sprintf("M%d-O%d", n, n), x.N.Sub(x.P)), mmV(st.dCenter, note))
		if err := w.line(cells); err != nil {
			return err
		}
	}
	total := func(label string, first, last int, sums map[string]MMDec) error {
		cells := append([]interface{}{mmV(st.tLabel, label)}, mmBlanks(st.tLabel, 7)...)
		for _, col := range []string{"I", "J", "K", "L", "M", "N", "O", "P", "Q"} {
			d, ok := sums[col]
			switch {
			case !ok:
				cells = append(cells, mmV(st.tMoney, nil))
			case last >= first:
				cells = append(cells, mmF(st.tMoney, fmt.Sprintf("SUM(%s%d:%s%d)", col, first, col, last), d))
			default:
				cells = append(cells, mmV(st.tMoney, 0))
			}
		}
		r0 := w.row
		if err := w.line(cells); err != nil {
			return err
		}
		return w.sw.MergeCell(mmCellName(1, r0), mmCellName(8, r0))
	}
	if err := total("合计", l.first, l.last, map[string]MMDec{
		"I": a.List, "J": a.Disc, "L": a.Voucher, "M": a.Net, "O": a.Promised, "P": a.OverPromise,
	}); err != nil {
		return err
	}
	if len(l.adjusts) > 0 {
		w.skip()
		if err := w.banner(st.section, "账户级调账（不归属任何 Key，不计入上方合计）", 0); err != nil {
			return err
		}
		var list, disc, voucher MMDec
		for _, x := range l.adjusts {
			n := w.row
			cells := append(base(x, n, "未归属"), mmV(st.dDisc, nil), mmV(st.dMoney, nil), mmV(st.dMoney, nil), mmV(st.dCenter, "账户级调账"))
			if err := w.line(cells); err != nil {
				return err
			}
			list, disc, voucher = list.Add(x.List), disc.Add(x.Disc), voucher.Add(x.Voucher)
		}
		if err := total("调账小计", l.adjFirst, l.adjLast, map[string]MMDec{"I": list, "J": disc, "L": voucher, "M": a.AdjustAmount}); err != nil {
			return err
		}
	}
	return w.sw.Flush()
}
