package billing

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/xuri/excelize/v2"
)

// 客户账单导出（xlsx + 说明文本）与官方账单回写。
//
// 客户版明细只有 12 列，不含任何成本口径；导出前对生成的文件做一次敏感字段扫描，命中即阻断。

// 客户版明细列（不含任何成本口径）。
var mmCustomerColumns = []string{
	"账单归属日期", "接口密钥ID", "接口密钥名称", "消费账号", "接口", "模型",
	"输入用量", "输出用量", "总用量", "结算原价", "客户折扣", "客户结算金额",
}

// 客户版里绝不能出现的字样（官方折扣、成本、毛利、内部备注等）。
var mmSensitiveWords = []string{
	"折后金额", "折扣率", "代金券", "券后", "官方", "达夫", "毛利", "成本", "内部备注", "永久5折", "永久 5 折", "补差",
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

// MMBuildCustomerWorkbook 生成客户版 xlsx：按Key汇总 / 国内明细 / 海外明细（按客户实际涉及的账户生成）。
func MMBuildCustomerWorkbook(b *MMIssuedBatch) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()

	moneyStyle, err := f.NewStyle(&excelize.Style{CustomNumFmt: strPtr("#,##0.0000")})
	if err != nil {
		return nil, err
	}
	rateStyle, err := f.NewStyle(&excelize.Style{CustomNumFmt: strPtr("0.0000")})
	if err != nil {
		return nil, err
	}
	boldStyle, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		return nil, err
	}
	boldMoney, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, CustomNumFmt: strPtr("#,##0.0000")})
	if err != nil {
		return nil, err
	}

	const sumSheet = "按Key汇总"
	if _, err := f.NewSheet(sumSheet); err != nil {
		return nil, err
	}
	_ = f.DeleteSheet("Sheet1")

	conv := b.Info.FxRate != ""
	fx := MMDec{}
	if conv {
		fx = MustMMDec(b.Info.FxRate)
	}

	cell := func(col, row int) string { n, _ := excelize.CoordinatesToCellName(col, row); return n }
	setRow := func(sheet string, row int, vals []interface{}, style int) error {
		for i, v := range vals {
			c := cell(i+1, row)
			if s, ok := v.(string); ok {
				if err := f.SetCellStr(sheet, c, s); err != nil {
					return err
				}
				continue
			}
			if err := f.SetCellValue(sheet, c, v); err != nil {
				return err
			}
		}
		if style != 0 {
			return f.SetCellStyle(sheet, cell(1, row), cell(len(vals), row), style)
		}
		return nil
	}

	// --- 按Key汇总 ---
	hdr := []interface{}{"接口密钥ID", "接口密钥名称", "消费账号", "币种", "明细行数", "结算原价", "综合折扣", "客户结算金额"}
	if conv {
		hdr = append(hdr, "汇率", "折算后金额")
	}
	if err := setRow(sumSheet, 1, hdr, boldStyle); err != nil {
		return nil, err
	}
	row := 2
	for _, acc := range b.Accounts {
		for _, k := range acc.ByKey {
			vals := []interface{}{k.KeyID, k.KeyName, acc.AccountLabel, acc.Currency, k.Rows,
				k.List.Round(6).Float64(), mmRateFloat(k.Settle, k.List), k.Settle.Round(6).Float64()}
			if conv && acc.Currency != acc.SettleCurrency {
				vals = append(vals, fx.Float64(), k.Settle.Mul(fx).Round(6).Float64())
			} else if conv {
				vals = append(vals, "", "")
			}
			if err := setRow(sumSheet, row, vals, 0); err != nil {
				return nil, err
			}
			_ = f.SetCellStyle(sumSheet, cell(6, row), cell(6, row), moneyStyle)
			_ = f.SetCellStyle(sumSheet, cell(7, row), cell(7, row), rateStyle)
			_ = f.SetCellStyle(sumSheet, cell(8, row), cell(8, row), moneyStyle)
			row++
		}
		// 合计用未舍入值累加后再舍入。
		vals := []interface{}{fmt.Sprintf("合计（%s %s）", acc.AccountLabel, acc.Currency), "", acc.AccountLabel, acc.Currency, acc.Rows,
			acc.ListTotal.Round(4).Float64(), mmRateFloat(acc.SettleTotal, acc.ListTotal), acc.SettleTotal.Round(4).Float64()}
		if conv && acc.Currency != acc.SettleCurrency {
			vals = append(vals, fx.Float64(), acc.Converted.Round(4).Float64())
		} else if conv {
			vals = append(vals, "", "")
		}
		if err := setRow(sumSheet, row, vals, boldStyle); err != nil {
			return nil, err
		}
		_ = f.SetCellStyle(sumSheet, cell(6, row), cell(6, row), boldMoney)
		_ = f.SetCellStyle(sumSheet, cell(8, row), cell(8, row), boldMoney)
		row += 2
	}
	_ = f.SetColWidth(sumSheet, "A", "A", 24)
	_ = f.SetColWidth(sumSheet, "B", "B", 26)
	_ = f.SetColWidth(sumSheet, "F", "J", 18)

	// --- 各账户明细 ---
	for _, acc := range b.Accounts {
		sheet := acc.AccountLabel + "明细"
		if _, err := f.NewSheet(sheet); err != nil {
			return nil, err
		}
		hdr := make([]interface{}, 0, len(mmCustomerColumns)+2)
		for _, c := range mmCustomerColumns {
			hdr = append(hdr, c)
		}
		convAcc := conv && acc.Currency != acc.SettleCurrency
		if convAcc {
			hdr = append(hdr, "汇率", "折算后金额")
		}
		if err := setRow(sheet, 1, hdr, boldStyle); err != nil {
			return nil, err
		}
		var normal, adjust []MMBillLine
		for _, l := range b.Lines {
			if l.Account != acc.Account {
				continue
			}
			if l.Flag == "adjust" {
				adjust = append(adjust, l)
			} else {
				normal = append(normal, l)
			}
		}
		write := func(r int, l MMBillLine) error {
			vals := []interface{}{l.BizDate, l.KeyID, l.KeyDisplay, acc.AccountLabel, l.Method, l.Model,
				l.InQty.Float64(), l.OutQty.Float64(), l.TotalQty.Float64(),
				l.List.Round(6).Float64(), l.Q.Float64(), l.R.Round(6).Float64()}
			if convAcc {
				vals = append(vals, fx.Float64(), l.R.Mul(fx).Round(6).Float64())
			}
			if err := setRow(sheet, r, vals, 0); err != nil {
				return err
			}
			_ = f.SetCellStyle(sheet, cell(10, r), cell(10, r), moneyStyle)
			_ = f.SetCellStyle(sheet, cell(11, r), cell(11, r), rateStyle)
			_ = f.SetCellStyle(sheet, cell(12, r), cell(12, r), moneyStyle)
			if convAcc {
				_ = f.SetCellStyle(sheet, cell(14, r), cell(14, r), moneyStyle)
			}
			return nil
		}
		r := 2
		for _, l := range normal {
			if err := write(r, l); err != nil {
				return nil, err
			}
			r++
		}
		tot := []interface{}{"合计", "", "", acc.AccountLabel, "", "", "", "", "",
			acc.ListTotal.Round(4).Float64(), mmRateFloat(acc.SettleTotal, acc.ListTotal), acc.SettleTotal.Round(4).Float64()}
		if convAcc {
			tot = append(tot, fx.Float64(), acc.Converted.Round(4).Float64())
		}
		if err := setRow(sheet, r, tot, boldStyle); err != nil {
			return nil, err
		}
		_ = f.SetCellStyle(sheet, cell(10, r), cell(10, r), boldMoney)
		_ = f.SetCellStyle(sheet, cell(12, r), cell(12, r), boldMoney)
		r += 2
		if len(adjust) > 0 {
			if err := setRow(sheet, r, []interface{}{"调账 / 退款（单独列示，不计入上方合计）"}, boldStyle); err != nil {
				return nil, err
			}
			r++
			for _, l := range adjust {
				if err := write(r, l); err != nil {
					return nil, err
				}
				r++
			}
			if err := setRow(sheet, r, []interface{}{"调账小计", "", "", acc.AccountLabel, "", "", "", "", "",
				acc.AdjustList.Round(4).Float64(), "", acc.AdjustSettle.Round(4).Float64()}, boldStyle); err != nil {
				return nil, err
			}
		}
		_ = f.SetColWidth(sheet, "A", "A", 14)
		_ = f.SetColWidth(sheet, "B", "B", 24)
		_ = f.SetColWidth(sheet, "C", "C", 22)
		_ = f.SetColWidth(sheet, "E", "F", 24)
		_ = f.SetColWidth(sheet, "G", "L", 16)
		_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	}
	f.SetActiveSheet(0)

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, fmt.Errorf("生成 xlsx 失败: %w", err)
	}
	// 对生成的文件本身再扫一遍：不信任构造过程，只信任最终产物。
	if hits, err := mmScanWorkbook(buf.Bytes()); err != nil {
		return nil, err
	} else if len(hits) > 0 {
		return nil, fmt.Errorf("客户账单含敏感字段，已阻断导出：%s", strings.Join(hits, "；"))
	}
	return buf.Bytes(), nil
}

func mmRateFloat(num, den MMDec) float64 {
	q, ok := num.Quo(den)
	if !ok {
		return 0
	}
	return q.Round(6).Float64()
}

// mmScanWorkbook 扫描整本 xlsx 的所有文本单元格（接口密钥名称列是客户自己的命名，不在扫描范围内）。
func mmScanWorkbook(data []byte) ([]string, error) {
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
		skipCol := -1
		for ri, row := range rows {
			if ri == 0 {
				for ci, c := range row {
					if c == "接口密钥名称" {
						skipCol = ci
					}
				}
			}
			for ci, c := range row {
				if ci == skipCol && ri > 0 {
					continue
				}
				for _, w := range MMScanSensitive(c) {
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
		sb.WriteString("\n")
	}
	sb.WriteString("对账口径：客户结算金额 = 结算原价 × 客户折扣，按账单日期（UTC）逐行计算；合计为各行未舍入金额累加后再保留 4 位小数；国内（CNY）与海外（USD）分别统计，不合并。\n")
	return sb.String()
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
