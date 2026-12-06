package billing

import (
	"fmt"
	"strings"

	"github.com/xuri/excelize/v2"
)

// 盈亏核算导出（内部用，含成本口径，不给客户）：总览 / 各账户分Key / 各账户日模型明细 / 折扣未生效分析。
//
// 明细表的列与人工维护的「盈亏核算」版一致（J 结算原价 … R 客户结算金额），
// 承诺金额、客户结算、差额、毛利都写成公式并带缓存值，可以点开核对。

// MMReconExportName 导出文件名。
func MMReconExportName(r *MMRecon) string {
	return fmt.Sprintf("MiniMax盈亏核算_%s（内部）.xlsx", strings.ReplaceAll(r.PeriodLabel, "~", "至"))
}

var mmReconDetailHeaders = []string{
	"日期", "Key ID", "Key 名称", "客户", "接口 method", "模型 model", "输入用量", "输出用量", "总用量",
	"结算原价", "折后金额", "折扣率", "已抵扣代金券", "券后消耗", "达夫总给的\n折扣", "达夫总折扣\n对应金额",
	"客户折扣", "客户结算金额", "券后-达夫承诺价\n（正=多付）", "毛利\n（客户结算-券后）", "毛利率", "备注",
}

// MMBuildReconWorkbook 生成盈亏核算 xlsx。
func MMBuildReconWorkbook(r *MMRecon) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()
	st, err := mmNewBillStyles(f)
	if err != nil {
		return nil, err
	}
	const overview, gapSheet = "总览", "折扣未生效分析"
	names := []string{overview}
	for _, a := range r.Accounts {
		names = append(names, a.AccountLabel+"分Key", a.AccountLabel+"日模型明细")
	}
	names = append(names, gapSheet)
	for _, n := range names {
		if _, err := f.NewSheet(n); err != nil {
			return nil, err
		}
	}
	_ = f.DeleteSheet("Sheet1")
	on := true
	if err := f.SetCalcProps(&excelize.CalcPropsOptions{FullCalcOnLoad: &on}); err != nil {
		return nil, err
	}
	for _, a := range r.Accounts {
		if err := f.AddIgnoredErrors(a.AccountLabel+"分Key", "A1:C1048576", excelize.IgnoredErrorsNumberStoredAsText); err != nil {
			return nil, err
		}
		if err := f.AddIgnoredErrors(a.AccountLabel+"日模型明细", "A1:F1048576", excelize.IgnoredErrorsNumberStoredAsText); err != nil {
			return nil, err
		}
	}
	if err := f.AddIgnoredErrors(gapSheet, "A1:E1048576", excelize.IgnoredErrorsNumberStoredAsText); err != nil {
		return nil, err
	}

	period := mmPeriodTitle(MMBatchInfo{PeriodLabel: r.PeriodLabel, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd})
	if err := mmReconOverviewSheet(f, st, r, overview, period); err != nil {
		return nil, err
	}
	for _, a := range r.Accounts {
		if err := mmReconKeySheet(f, st, r, a, period); err != nil {
			return nil, err
		}
		if err := mmReconDetailSheet(f, st, r, a, period); err != nil {
			return nil, err
		}
	}
	if err := mmReconGapSheet(f, st, r, gapSheet, period); err != nil {
		return nil, err
	}
	f.SetActiveSheet(0)
	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, fmt.Errorf("生成 xlsx 失败: %w", err)
	}
	return buf.Bytes(), nil
}

// mmSheetWriter 流式写表的小封装：横幅（合并整行）、表头、普通行。
type mmSheetWriter struct {
	sw   *excelize.StreamWriter
	ncol int
	row  int
}

func mmNewSheetWriter(f *excelize.File, sheet string, widths []float64, freezeRow int) (*mmSheetWriter, error) {
	sw, err := f.NewStreamWriter(sheet)
	if err != nil {
		return nil, err
	}
	for i, w := range widths {
		if err := sw.SetColWidth(i+1, i+1, w); err != nil {
			return nil, err
		}
	}
	if freezeRow > 0 {
		if err := sw.SetPanes(&excelize.Panes{Freeze: true, YSplit: freezeRow, TopLeftCell: mmCellName(1, freezeRow+1), ActivePane: "bottomLeft"}); err != nil {
			return nil, err
		}
	}
	return &mmSheetWriter{sw: sw, ncol: len(widths), row: 1}, nil
}

func (w *mmSheetWriter) banner(style int, text string, height float64) error {
	cells := append([]interface{}{mmV(style, text)}, mmBlanks(style, w.ncol-1)...)
	var opts []excelize.RowOpts
	if height > 0 {
		opts = append(opts, excelize.RowOpts{Height: height})
	}
	if err := w.sw.SetRow(mmCellName(1, w.row), cells, opts...); err != nil {
		return err
	}
	if err := w.sw.MergeCell(mmCellName(1, w.row), mmCellName(w.ncol, w.row)); err != nil {
		return err
	}
	w.row++
	return nil
}

func (w *mmSheetWriter) header(st *mmBillStyles, height float64, titles []string) error {
	cells := make([]interface{}, len(titles))
	for i, t := range titles {
		cells[i] = mmV(st.head, t)
	}
	if err := w.sw.SetRow(mmCellName(1, w.row), cells, excelize.RowOpts{Height: height}); err != nil {
		return err
	}
	w.row++
	return nil
}

func (w *mmSheetWriter) line(cells []interface{}) error {
	if err := w.sw.SetRow(mmCellName(1, w.row), cells); err != nil {
		return err
	}
	w.row++
	return nil
}

func (w *mmSheetWriter) skip() { w.row++ }

// mmRateCell 比率单元格；rate 为空（分母为 0）时留空。
func mmRateCell(style int, rate string) excelize.Cell {
	if rate == "" {
		return mmV(style, nil)
	}
	return mmV(style, MustMMDec(rate).Float64())
}

const mmReconInternalNote = "内部资料，含成本与毛利口径，请勿外发"

func mmReconOverviewSheet(f *excelize.File, st *mmBillStyles, r *MMRecon, sheet, period string) error {
	w, err := mmNewSheetWriter(f, sheet, []float64{10, 8, 10, 16, 16, 14, 16, 16, 16, 14, 10, 14, 16, 14, 16, 16}, 0)
	if err != nil {
		return err
	}
	if err := w.banner(st.title, fmt.Sprintf("MiniMax 盈亏核算（%s）", period), 32); err != nil {
		return err
	}
	if err := w.banner(st.sub, fmt.Sprintf("账期：%s 至 %s%s国内与海外分别统计，不换汇合并%s%s", r.PeriodStart, r.PeriodEnd, mmSep, mmSep, mmReconInternalNote), 0); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 36, []string{"账户", "币种", "明细行数", "结算原价", "折后金额", "已抵扣代金券", "券后消耗", "达夫承诺价", "客户结算金额",
		"毛利", "毛利率", "券后超承诺价", "折扣差\n（折后-承诺）", "账户级调账", "账单净额\n（含调账）", "官方仍应补偿"}); err != nil {
		return err
	}
	for _, a := range r.Accounts {
		if err := w.line([]interface{}{
			mmV(st.sCenter, a.AccountLabel), mmV(st.sCenter, a.Currency), mmV(st.sInt, a.Rows),
			mmV(st.sMoney, a.List.Float64()), mmV(st.sMoney, a.Disc.Float64()), mmV(st.sMoney, a.Voucher.Float64()),
			mmV(st.sMoney, a.Net.Float64()), mmV(st.sMoney, a.Promised.Float64()), mmV(st.sMoney, a.Settle.Float64()),
			mmV(st.sMoney, a.Margin.Float64()), mmRateCell(st.sPct, a.MarginRate), mmV(st.sMoney, a.OverPromise.Float64()),
			mmV(st.sMoney, a.DiscGap.Float64()), mmV(st.sMoney, a.AdjustAmount.Float64()), mmV(st.sMoney, a.NetWithAdjust.Float64()),
			mmV(st.tMoney, a.Outstanding.Float64()),
		}); err != nil {
			return err
		}
	}
	w.skip()
	notes := []string{
		"口径说明",
		"达夫承诺价 = 结算原价 × 达夫总给的折扣；券后消耗 = 折后金额 − 已抵扣代金券，即账单上实际要付给上游的钱。",
		"客户结算金额 = 结算原价 × 客户折扣（只算已绑定客户的 Key）；毛利 = 客户结算金额 − 这些 Key 的券后消耗。",
		"券后超承诺价 = 券后消耗 − 达夫承诺价，正数说明上游实际收的比承诺价高（折扣没到位）；其中折扣差 = 折后金额 − 达夫承诺价，代金券是冲减项。",
		"账户级调账是官方对整个账户的补偿（明细里的「账单调整 / manual_refund」行），不归属任何 Key，不进客户账单。",
		"官方仍应补偿 = 券后超承诺价 + 账户级调账；正数 = 还欠我们，负数 = 已多补（调账可能对应往期费用，跨月累计看更准）。",
	}
	notes = append(notes, r.Warnings...)
	for _, a := range r.Accounts {
		for _, n := range a.MarginNotes {
			notes = append(notes, a.AccountLabel+"账户"+n)
		}
	}
	for i, n := range notes {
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

func mmReconKeySheet(f *excelize.File, st *mmBillStyles, r *MMRecon, a MMReconAccount, period string) error {
	w, err := mmNewSheetWriter(f, a.AccountLabel+"分Key", []float64{26, 23, 14, 10, 16, 16, 14, 16, 16, 16, 14, 10, 14, 16, 10}, 4)
	if err != nil {
		return err
	}
	if err := w.banner(st.titleSm, fmt.Sprintf("%s分 Key 盈亏（%s）", a.AccountLabel, period), 28); err != nil {
		return err
	}
	if err := w.banner(st.sub, fmt.Sprintf("金额单位 %s%s按券后消耗由高到低排列%s%s", a.Currency, mmSep, mmSep, mmReconInternalNote), 0); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 36, []string{"Key 名称", "Key ID", "客户", "明细行数", "结算原价", "折后金额", "已抵扣代金券", "券后消耗",
		"达夫承诺价", "客户结算金额", "毛利", "毛利率", "券后超承诺价", "折扣差\n（折后-承诺）", "判定"}); err != nil {
		return err
	}
	for _, k := range a.Keys {
		bound := k.CustomerID != 0
		verdict := st.sCenter
		if k.Verdict == "亏损" {
			verdict = st.sBad
		}
		cells := []interface{}{
			mmV(st.sText, k.KeyName), mmV(st.sCenter, k.KeyID), mmV(st.sText, k.CustomerName), mmV(st.sInt, k.Rows),
			mmV(st.sMoney, k.List.Float64()), mmV(st.sMoney, k.Disc.Float64()), mmV(st.sMoney, k.Voucher.Float64()),
			mmV(st.sMoney, k.Net.Float64()), mmV(st.sMoney, k.Promised.Float64()),
		}
		if bound {
			cells = append(cells, mmV(st.sMoney, k.Settle.Float64()), mmV(st.sMoney, k.Margin.Float64()), mmRateCell(st.sPct, k.MarginRate))
		} else {
			cells = append(cells, mmV(st.sMoney, nil), mmV(st.sMoney, nil), mmV(st.sPct, nil))
		}
		cells = append(cells, mmV(st.sMoney, k.OverPromise.Float64()), mmV(st.sMoney, k.DiscGap.Float64()), mmV(verdict, k.Verdict))
		if err := w.line(cells); err != nil {
			return err
		}
	}
	total := func(label string, cells ...interface{}) error {
		row := []interface{}{mmV(st.tLabel, label), mmV(st.tLabel, nil), mmV(st.tLabel, nil)}
		row = append(row, cells...)
		for len(row) < w.ncol {
			row = append(row, mmV(st.tMoney, nil))
		}
		r0 := w.row
		if err := w.line(row); err != nil {
			return err
		}
		return w.sw.MergeCell(mmCellName(1, r0), mmCellName(3, r0))
	}
	if err := total("业务 Key 小计", mmV(st.tInt, a.Rows), mmV(st.tMoney, a.List.Float64()), mmV(st.tMoney, a.Disc.Float64()),
		mmV(st.tMoney, a.Voucher.Float64()), mmV(st.tMoney, a.Net.Float64()), mmV(st.tMoney, a.Promised.Float64()),
		mmV(st.tMoney, a.Settle.Float64()), mmV(st.tMoney, a.Margin.Float64()), mmRateCell(st.tPct, a.MarginRate),
		mmV(st.tMoney, a.OverPromise.Float64()), mmV(st.tMoney, a.DiscGap.Float64())); err != nil {
		return err
	}
	if err := total("账户级调账（未归属）", mmV(st.tInt, a.AdjustRows), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil),
		mmV(st.tMoney, a.AdjustAmount.Float64())); err != nil {
		return err
	}
	if err := total("账单净额（含调账）", mmV(st.tInt, a.Rows+a.AdjustRows), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil),
		mmV(st.tMoney, a.NetWithAdjust.Float64())); err != nil {
		return err
	}
	if err := total("官方仍应补偿（券后超承诺价 + 调账）", mmV(st.tInt, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil),
		mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tMoney, nil), mmV(st.tPct, nil),
		mmV(st.tMoney, a.Outstanding.Float64())); err != nil {
		return err
	}
	if a.UnboundKeys > 0 {
		w.skip()
		if err := w.banner(st.note, fmt.Sprintf("有 %d 个 Key 未绑定客户（券后 %s），客户结算与毛利留空，不计入上面的客户结算金额与毛利。", a.UnboundKeys, a.UnboundNet.Fixed(4)), 0); err != nil {
			return err
		}
	}
	return w.sw.Flush()
}

func mmReconDetailSheet(f *excelize.File, st *mmBillStyles, r *MMRecon, a MMReconAccount, period string) error {
	w, err := mmNewSheetWriter(f, a.AccountLabel+"日模型明细",
		[]float64{12, 23, 22, 12, 18, 28, 16, 16, 16, 14, 14, 9, 13, 14, 11, 15, 10, 14, 16, 18, 9, 32}, 4)
	if err != nil {
		return err
	}
	if err := w.banner(st.titleSm, fmt.Sprintf("%s每日模型消耗与盈亏（%s）", a.AccountLabel, period), 28); err != nil {
		return err
	}
	if err := w.banner(st.sub, fmt.Sprintf("币种 %s%s账期 %s 至 %s%s%s", a.Currency, mmSep, r.PeriodStart, r.PeriodEnd, mmSep, mmReconInternalNote), 0); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 48, mmReconDetailHeaders); err != nil {
		return err
	}
	qty := func(d MMDec) excelize.Cell {
		if d.Equal(d.Round(0)) {
			return mmV(st.dQty, d.Float64())
		}
		return mmV(st.dQtyFrac, d.Float64())
	}
	first := w.row
	var adjusts []MMReconLine
	for _, l := range r.Lines {
		if l.Account != a.Account {
			continue
		}
		if l.KeyID == "" {
			adjusts = append(adjusts, l)
			continue
		}
		n := w.row
		var notes []string
		if !l.HasOff {
			notes = append(notes, "官方折扣未配置")
		}
		cells := []interface{}{
			mmV(st.dCenter, l.BizDate), mmV(st.dCenter, l.KeyID), mmV(st.dText, l.KeyDisplay), mmV(st.dText, l.CustomerName),
			mmV(st.dText, l.Method), mmV(st.dText, l.Model), qty(l.InQty), qty(l.OutQty), qty(l.TotalQty),
			mmV(st.dMoney, l.List.Float64()), mmV(st.dMoney, l.Disc.Float64()), mmV(st.dDisc, l.Rate.Float64()),
			mmV(st.dMoney, l.Voucher.Float64()), mmF(st.dMoney, fmt.Sprintf("K%d-M%d", n, n), l.N),
			mmV(st.dDisc, l.O.Float64()), mmF(st.dMoney, fmt.Sprintf("J%d*O%d", n, n), l.P),
		}
		if l.Bound {
			if !l.HasCust {
				notes = append(notes, "客户折扣未配置")
			}
			margin := l.R.Sub(l.N)
			cells = append(cells, mmV(st.dDisc, l.Q.Float64()), mmF(st.dMoney, fmt.Sprintf("J%d*Q%d", n, n), l.R),
				mmF(st.dMoney, fmt.Sprintf("N%d-P%d", n, n), l.N.Sub(l.P)), mmF(st.dMoney, fmt.Sprintf("R%d-N%d", n, n), margin),
				mmF(st.dPct, fmt.Sprintf("IF(R%d=0,0,T%d/R%d)", n, n, n), mmRatio(margin, l.R)))
		} else {
			notes = append(notes, "Key 未绑定客户")
			cells = append(cells, mmV(st.dDisc, nil), mmV(st.dMoney, nil),
				mmF(st.dMoney, fmt.Sprintf("N%d-P%d", n, n), l.N.Sub(l.P)), mmV(st.dMoney, nil), mmV(st.dPct, nil))
		}
		cells = append(cells, mmV(st.dText, strings.Join(notes, "；")))
		if err := w.line(cells); err != nil {
			return err
		}
	}
	last := w.row - 1
	tot := append([]interface{}{mmV(st.tLabel, "业务 Key 合计")}, mmBlanks(st.tLabel, 8)...)
	if last >= first {
		sum := func(col string, cached MMDec) excelize.Cell {
			return mmF(st.tMoney, fmt.Sprintf("SUM(%s%d:%s%d)", col, first, col, last), cached)
		}
		n := w.row
		tot = append(tot, sum("J", a.List), sum("K", a.Disc), mmV(st.tRate, nil), sum("M", a.Voucher), sum("N", a.Net),
			mmV(st.tRate, nil), sum("P", a.Promised), mmV(st.tRate, nil), sum("R", a.Settle), sum("S", a.OverPromise), sum("T", a.Margin),
			mmF(st.tPct, fmt.Sprintf("IF(R%d=0,0,T%d/R%d)", n, n, n), mmRatio(a.Margin, a.Settle)), mmV(st.tLabel, nil))
	} else {
		tot = append(tot, mmBlanks(st.tMoney, 13)...)
	}
	totRow := w.row
	if err := w.line(tot); err != nil {
		return err
	}
	if err := w.sw.MergeCell(mmCellName(1, totRow), mmCellName(9, totRow)); err != nil {
		return err
	}
	if len(adjusts) > 0 {
		w.skip()
		if err := w.banner(st.section, "账户级调账（官方补偿，不归属任何 Key，不计入上方合计）", 0); err != nil {
			return err
		}
		for _, l := range adjusts {
			n := w.row
			cells := []interface{}{
				mmV(st.dCenter, l.BizDate), mmV(st.dCenter, "未归属"), mmV(st.dText, l.KeyDisplay), mmV(st.dText, nil),
				mmV(st.dText, l.Method), mmV(st.dText, l.Model), qty(l.InQty), qty(l.OutQty), qty(l.TotalQty),
				mmV(st.dMoney, l.List.Float64()), mmV(st.dMoney, l.Disc.Float64()), mmV(st.dDisc, l.Rate.Float64()),
				mmV(st.dMoney, l.Voucher.Float64()), mmF(st.dMoney, fmt.Sprintf("K%d-M%d", n, n), l.N),
			}
			cells = append(cells, mmBlanks(st.dMoney, 7)...)
			cells = append(cells, mmV(st.dText, "账户级调账"))
			if err := w.line(cells); err != nil {
				return err
			}
		}
	}
	return w.sw.Flush()
}

func mmReconGapSheet(f *excelize.File, st *mmBillStyles, r *MMRecon, sheet, period string) error {
	w, err := mmNewSheetWriter(f, sheet, []float64{8, 24, 23, 14, 32, 11, 13, 11, 16, 16, 27, 16}, 0)
	if err != nil {
		return err
	}
	if err := w.banner(st.titleSm, fmt.Sprintf("折扣未生效分析（%s）", period), 28); err != nil {
		return err
	}
	if err := w.banner(st.note, "口径：未生效 = 逐行的实际折扣（折后金额 ÷ 结算原价）高于达夫承诺折扣超过 0.5 个百分点。"+
		"折扣差 = 折后金额 − 达夫承诺价，即上游少给的折扣金额（未扣代金券）。「折扣生效日」是未生效区间之后第一个按承诺折扣结算的日期。", 30); err != nil {
		return err
	}
	w.skip()
	if err := w.header(st, 36, []string{"账户", "Key 名称", "Key ID", "客户", "模型", "承诺折扣", "未生效行\n实际折扣", "未生效行数",
		"未生效结算原价", "折扣差", "未生效区间", "折扣生效日"}); err != nil {
		return err
	}
	for _, a := range r.Accounts {
		if len(a.Gaps) == 0 {
			continue
		}
		for _, g := range a.Gaps {
			eff := g.EffectiveFrom
			if eff == "" {
				eff = "账期内未生效"
			}
			if err := w.line([]interface{}{
				mmV(st.sCenter, a.AccountLabel), mmV(st.sText, g.KeyName), mmV(st.sCenter, g.KeyID), mmV(st.sText, g.CustomerName),
				mmV(st.sText, g.Model), mmV(st.sCenter, g.Promised), mmRateCell(st.sRate, g.ActualRate), mmV(st.sInt, g.Rows),
				mmV(st.sMoney, g.List.Float64()), mmV(st.sMoney, g.Gap.Float64()), mmV(st.sCenter, g.First+" ~ "+g.Last), mmV(st.sCenter, eff),
			}); err != nil {
				return err
			}
		}
		r0 := w.row
		row := append([]interface{}{mmV(st.tLabel, fmt.Sprintf("%s小计（%s）", a.AccountLabel, a.Currency))}, mmBlanks(st.tLabel, 6)...)
		row = append(row, mmV(st.tInt, a.GapRows), mmV(st.tMoney, a.GapList.Float64()), mmV(st.tMoney, a.GapTotal.Float64()), mmV(st.tLabel, nil), mmV(st.tLabel, nil))
		if err := w.line(row); err != nil {
			return err
		}
		if err := w.sw.MergeCell(mmCellName(1, r0), mmCellName(7, r0)); err != nil {
			return err
		}
		w.skip()
	}
	return w.sw.Flush()
}
