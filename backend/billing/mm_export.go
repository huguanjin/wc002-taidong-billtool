package billing

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// 客户账单导出（xlsx + 说明文本）与官方账单回写。
//
// 客户版明细是 12 列 + 一列「折扣备注」（客户折扣规则的备注，写给客户看的说明），不含任何成本口径；
// 导出前对生成的文件做一次敏感字段扫描，命中即阻断。

// 客户版明细列（不含任何成本口径）。
var mmCustomerColumns = []string{
	"账单归属日期", "接口密钥ID", "接口密钥名称", "消费账号", "接口", "模型",
	"输入用量", "输出用量", "总用量", "结算原价", "客户折扣", "客户结算金额",
}

// 客户版里绝不能出现的字样（官方折扣、成本、毛利、内部备注等）。
var mmSensitiveWords = []string{
	"折后金额", "折扣率", "代金券", "券后", "官方", "达夫", "毛利", "成本", "内部备注", "永久5折", "永久 5 折", "补差",
}

// mmNoteHeader 明细表最后一列：出账时命中的客户折扣规则的备注。
const mmNoteHeader = "折扣备注"

// mmScanNote 扫描折扣备注。备注是写给客户看的说明，「官方免费体验」这类说法是正当的，所以放行「官方」二字；
// 其余成本口径的字样（折后金额、代金券、达夫、毛利、永久5折……）照样拦。
func mmScanNote(text string) []string {
	var hit []string
	for _, w := range MMScanSensitive(text) {
		if w != "官方" {
			hit = append(hit, w)
		}
	}
	return hit
}

// MMScanSensitive 扫描文本里的敏感字样，返回命中的词。
func MMScanSensitive(text string) []string {
	var hit []string
	for _, w := range mmSensitiveWords {
		if strings.Contains(text, w) {
			hit = append(hit, w)
		}
	}
	return hit
}

// MMCustomerExportName 导出文件名：{客户}_{账期}_MiniMax消耗账单_v{n}.xlsx。
func MMCustomerExportName(info MMBatchInfo) string {
	rep := strings.NewReplacer("\\", "_", "/", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	return fmt.Sprintf("%s_%s_MiniMax消耗账单_v%d.xlsx", rep.Replace(info.CustomerName), rep.Replace(info.PeriodLabel), info.Version)
}

func mmGroupDigits(s string) string {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac := s, ""
	if i := strings.Index(s, "."); i >= 0 {
		intPart, frac = s[:i], s[i:]
	}
	var b strings.Builder
	for i, ch := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	out := b.String() + frac
	if neg {
		out = "-" + out
	}
	return out
}

func mmMoney(d MMDec) string { return mmGroupDigits(d.Fixed(4)) }

// 客户版明细表头：与 mmCustomerColumns 一一对应，用量列带单位提示。
var mmCustomerHeaders = []string{
	"账单归属日期", "接口密钥ID", "接口密钥名称", "消费账号", "接口", "模型",
	"输入用量\n（token/字符/search）", "输出用量\n（token/字符/search）", "总用量\n（token/字符/search）",
	"结算原价", "客户折扣", "客户结算金额",
}

const (
	mmSumSheet       = "按Key汇总"
	mmDetailHeadRow  = 4 // 明细表：1 标题 / 2 副标题 / 3 空行 / 4 表头
	mmDetailFirstRow = 5
)

func mmCurrencyName(cur string) string {
	switch cur {
	case "CNY":
		return "人民币"
	case "USD":
		return "美元"
	}
	return cur
}

func mmCurrencyUnit(cur string) string {
	switch cur {
	case "CNY":
		return "元"
	case "USD":
		return "美元"
	}
	return cur
}

// mmPeriodTitle 标题里的账期：单月写「2026年11月」，区间写起止日期。
func mmPeriodTitle(info MMBatchInfo) string {
	if t, err := time.Parse("2006-01", info.PeriodLabel); err == nil {
		return fmt.Sprintf("%d年%d月", t.Year(), int(t.Month()))
	}
	return info.PeriodStart + " 至 " + info.PeriodEnd
}

type mmBillStyles struct {
	title, titleSm, sub, section, head, note int
	// 汇总表数据行（10 号字）
	sText, sCenter, sInt, sMoney, sRate, sFx int
	// 小计 / 合计行
	tLabel, tInt, tMoney, tRate, tFx int
	// 明细数据行（9 号字）
	dText, dCenter, dQty, dQtyFrac, dMoney, dDisc, dDisc4, dFx int
	// 盈亏核算（内部表）用：百分比、亏损标红
	sPct, tPct, dPct, sBad int
}

func mmNewBillStyles(f *excelize.File) (*mmBillStyles, error) {
	border := []excelize.Border{
		{Type: "left", Color: "BFBFBF", Style: 1}, {Type: "right", Color: "BFBFBF", Style: 1},
		{Type: "top", Color: "BFBFBF", Style: 1}, {Type: "bottom", Color: "BFBFBF", Style: 1},
	}
	var firstErr error
	mk := func(size float64, bold bool, color, fill, align, numFmt string, wrap, bordered bool) int {
		if color == "" {
			color = "000000"
		}
		st := &excelize.Style{
			Font:      &excelize.Font{Family: "微软雅黑", Size: size, Bold: bold, Color: color},
			Alignment: &excelize.Alignment{Horizontal: align, Vertical: "center", WrapText: wrap},
		}
		if fill != "" {
			st.Fill = excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{fill}}
		}
		if numFmt != "" {
			st.CustomNumFmt = &numFmt
		}
		if bordered {
			st.Border = border
		}
		id, err := f.NewStyle(st)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return id
	}
	const (
		navy  = "1F4E79"
		total = "D9E2F3"
		money = "#,##0.0000"
		rate  = "0.0000"
		fxFmt = "0.00####"
	)
	s := &mmBillStyles{
		title:   mk(15, true, "", "", "center", "", false, false),
		titleSm: mk(14, true, "", "", "center", "", false, false),
		sub:     mk(10, false, "595959", "", "center", "", false, false),
		section: mk(11, true, navy, "F2F2F2", "left", "", false, false),
		head:    mk(10, true, "FFFFFF", navy, "center", "", true, true),
		note:    mk(9, false, "808080", "", "left", "", true, false),

		sText:   mk(10, false, "", "", "left", "", false, true),
		sCenter: mk(10, false, "", "", "center", "", false, true),
		sInt:    mk(10, false, "", "", "center", "#,##0", false, true),
		sMoney:  mk(10, false, "", "", "", money, false, true),
		sRate:   mk(10, false, "", "", "center", rate, false, true),
		sFx:     mk(10, false, "", "", "center", fxFmt, false, true),

		tLabel: mk(10, true, "", total, "center", "", false, true),
		tInt:   mk(10, true, "", total, "center", "#,##0", false, true),
		tMoney: mk(10, true, "", total, "", money, false, true),
		tRate:  mk(10, true, "", total, "center", rate, false, true),
		tFx:    mk(10, true, "", total, "center", fxFmt, false, true),

		dText:    mk(9, false, "", "", "left", "", false, true),
		dCenter:  mk(9, false, "", "", "center", "", false, true),
		dQty:     mk(9, false, "", "", "", "#,##0", false, true),
		dQtyFrac: mk(9, false, "", "", "", "#,##0.0#####", false, true),
		dMoney:   mk(9, false, "", "", "", money, false, true),
		dDisc:    mk(9, false, "", "", "center", "0.00##", false, true),
		dFx:      mk(9, false, "", "", "center", fxFmt, false, true),
		dDisc4:   mk(9, false, "", "", "center", rate, false, true),

		sPct: mk(10, false, "", "", "center", "0.00%", false, true),
		tPct: mk(10, true, "", total, "center", "0.00%", false, true),
		dPct: mk(9, false, "", "", "center", "0.00%", false, true),
		sBad: mk(10, true, "C00000", "", "center", "", false, true),
	}
	return s, firstErr
}

type mmKeyAgg struct {
	id, name     string
	rows         int
	list, settle MMDec
}

// mmAccSheet 一个账户的明细表布局：行号先算好，汇总表的公式要引用它。
type mmAccSheet struct {
	acc            MMAccountSummary
	sheet          string
	conv           bool // 该账户币种 ≠ 客户结算币种，需按汇率折算
	normal, adjust []MMBillLine
	keys           []mmKeyAgg
	list, settle   MMDec
	adjList        MMDec
	adjSettle      MMDec
	first, last    int // 正常明细的数据行范围（含）
	totalRow       int
	adjTitleRow    int
	adjFirst       int
	adjLast        int
	adjTotalRow    int
}

func mmCellName(col, row int) string {
	n, _ := excelize.CoordinatesToCellName(col, row)
	return n
}

func mmColName(col int) string {
	n, _ := excelize.ColumnNumberToName(col)
	return n
}

// mmV 带样式的值单元格；v 为 nil 时只有样式（合并区域、留空的格子用）。
func mmV(style int, v interface{}) excelize.Cell { return excelize.Cell{StyleID: style, Value: v} }

// mmF 公式单元格。cached 是系统按同一口径算出的结果，作为缓存值一并写入：
// 不重算公式的查看器（微信 / 邮箱预览、手机端）也能直接看到数字。
func mmF(style int, formula string, cached MMDec) excelize.Cell {
	return excelize.Cell{StyleID: style, Formula: formula, Value: cached.Float64()}
}

func mmBlanks(style, n int) []interface{} {
	out := make([]interface{}, n)
	for i := range out {
		out[i] = mmV(style, nil)
	}
	return out
}

func mmRatio(num, den MMDec) MMDec {
	q, ok := num.Quo(den)
	if !ok {
		return MMDec{}
	}
	return q
}

// mmLayoutAccount 拆出账户的正常行 / 调账行，按 Key 汇总，并排好明细表的行号。
func mmLayoutAccount(b *MMIssuedBatch, acc MMAccountSummary, conv bool) (*mmAccSheet, error) {
	a := &mmAccSheet{acc: acc, sheet: acc.AccountLabel + "明细", conv: conv && acc.Currency != acc.SettleCurrency}
	byKey := map[string]*mmKeyAgg{}
	for i, l := range b.Lines {
		if l.Account != acc.Account {
			continue
		}
		// 导出的公式是「结算原价 × 客户折扣」，快照里的金额必须与之一致，否则宁可不出文件。
		if err := MMAssertSettle(i+1, l, l.R); err != nil {
			return nil, fmt.Errorf("导出校验未通过：%w", err)
		}
		if l.Flag == "adjust" {
			a.adjust = append(a.adjust, l)
			a.adjList, a.adjSettle = a.adjList.Add(l.List), a.adjSettle.Add(l.R)
			continue
		}
		a.normal = append(a.normal, l)
		a.list, a.settle = a.list.Add(l.List), a.settle.Add(l.R)
		k := byKey[l.KeyID]
		if k == nil {
			k = &mmKeyAgg{id: l.KeyID, name: l.KeyDisplay}
			byKey[l.KeyID] = k
		}
		k.rows++
		k.list, k.settle = k.list.Add(l.List), k.settle.Add(l.R)
	}
	eps := MustMMDec(mmSettleEpsilon)
	if a.list.Sub(acc.ListTotal).Abs().Cmp(eps) >= 0 || a.settle.Sub(acc.SettleTotal).Abs().Cmp(eps) >= 0 {
		return nil, fmt.Errorf("导出校验未通过：%s明细合计（结算原价 %s / 客户结算 %s）与账单合计（%s / %s）不一致",
			acc.AccountLabel, a.list.Fixed(6), a.settle.Fixed(6), acc.ListTotal.Fixed(6), acc.SettleTotal.Fixed(6))
	}
	for _, k := range byKey {
		a.keys = append(a.keys, *k)
	}
	sort.Slice(a.keys, func(i, j int) bool {
		if c := a.keys[i].list.Cmp(a.keys[j].list); c != 0 {
			return c > 0
		}
		return a.keys[i].id < a.keys[j].id
	})
	a.first = mmDetailFirstRow
	a.last = a.first + len(a.normal) - 1
	a.totalRow = a.last + 1
	if len(a.adjust) > 0 {
		a.adjTitleRow = a.totalRow + 2
		a.adjFirst = a.adjTitleRow + 1
		a.adjLast = a.adjFirst + len(a.adjust) - 1
		a.adjTotalRow = a.adjLast + 1
	}
	return a, nil
}

// MMBuildCustomerWorkbook 生成客户版 xlsx：按Key汇总 / 国内按模型汇总 / 海外按模型汇总 / 国内明细 / 海外明细
// （按客户实际涉及的账户生成）。
//
// 金额都写成公式并带缓存值，客户可以点开单元格自行核对：
//   - 明细行：客户结算金额 = 结算原价 × 客户折扣；
//   - 明细合计：SUM；
//   - 汇总表各 Key：按接口密钥ID从明细表汇总；小计 = 各 Key 之和；综合折扣 = 客户结算 ÷ 结算原价；
//   - 按模型汇总：按模型名称从明细表汇总行数、用量与金额。
func MMBuildCustomerWorkbook(b *MMIssuedBatch) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()

	st, err := mmNewBillStyles(f)
	if err != nil {
		return nil, err
	}

	conv := b.Info.FxRate != ""
	fx := MMDec{}
	if conv {
		fx = MustMMDec(b.Info.FxRate)
	}
	sheets := make([]*mmAccSheet, 0, len(b.Accounts))
	for _, acc := range b.Accounts {
		a, err := mmLayoutAccount(b, acc, conv)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, a)
	}

	if _, err := f.NewSheet(mmSumSheet); err != nil {
		return nil, err
	}
	_ = f.DeleteSheet("Sheet1")
	// 汇总类的表排在前面，逐行明细放最后。
	for _, a := range sheets {
		if _, err := f.NewSheet(mmModelSheetName(a.acc.AccountLabel)); err != nil {
			return nil, err
		}
	}
	for _, a := range sheets {
		if _, err := f.NewSheet(a.sheet); err != nil {
			return nil, err
		}
	}
	off, on := false, true
	if err := f.SetSheetView(mmSumSheet, 0, &excelize.ViewOptions{ShowGridLines: &off}); err != nil {
		return nil, err
	}
	// Key ID 是按文本存的 19 位数字，关掉 Excel「以文本形式存储的数字」的绿色角标。
	textCols := map[string]string{mmSumSheet: "A1:B1048576"}
	for _, a := range sheets {
		textCols[a.sheet] = "A1:F1048576"
	}
	for sheet, ref := range textCols {
		if err := f.AddIgnoredErrors(sheet, ref, excelize.IgnoredErrorsNumberStoredAsText); err != nil {
			return nil, err
		}
	}
	// 缓存值与公式同口径；让 Excel 打开时再整本重算一遍，以它自己的结果为准。
	if err := f.SetCalcProps(&excelize.CalcPropsOptions{FullCalcOnLoad: &on}); err != nil {
		return nil, err
	}

	if err := mmWriteSummarySheet(f, st, b.Info, sheets, fx); err != nil {
		return nil, err
	}
	for _, a := range sheets {
		if err := mmWriteModelSheet(f, st, b.Info, a, fx); err != nil {
			return nil, err
		}
	}
	for _, a := range sheets {
		if err := mmWriteDetailSheet(f, st, b.Info, a, fx); err != nil {
			return nil, err
		}
	}
	f.SetActiveSheet(0)

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, fmt.Errorf("生成 xlsx 失败: %w", err)
	}
	// 对生成的文件本身再扫一遍：不信任构造过程，只信任最终产物。
	if hits, err := mmScanWorkbook(buf.Bytes(), b.Info.CustomerName); err != nil {
		return nil, err
	} else if len(hits) > 0 {
		return nil, fmt.Errorf("客户账单含敏感字段，已阻断导出：%s", strings.Join(hits, "；"))
	}
	return buf.Bytes(), nil
}

const mmSep = "\u3000｜\u3000"

var mmCNOrdinals = []string{"一", "二", "三", "四", "五", "六", "七", "八", "九", "十"}

func mmWriteSummarySheet(f *excelize.File, st *mmBillStyles, info MMBatchInfo, sheets []*mmAccSheet, fx MMDec) error {
	sw, err := f.NewStreamWriter(mmSumSheet)
	if err != nil {
		return err
	}
	ncol := 6
	var convNotes []string
	for _, a := range sheets {
		if a.conv {
			ncol = 8
			convNotes = append(convNotes, fmt.Sprintf("%s（%s）按汇率 %s 折算为 %s 结算", a.acc.AccountLabel, a.acc.Currency, fx.Trim(6), a.acc.SettleCurrency))
		}
	}
	for i, w := range []float64{24, 26, 10, 20, 20, 12, 10, 20}[:ncol] {
		if err := sw.SetColWidth(i+1, i+1, w); err != nil {
			return err
		}
	}
	banner := func(row, style, width int, text string, height float64) error {
		cells := append([]interface{}{mmV(style, text)}, mmBlanks(style, width-1)...)
		var opts []excelize.RowOpts
		if height > 0 {
			opts = append(opts, excelize.RowOpts{Height: height})
		}
		if err := sw.SetRow(mmCellName(1, row), cells, opts...); err != nil {
			return err
		}
		return sw.MergeCell(mmCellName(1, row), mmCellName(width, row))
	}

	if err := banner(1, st.title, ncol, fmt.Sprintf("%s MiniMax 消耗账单汇总（%s）", info.CustomerName, mmPeriodTitle(info)), 32); err != nil {
		return err
	}
	sub := fmt.Sprintf("客户：%s%s账期：%s 至 %s", info.CustomerName, mmSep, info.PeriodStart, info.PeriodEnd)
	switch {
	case len(convNotes) > 0:
		sub += mmSep + strings.Join(convNotes, "；")
	case len(sheets) > 1:
		sub += mmSep + "国内与海外分别计价，不做币种合并"
	case len(sheets) == 1:
		sub += mmSep + fmt.Sprintf("币种：%s %s", mmCurrencyName(sheets[0].acc.Currency), sheets[0].acc.Currency)
	}
	if info.Version > 1 {
		sub += mmSep + fmt.Sprintf("版本：v%d", info.Version)
	}
	if err := banner(2, st.sub, ncol, sub, 0); err != nil {
		return err
	}

	row := 4
	// subRows 各账户「小计」所在的行，合计区的公式要引用它们。
	subRows := make([]int, len(sheets))
	for i, a := range sheets {
		ord := ""
		if i < len(mmCNOrdinals) {
			ord = mmCNOrdinals[i] + "、"
		}
		width := 6
		if a.conv {
			width = 8
		}
		if err := banner(row, st.section, width, fmt.Sprintf("%s%s（%s %s）", ord, a.acc.AccountLabel, mmCurrencyName(a.acc.Currency), a.acc.Currency), 0); err != nil {
			return err
		}
		row++

		unit := mmCurrencyUnit(a.acc.Currency)
		hdr := []interface{}{
			mmV(st.head, "接口密钥ID"), mmV(st.head, "接口密钥名称"), mmV(st.head, "明细行数"),
			mmV(st.head, "结算原价（"+unit+"）"), mmV(st.head, "客户结算金额（"+unit+"）"), mmV(st.head, "综合折扣"),
		}
		if a.conv {
			hdr = append(hdr, mmV(st.head, "汇率"), mmV(st.head, "折算后金额（"+mmCurrencyUnit(a.acc.SettleCurrency)+"）"))
		}
		if err := sw.SetRow(mmCellName(1, row), hdr); err != nil {
			return err
		}
		row++

		// 按 Key 汇总用 SUMPRODUCT 做文本精确匹配。不能用 SUMIF / COUNTIF：它们会把 19 位的 Key ID
		// 当数字比较，只认前 15 位，两个相近的 Key 会被算到一起。
		q := strings.ReplaceAll(a.sheet, "'", "''")
		rng := func(col string) string {
			return fmt.Sprintf("'%s'!$%s$%d:$%s$%d", q, col, a.first, col, a.last)
		}
		firstKey := row
		for _, k := range a.keys {
			cells := []interface{}{
				mmV(st.sCenter, k.id), mmV(st.sText, k.name),
				mmF(st.sInt, fmt.Sprintf("SUMPRODUCT((%s=A%d)*1)", rng("B"), row), MMDecFromInt(int64(k.rows))),
				mmF(st.sMoney, fmt.Sprintf("SUMPRODUCT((%s=A%d)*%s)", rng("B"), row, rng("J")), k.list),
				mmF(st.sMoney, fmt.Sprintf("SUMPRODUCT((%s=A%d)*%s)", rng("B"), row, rng("L")), k.settle),
				mmF(st.sRate, fmt.Sprintf("IF(D%d=0,0,E%d/D%d)", row, row, row), mmRatio(k.settle, k.list)),
			}
			if a.conv {
				cells = append(cells, mmV(st.sFx, fx.Float64()), mmF(st.sMoney, fmt.Sprintf("E%d*G%d", row, row), k.settle.Mul(fx)))
			}
			if err := sw.SetRow(mmCellName(1, row), cells); err != nil {
				return err
			}
			row++
		}

		tot := []interface{}{mmV(st.tLabel, "小计"), mmV(st.tLabel, nil)}
		if len(a.keys) > 0 {
			sum := func(col string) string { return fmt.Sprintf("SUM(%s%d:%s%d)", col, firstKey, col, row-1) }
			tot = append(tot,
				mmF(st.tInt, sum("C"), MMDecFromInt(int64(len(a.normal)))),
				mmF(st.tMoney, sum("D"), a.list),
				mmF(st.tMoney, sum("E"), a.settle),
				mmF(st.tRate, fmt.Sprintf("IF(D%d=0,0,E%d/D%d)", row, row, row), mmRatio(a.settle, a.list)))
		} else {
			tot = append(tot, mmV(st.tInt, 0), mmV(st.tMoney, 0), mmV(st.tMoney, 0), mmV(st.tRate, 0))
		}
		if a.conv {
			tot = append(tot, mmV(st.tFx, fx.Float64()), mmF(st.tMoney, fmt.Sprintf("E%d*G%d", row, row), a.settle.Mul(fx)))
		}
		if err := sw.SetRow(mmCellName(1, row), tot); err != nil {
			return err
		}
		if err := sw.MergeCell(mmCellName(1, row), mmCellName(2, row)); err != nil {
			return err
		}
		subRows[i] = row
		row++

		if len(a.adjust) > 0 {
			cells := []interface{}{
				mmV(st.sText, "调账 / 退款（单独列示，不计入小计）"), mmV(st.sText, nil),
				mmV(st.sInt, len(a.adjust)),
				mmF(st.sMoney, fmt.Sprintf("'%s'!J%d", q, a.adjTotalRow), a.adjList),
				mmF(st.sMoney, fmt.Sprintf("'%s'!L%d", q, a.adjTotalRow), a.adjSettle),
				mmV(st.sRate, nil),
			}
			if err := sw.SetRow(mmCellName(1, row), cells); err != nil {
				return err
			}
			if err := sw.MergeCell(mmCellName(1, row), mmCellName(2, row)); err != nil {
				return err
			}
			row++
		}
		row++
	}

	note := "核对说明：① 明细表每一行「客户结算金额 = 结算原价 × 客户折扣」；② 本表各接口密钥的行数与金额，按接口密钥ID从对应明细表汇总；" +
		"③ 小计为各接口密钥之和，综合折扣 = 客户结算金额 ÷ 结算原价"

	// 合计区：客户约定了统一的结算币种时，各账户折算成同一币种后再求一次和。
	//
	// 没有它的话，这张表只有「国内小计（元）」和「海外折算后金额（元）」两个数，
	// 客户要付的总数得自己拿计算器加——而这正是统一币种出账要给出的那个数。
	// 各账户按原币种分别结算时（没有折算）不出这一区：人民币和美金不能相加。
	if cur, ok := mmUnifiedSettleCurrency(sheets); ok {
		ord := ""
		if len(sheets) < len(mmCNOrdinals) {
			ord = mmCNOrdinals[len(sheets)] + "、"
		}
		unit := mmCurrencyUnit(cur)
		if err := banner(row, st.section, 6, fmt.Sprintf("%s合计（折算为%s %s）", ord, mmCurrencyName(cur), cur), 0); err != nil {
			return err
		}
		row++
		hdr := []interface{}{
			mmV(st.head, "账户"), mmV(st.head, nil), mmV(st.head, "明细行数"),
			mmV(st.head, "结算原价（"+unit+"）"), mmV(st.head, "客户结算金额（"+unit+"）"), mmV(st.head, "综合折扣"),
		}
		if err := sw.SetRow(mmCellName(1, row), hdr); err != nil {
			return err
		}
		if err := sw.MergeCell(mmCellName(1, row), mmCellName(2, row)); err != nil {
			return err
		}
		row++

		first := row
		var rowsAll int
		var listAll, settleAll MMDec
		for i, a := range sheets {
			sr := subRows[i]
			label := a.acc.AccountLabel
			// 结算原价与客户结算金额都引用上面该账户的小计；需要折算的账户再乘它那一行的汇率，
			// 折算后的结算金额直接引用小计行已经算好的「折算后金额」，两处不会各算出一个数。
			listF, settleF := fmt.Sprintf("D%d", sr), fmt.Sprintf("E%d", sr)
			list, settle := a.list, a.settle
			if a.conv {
				label += fmt.Sprintf("（%s 按汇率 %s 折算）", a.acc.Currency, fx.Trim(6))
				listF, settleF = fmt.Sprintf("D%d*G%d", sr, sr), fmt.Sprintf("H%d", sr)
				list, settle = a.list.Mul(fx), a.settle.Mul(fx)
			}
			cells := []interface{}{
				mmV(st.sText, label), mmV(st.sText, nil),
				mmF(st.sInt, fmt.Sprintf("C%d", sr), MMDecFromInt(int64(len(a.normal)))),
				mmF(st.sMoney, listF, list),
				mmF(st.sMoney, settleF, settle),
				mmF(st.sRate, fmt.Sprintf("IF(D%d=0,0,E%d/D%d)", row, row, row), mmRatio(settle, list)),
			}
			if err := sw.SetRow(mmCellName(1, row), cells); err != nil {
				return err
			}
			if err := sw.MergeCell(mmCellName(1, row), mmCellName(2, row)); err != nil {
				return err
			}
			rowsAll += len(a.normal)
			listAll, settleAll = listAll.Add(list), settleAll.Add(settle)
			row++
		}
		sum := func(col string) string { return fmt.Sprintf("SUM(%s%d:%s%d)", col, first, col, row-1) }
		tot := []interface{}{
			mmV(st.tLabel, "合计"), mmV(st.tLabel, nil),
			mmF(st.tInt, sum("C"), MMDecFromInt(int64(rowsAll))),
			mmF(st.tMoney, sum("D"), listAll),
			mmF(st.tMoney, sum("E"), settleAll),
			mmF(st.tRate, fmt.Sprintf("IF(D%d=0,0,E%d/D%d)", row, row, row), mmRatio(settleAll, listAll)),
		}
		if err := sw.SetRow(mmCellName(1, row), tot); err != nil {
			return err
		}
		if err := sw.MergeCell(mmCellName(1, row), mmCellName(2, row)); err != nil {
			return err
		}
		row += 2
		note += fmt.Sprintf("；④ 合计为各账户小计折算为%s后相加", mmCurrencyName(cur))
	}

	note += "。以上单元格均为公式，可点开查看并自行验算。"
	if err := banner(row, st.note, ncol, note, 30); err != nil {
		return err
	}
	return sw.Flush()
}

// mmUnifiedSettleCurrency 这张账单是不是「统一币种」出的：涉及多个账户、结算币种相同、
// 且至少有一个账户做了折算。是的话返回那个结算币种。
func mmUnifiedSettleCurrency(sheets []*mmAccSheet) (string, bool) {
	if len(sheets) < 2 {
		return "", false
	}
	cur, anyConv := sheets[0].acc.SettleCurrency, false
	for _, a := range sheets {
		if a.acc.SettleCurrency == "" || a.acc.SettleCurrency != cur {
			return "", false
		}
		anyConv = anyConv || a.conv
	}
	return cur, anyConv
}

func mmWriteDetailSheet(f *excelize.File, st *mmBillStyles, info MMBatchInfo, a *mmAccSheet, fx MMDec) error {
	sw, err := f.NewStreamWriter(a.sheet)
	if err != nil {
		return err
	}
	widths := []float64{13, 23, 24, 10, 20, 28, 22, 22, 22, 15, 10, 16}
	if a.conv {
		widths = append(widths, 10, 16)
	}
	widths = append(widths, 30) // 折扣备注永远在最后一列，不打乱前面公式引用的列位置
	ncol := len(widths)
	for i, w := range widths {
		if err := sw.SetColWidth(i+1, i+1, w); err != nil {
			return err
		}
	}
	if err := sw.SetPanes(&excelize.Panes{Freeze: true, YSplit: mmDetailHeadRow,
		TopLeftCell: mmCellName(1, mmDetailFirstRow), ActivePane: "bottomLeft"}); err != nil {
		return err
	}
	lastCol := mmColName(ncol)
	banner := func(row, style int, text string, height float64) error {
		cells := append([]interface{}{mmV(style, text)}, mmBlanks(style, ncol-1)...)
		var opts []excelize.RowOpts
		if height > 0 {
			opts = append(opts, excelize.RowOpts{Height: height})
		}
		if err := sw.SetRow(mmCellName(1, row), cells, opts...); err != nil {
			return err
		}
		return sw.MergeCell(mmCellName(1, row), fmt.Sprintf("%s%d", lastCol, row))
	}

	if err := banner(1, st.titleSm, info.CustomerName+" MiniMax 消耗账单明细", 28); err != nil {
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

	hdr := make([]interface{}, 0, ncol)
	for _, h := range mmCustomerHeaders {
		hdr = append(hdr, mmV(st.head, h))
	}
	if a.conv {
		hdr = append(hdr, mmV(st.head, "汇率"), mmV(st.head, "折算后金额"))
	}
	hdr = append(hdr, mmV(st.head, mmNoteHeader))
	if err := sw.SetRow(mmCellName(1, mmDetailHeadRow), hdr, excelize.RowOpts{Height: 36}); err != nil {
		return err
	}

	qty := func(d MMDec) excelize.Cell {
		if d.Equal(d.Round(0)) {
			return mmV(st.dQty, d.Float64())
		}
		return mmV(st.dQtyFrac, d.Float64())
	}
	writeLine := func(r int, l MMBillLine) error {
		cells := []interface{}{
			mmV(st.dCenter, l.BizDate), mmV(st.dCenter, l.KeyID), mmV(st.dText, l.KeyDisplay), mmV(st.dCenter, a.acc.AccountLabel),
			mmV(st.dText, l.Method), mmV(st.dText, l.Model),
			qty(l.InQty), qty(l.OutQty), qty(l.TotalQty),
			mmV(st.dMoney, l.List.Float64()), mmV(st.dDisc, l.Q.Float64()),
			mmF(st.dMoney, fmt.Sprintf("J%d*K%d", r, r), l.List.Mul(l.Q)),
		}
		if a.conv {
			cells = append(cells, mmV(st.dFx, fx.Float64()), mmF(st.dMoney, fmt.Sprintf("L%d*M%d", r, r), l.List.Mul(l.Q).Mul(fx)))
		}
		if l.CustNote != "" {
			cells = append(cells, mmV(st.dText, l.CustNote))
		} else {
			cells = append(cells, mmV(st.dText, nil))
		}
		return sw.SetRow(mmCellName(1, r), cells)
	}
	// 合计 / 小计行：A~I 合并成标签，J、L 对上方数据行求和。
	totalRow := func(r int, label string, first, last int, list, settle MMDec, withRate bool) error {
		cells := append([]interface{}{mmV(st.tLabel, label)}, mmBlanks(st.tLabel, 8)...)
		if last >= first {
			cells = append(cells, mmF(st.tMoney, fmt.Sprintf("SUM(J%d:J%d)", first, last), list))
			if withRate {
				cells = append(cells, mmF(st.tRate, fmt.Sprintf("IF(J%d=0,0,L%d/J%d)", r, r, r), mmRatio(settle, list)))
			} else {
				cells = append(cells, mmV(st.tRate, nil))
			}
			cells = append(cells, mmF(st.tMoney, fmt.Sprintf("SUM(L%d:L%d)", first, last), settle))
		} else {
			cells = append(cells, mmV(st.tMoney, 0), mmV(st.tRate, nil), mmV(st.tMoney, 0))
		}
		if a.conv {
			cells = append(cells, mmV(st.tFx, fx.Float64()), mmF(st.tMoney, fmt.Sprintf("L%d*M%d", r, r), settle.Mul(fx)))
		}
		cells = append(cells, mmV(st.tLabel, nil))
		if err := sw.SetRow(mmCellName(1, r), cells); err != nil {
			return err
		}
		return sw.MergeCell(mmCellName(1, r), mmCellName(9, r))
	}

	for i, l := range a.normal {
		if err := writeLine(a.first+i, l); err != nil {
			return err
		}
	}
	if err := totalRow(a.totalRow, "合计", a.first, a.last, a.list, a.settle, true); err != nil {
		return err
	}
	if len(a.adjust) > 0 {
		if err := banner(a.adjTitleRow, st.section, "调账 / 退款（单独列示，不计入上方合计）", 0); err != nil {
			return err
		}
		for i, l := range a.adjust {
			if err := writeLine(a.adjFirst+i, l); err != nil {
				return err
			}
		}
		if err := totalRow(a.adjTotalRow, "调账小计", a.adjFirst, a.adjLast, a.adjList, a.adjSettle, false); err != nil {
			return err
		}
	}
	return sw.Flush()
}

// mmScanWorkbook 扫描整本 xlsx 的所有单元格。接口密钥名称列与客户名称是客户自己的命名，不在扫描范围内；
// 「折扣备注」列按 mmScanNote 的口径扫（放行「官方」二字，其余照拦）。
func mmScanWorkbook(data []byte, ignore ...string) ([]string, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var hits []string
	for _, sheet := range f.GetSheetList() {
		rows, err := f.GetRows(sheet)
		if err != nil {
			return nil, err
		}
		skipCol, noteCol := -1, -1
		for ri, row := range rows {
			isHeader := false
			for ci, c := range row {
				switch c {
				case "接口密钥名称":
					skipCol, isHeader = ci, true
				case mmNoteHeader:
					noteCol, isHeader = ci, true
				}
			}
			for ci, c := range row {
				if ci == skipCol && !isHeader {
					continue
				}
				text := c
				for _, ig := range ignore {
					if ig != "" {
						text = strings.ReplaceAll(text, ig, "")
					}
				}
				scan := MMScanSensitive
				if ci == noteCol && !isHeader {
					scan = mmScanNote
				}
				for _, w := range scan(text) {
					hits = append(hits, fmt.Sprintf("%s 第%d行第%d列「%s」含「%s」", sheet, ri+1, ci+1, c, w))
				}
			}
		}
	}
	return hits, nil
}

// MMBillSummaryText 账单说明文本（可直接复制发给客户）。同样不含任何成本口径。
func MMBillSummaryText(b *MMIssuedBatch) string {
	var sb strings.Builder
	info := b.Info
	fmt.Fprintf(&sb, "【MiniMax 消耗账单说明】\n")
	fmt.Fprintf(&sb, "客户：%s\n", info.CustomerName)
	fmt.Fprintf(&sb, "账期：%s（%s 至 %s）　版本：v%d\n", info.PeriodLabel, info.PeriodStart, info.PeriodEnd, info.Version)

	type kn struct{ id, name string }
	seen := map[string]bool{}
	var keys []kn
	for _, acc := range b.Accounts {
		for _, k := range acc.ByKey {
			if !seen[k.KeyID] {
				seen[k.KeyID] = true
				keys = append(keys, kn{k.KeyID, k.KeyName})
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].name < keys[j].name })
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s（%s）", k.name, k.id))
	}
	fmt.Fprintf(&sb, "涉及接口密钥（%d 个）：%s\n\n", len(keys), strings.Join(parts, "、"))

	for _, acc := range b.Accounts {
		fmt.Fprintf(&sb, "■ %s账户（%s）\n", acc.AccountLabel, acc.Currency)
		fmt.Fprintf(&sb, "  结算原价合计：%s %s\n", mmMoney(acc.ListTotal), acc.Currency)
		fmt.Fprintf(&sb, "  客户结算金额合计：%s %s\n", mmMoney(acc.SettleTotal), acc.Currency)
		fmt.Fprintf(&sb, "  综合折扣：%s　优惠金额：%s %s　明细行数：%d\n", acc.DiscRate, mmMoney(acc.Saved), acc.Currency, acc.Rows)
		if acc.FxRate != "" && acc.Currency != acc.SettleCurrency {
			fmt.Fprintf(&sb, "  按汇率 1 %s = %s %s 折算，折算后金额：%s %s\n", acc.Currency, acc.FxRate, acc.SettleCurrency, mmMoney(acc.Converted), acc.SettleCurrency)
		}
		if acc.AdjustRows > 0 {
			fmt.Fprintf(&sb, "  另有 %d 行调账/退款（结算原价 %s，客户结算 %s），已单独列示，不计入上述合计\n", acc.AdjustRows, mmMoney(acc.AdjustList), mmMoney(acc.AdjustSettle))
		}
		fmt.Fprintf(&sb, "  按模型折扣明细（按结算原价降序）：\n")
		for _, m := range acc.ByModel {
			fmt.Fprintf(&sb, "    - %s：%d 行，结算原价 %s，客户结算 %s，折扣 %s\n", m.Model, m.Rows, mmMoney(m.List), mmMoney(m.Settle), m.DiscRate)
		}
		if notes := mmNoteGroups(b.Lines, acc.Account); len(notes) > 0 {
			sb.WriteString("  折扣备注：\n")
			for _, n := range notes {
				models := strings.Join(n.models, "、")
				if len(n.models) > 3 {
					models = fmt.Sprintf("%s 等 %d 个模型", strings.Join(n.models[:3], "、"), len(n.models))
				}
				period := n.first
				if n.last != n.first {
					period = n.first + " ~ " + n.last
				}
				fmt.Fprintf(&sb, "    - %s：%s，%s，折扣 %s，%d 行，结算原价 %s，客户结算 %s\n",
					n.note, models, period, n.q.Trim(4), n.rows, mmMoney(n.list), mmMoney(n.settle))
			}
		}
		sb.WriteString("\n")
	}

	// 统一币种出账：各账户折算后再给一个合计，与 xlsx「按Key汇总」表的合计区同一个数。
	scope := "国内（CNY）与海外（USD）分别统计，不合并"
	if cur, list, settle, ok := mmUnifiedTotals(b.Accounts); ok {
		fmt.Fprintf(&sb, "■ 合计（折算为 %s）\n", cur)
		fmt.Fprintf(&sb, "  结算原价合计：%s %s\n", mmMoney(list), cur)
		fmt.Fprintf(&sb, "  客户结算金额合计：%s %s\n", mmMoney(settle), cur)
		fmt.Fprintf(&sb, "  综合折扣：%s\n\n", mmRate(settle, list))
		scope = fmt.Sprintf("国内与海外分别统计，按约定汇率折算为 %s 后合计", cur)
	}
	sb.WriteString("对账口径：客户结算金额 = 结算原价 × 客户折扣，按账单日期（UTC）逐行计算；合计为各行未舍入金额累加后再保留 4 位小数；" + scope + "。\n")
	return sb.String()
}

// mmUnifiedTotals 统一币种出账时，各账户折算成结算币种后的结算原价与客户结算金额合计。
// 判据与 mmUnifiedSettleCurrency 相同：多个账户、结算币种一致、至少一个账户做了折算。
// 调账 / 退款行不计入，与各账户的合计口径一致。
func mmUnifiedTotals(accounts []MMAccountSummary) (cur string, list, settle MMDec, ok bool) {
	if len(accounts) < 2 {
		return "", MMDec{}, MMDec{}, false
	}
	cur = accounts[0].SettleCurrency
	anyConv := false
	for _, acc := range accounts {
		if acc.SettleCurrency == "" || acc.SettleCurrency != cur {
			return "", MMDec{}, MMDec{}, false
		}
		if acc.Currency == acc.SettleCurrency {
			list, settle = list.Add(acc.ListTotal), settle.Add(acc.SettleTotal)
			continue
		}
		if acc.FxRate == "" {
			return "", MMDec{}, MMDec{}, false
		}
		anyConv = true
		list, settle = list.Add(acc.ListTotal.Mul(MustMMDec(acc.FxRate))), settle.Add(acc.Converted)
	}
	return cur, list, settle, anyConv
}

// mmNoteGroup 账单说明里的一条折扣备注：同一备注、同一折扣的行并成一条。
type mmNoteGroup struct {
	note        string
	q           MMDec
	models      []string
	first, last string
	rows        int
	list        MMDec
	settle      MMDec
}

// mmNoteGroups 某账户里带折扣备注的行，按「备注 + 折扣」归并，按最早日期排序。
// 模型、日期范围都取自这些行本身（快照里冻结的内容），不回头查规则。
func mmNoteGroups(lines []MMBillLine, account string) []*mmNoteGroup {
	byKey := map[string]*mmNoteGroup{}
	seenModel := map[string]bool{}
	var out []*mmNoteGroup
	for _, l := range lines {
		if l.Account != account || l.CustNote == "" {
			continue
		}
		k := l.CustNote + "\x00" + l.Q.Trim(6)
		g := byKey[k]
		if g == nil {
			g = &mmNoteGroup{note: l.CustNote, q: l.Q, first: l.BizDate, last: l.BizDate}
			byKey[k] = g
			out = append(out, g)
		}
		if !seenModel[k+"\x00"+l.Model] {
			seenModel[k+"\x00"+l.Model] = true
			g.models = append(g.models, l.Model)
		}
		if l.BizDate < g.first {
			g.first = l.BizDate
		}
		if l.BizDate > g.last {
			g.last = l.BizDate
		}
		g.rows++
		g.list, g.settle = g.list.Add(l.List), g.settle.Add(l.R)
	}
	for _, g := range out {
		sort.Strings(g.models)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].first != out[j].first {
			return out[i].first < out[j].first
		}
		return out[i].note < out[j].note
	})
	return out
}

// ---------- 回写官方账单 ----------

// MMWriteBackVals 回写到某一行的四个值。HasOff / HasCust 为 false 表示该行没有命中对应的折扣规则，回写时留空。
type MMWriteBackVals struct {
	Off     MMDec // 官方（达夫）折扣
	OffAmt  MMDec // 官方折扣金额 = J × O
	Cust    MMDec // 客户折扣
	CustAmt MMDec // 客户结算金额 = J × Q
	HasOff  bool
	HasCust bool
}

// MMWriteBackName 回写文件名：原名（价格维护版）.xlsx。
func MMWriteBackName(orig string) string {
	base := strings.TrimSuffix(orig, ".xlsx")
	base = strings.TrimSuffix(base, ".XLSX")
	return base + "（价格维护版）.xlsx"
}

// MMWriteBackOfficial 把官方折扣、官方折扣金额、客户折扣、客户结算金额四列填回原表，写到 outPath。
// 原文件不动：excelize 打开的是内存副本，另存为新文件。vals 按 账户 → 原表行号 索引。
func MMWriteBackOfficial(origPath, outPath string, vals map[string]map[int]MMWriteBackVals) error {
	f, err := excelize.OpenFile(origPath)
	if err != nil {
		return fmt.Errorf("无法打开原始账单: %w", err)
	}
	defer f.Close()

	raw := excelize.Options{RawCellValue: true}
	filled := 0
	for _, name := range f.GetSheetList() {
		if !strings.Contains(name, "日模型明细") {
			continue
		}
		account := MMAccountCN
		if strings.Contains(name, "海外") {
			account = MMAccountOS
		}
		perRow := vals[account]
		if len(perRow) == 0 {
			continue
		}
		rows, err := f.GetRows(name, raw)
		if err != nil {
			return err
		}
		hi := mmFindHeader(rows)
		if hi < 0 {
			return fmt.Errorf("sheet「%s」找不到表头行", name)
		}
		cols := mmMapColumns(rows[hi])
		next := len(rows[hi])
		target := map[string]int{}
		for _, fld := range []struct{ key, title string }{
			{"off_rate", "达夫总给的折扣"}, {"off_amt", "达夫总折扣对应金额"}, {"cust_rate", "客户折扣"}, {"cust_amt", "客户结算金额"},
		} {
			if i, ok := cols[fld.key]; ok {
				target[fld.key] = i + 1
				continue
			}
			next++
			target[fld.key] = next
			c, _ := excelize.CoordinatesToCellName(next, hi+1)
			if err := f.SetCellStr(name, c, fld.title); err != nil {
				return err
			}
		}
		for srcRow, v := range perRow {
			// 没有命中规则的折扣不写 1.0（那等于悄悄按原价记账），而是清空单元格——
			// 原表里若有人工旧值，也不能留着冒充这次的结果。
			set := func(field string, d MMDec, ok bool) error {
				c, _ := excelize.CoordinatesToCellName(target[field], srcRow)
				if !ok {
					return f.SetCellStr(name, c, "")
				}
				return f.SetCellValue(name, c, d.Float64())
			}
			if err := set("off_rate", v.Off, v.HasOff); err != nil {
				return err
			}
			if err := set("off_amt", v.OffAmt.Round(6), v.HasOff); err != nil {
				return err
			}
			if err := set("cust_rate", v.Cust, v.HasCust); err != nil {
				return err
			}
			if err := set("cust_amt", v.CustAmt.Round(6), v.HasCust); err != nil {
				return err
			}
			filled++
		}
	}
	if filled == 0 {
		return fmt.Errorf("没有可回写的明细行")
	}
	return f.SaveAs(outPath)
}
