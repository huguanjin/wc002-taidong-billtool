package billing

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// MiniMax 官方账单解析：纯函数，不碰数据库，便于单测。
//
// 官方账单的版式会变（多一列、少一列、人工补折扣列），所以：
//   - 表头行不写死行号，扫描前 mmHeaderScanRows 行，找同时含「Key ID」与「结算原价」的那一行；
//   - 列按「列名」映射，不写死列号；
//   - 只解析「日模型明细」类 sheet——「分Key」汇总页也含这两个列名，但那是公式汇总，不是明细。

const mmHeaderScanRows = 15

const (
	MMAccountCN = "cn"
	MMAccountOS = "os"
)

// MMAccountLabel 账户的中文名，客户账单里叫「消费账号」。
func MMAccountLabel(account string) string {
	switch account {
	case MMAccountCN:
		return "国内"
	case MMAccountOS:
		return "海外"
	}
	return account
}

// MMRawLine 账单里的一行。
type MMRawLine struct {
	SrcRow  int // 原表中的行号（1 起），回写官方账单时靠它定位
	BizDate string
	KeyID   string
	KeyName string
	Method  string
	Model   string
	InQty   MMDec
	OutQty  MMDec
	Total   MMDec
	List    MMDec // 结算原价
	Disc    MMDec // 折后金额
	Rate    MMDec // 折扣率（官方账单自带）
	Voucher MMDec // 已抵扣代金券
	Net     MMDec // 券后消耗
	// 人工补全版里已填写的折扣，仅作对账参照，计算引擎不使用。
	ManualOff  *MMDec
	ManualCust *MMDec
	// 账户级调账行（见 mmIsAcctAdjust）：不属于任何 Key，KeyID 为空。
	AcctAdjust bool
}

// MMParsedSheet 一个明细 sheet 的解析结果。
type MMParsedSheet struct {
	SheetName     string
	Account       string
	Currency      string
	PeriodStart   string // YYYY-MM-DD，解析不到为空，由用户确认
	PeriodEnd     string
	PeriodSource  string // sheet / filename / ""
	HeaderRow     int
	Rows          []MMRawLine
	ListTotal     MMDec  // 行内结算原价合计
	OverviewTotal *MMDec // 总览页里的结算原价（有缓存值才有）
	OverviewKeys  int    // 总览页里的 Key 数，0 表示没读到
	KeyCount      int    // 业务 Key 数（不含账户级调账）
	ModelCount    int
	Warnings      []string
	// 账户级调账：行数、结算原价合计、券后消耗合计（都已含在 Rows / ListTotal 里）。
	AcctAdjustRows int
	AcctAdjustList MMDec
	AcctAdjustNet  MMDec
	// 统计口径不是「计入」的行（如「白名单排除」）：官方自己的汇总也不算它们，不导入。
	ExcludedRows int
	ExcludedList MMDec
}

// MMParsedFile 一个文件的解析结果。
type MMParsedFile struct {
	FileName string
	FileHash string
	Sheets   []MMParsedSheet
}

var (
	mmDateRangeRe = regexp.MustCompile(`(\d{4})[-/.年](\d{1,2})[-/.月](\d{1,2})日?\s*(?:至|到|~|～|—|–|-)\s*(\d{4})[-/.年](\d{1,2})[-/.月](\d{1,2})日?`)
	mmMonthRe     = regexp.MustCompile(`(\d{4})\s*年\s*(\d{1,2})\s*月`)
	mmMonthDashRe = regexp.MustCompile(`(\d{4})[-_.](\d{2})(?:[^\d]|$)`)
	mmKeyDigitsRe = regexp.MustCompile(`^\d+$`)
	mmKeyPrefixRe = regexp.MustCompile(`(?i)^\s*id\s*[:：]\s*`)
	mmCurrencyRe  = regexp.MustCompile(`(?i)币种\s*[:：]?\s*(CNY|USD|RMB)`)
)

// 列名别名（已归一化：小写、去空白与下划线）。
var mmColumnAliases = map[string][]string{
	"date":      {"日期", "账单归属日期", "日期(utc)", "date"},
	"key_id":    {"keyid", "接口密钥id", "密钥id"},
	"key_name":  {"key名称", "接口密钥名称", "密钥名称", "keyname"},
	"method":    {"接口method", "接口", "method"},
	"model":     {"模型model", "模型", "model"},
	"in":        {"输入用量"},
	"out":       {"输出用量"},
	"total":     {"总用量"},
	"list":      {"结算原价"},
	"disc":      {"折后金额"},
	"rate":      {"折扣率"},
	"voucher":   {"已抵扣代金券", "代金券抵扣"},
	"net":       {"券后消耗"},
	"off_rate":  {"达夫总给的折扣", "官方折扣", "达夫折扣"},
	"off_amt":   {"达夫总折扣对应金额", "官方折扣金额"},
	"cust_rate": {"客户折扣"},
	"cust_amt":  {"客户结算金额"},
	"scope":     {"统计口径"},
}

func mmNormHeader(s string) string {
	s = strings.ToLower(s)
	for _, r := range []string{" ", "\t", "\n", "\r", "_", "\u00a0"} {
		s = strings.ReplaceAll(s, r, "")
	}
	return strings.NewReplacer("（", "(", "）", ")").Replace(s)
}

// mmMapColumns 把表头行映射成 字段→列下标。
func mmMapColumns(header []string) map[string]int {
	cols := map[string]int{}
	for field, aliases := range mmColumnAliases {
		for i, h := range header {
			n := mmNormHeader(h)
			if n == "" {
				continue
			}
			for _, a := range aliases {
				if n == mmNormHeader(a) {
					if _, dup := cols[field]; !dup {
						cols[field] = i
					}
				}
			}
		}
	}
	return cols
}

// mmFindHeader 扫描前 mmHeaderScanRows 行，返回同时含「Key ID」与「结算原价」的行号（0 起）。
func mmFindHeader(rows [][]string) int {
	limit := mmHeaderScanRows
	if len(rows) < limit {
		limit = len(rows)
	}
	for i := 0; i < limit; i++ {
		hasKey, hasList := false, false
		for _, c := range rows[i] {
			switch mmNormHeader(c) {
			case "keyid", "接口密钥id":
				hasKey = true
			case "结算原价":
				hasList = true
			}
		}
		if hasKey && hasList {
			return i
		}
	}
	return -1
}

// NormalizeMMKeyID 去掉官方账单里的「ID:」前缀，返回纯数字字符串。
// Key ID 是 19 位数字，绝不能经过数值类型：float 只有约 15~17 位有效数字，会让两条 Key 串号。
func NormalizeMMKeyID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = mmKeyPrefixRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("Key ID 为空")
	}
	if strings.ContainsAny(s, "eE.") && !mmKeyDigitsRe.MatchString(s) {
		return "", fmt.Errorf("Key ID「%s」疑似被存成了数值（科学计数法），精度已丢失，请用官方原始导出文件", raw)
	}
	return s, nil
}

func mmParseDate(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("日期为空")
	}
	// 账单给的日期（UTC）直接当业务日期，不做时区换算：只取日期部分。
	if len(s) >= 10 {
		head := strings.NewReplacer("/", "-", ".", "-").Replace(s[:10])
		if t, err := time.Parse("2006-01-02", head); err == nil {
			return t.Format("2006-01-02"), nil
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 20000 && f < 80000 {
		t, err := excelize.ExcelDateToTime(f, false)
		if err == nil {
			return t.Format("2006-01-02"), nil
		}
	}
	return "", fmt.Errorf("无法识别日期「%s」", raw)
}

func mmCell(row []string, cols map[string]int, field string) string {
	i, ok := cols[field]
	if !ok || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

func mmDecCell(row []string, cols map[string]int, field string) (MMDec, bool, error) {
	s := mmCell(row, cols, field)
	if s == "" {
		return MMDec{}, false, nil
	}
	d, err := ParseMMDec(s)
	if err != nil {
		return MMDec{}, false, err
	}
	return d, true, nil
}

func mmDateOf(y, m, d string) string {
	yi, _ := strconv.Atoi(y)
	mi, _ := strconv.Atoi(m)
	di, _ := strconv.Atoi(d)
	t := time.Date(yi, time.Month(mi), di, 0, 0, 0, 0, time.UTC)
	if t.Year() != yi || int(t.Month()) != mi || t.Day() != di {
		return ""
	}
	return t.Format("2006-01-02")
}

// MMMonthRange 返回 YYYY-MM 的首尾日期。
func MMMonthRange(year, month int) (string, string) {
	first := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1)
	return first.Format("2006-01-02"), last.Format("2006-01-02")
}

// mmFindPeriodInText 在一段文字里找「2026-11-01 至 2026-11-30」。
func mmFindPeriodInText(text string) (string, string, bool) {
	m := mmDateRangeRe.FindStringSubmatch(text)
	if m == nil {
		return "", "", false
	}
	s, e := mmDateOf(m[1], m[2], m[3]), mmDateOf(m[4], m[5], m[6])
	if s == "" || e == "" || s > e {
		return "", "", false
	}
	return s, e, true
}

// mmPeriodFromFilename 从文件名里找账期：先找日期区间，再找「2026年11月」。
// 找不到就返回空，让用户确认——账期是记账依据，不猜。
func mmPeriodFromFilename(name string) (string, string, bool) {
	if s, e, ok := mmFindPeriodInText(name); ok {
		return s, e, true
	}
	if m := mmMonthRe.FindStringSubmatch(name); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo >= 1 && mo <= 12 {
			s, e := MMMonthRange(y, mo)
			return s, e, true
		}
	}
	if m := mmMonthDashRe.FindStringSubmatch(name); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo >= 1 && mo <= 12 {
			s, e := MMMonthRange(y, mo)
			return s, e, true
		}
	}
	return "", "", false
}

// ParseMMBill 解析一份官方账单（字节内容）。fileName 只用于回退解析账期。
func ParseMMBill(data []byte, fileName string) (*MMParsedFile, error) {
	sum := sha256.Sum256(data)
	out := &MMParsedFile{FileName: fileName, FileHash: hex.EncodeToString(sum[:])}

	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("无法打开 xlsx: %w", err)
	}
	defer f.Close()

	raw := excelize.Options{RawCellValue: true}
	overview := mmReadOverview(f, raw)

	for _, name := range f.GetSheetList() {
		if !strings.Contains(name, "日模型明细") {
			continue
		}
		account := ""
		switch {
		case strings.Contains(name, "国内"):
			account = MMAccountCN
		case strings.Contains(name, "海外"):
			account = MMAccountOS
		default:
			continue
		}
		rows, err := f.GetRows(name, raw)
		if err != nil {
			return nil, fmt.Errorf("读取 sheet「%s」失败: %w", name, err)
		}
		sh, err := mmParseDetailSheet(name, account, rows, fileName)
		if err != nil {
			return nil, err
		}
		if ov, ok := overview[account]; ok {
			if ov.total != nil {
				sh.OverviewTotal = ov.total
				diff := sh.ListTotal.Sub(*ov.total).Abs()
				if diff.Cmp(MustMMDec("0.01")) > 0 {
					sh.Warnings = append(sh.Warnings, fmt.Sprintf("明细行合计 %s 与总览页结算原价 %s 不一致（差 %s），请核对文件是否完整",
						sh.ListTotal.Fixed(4), ov.total.Fixed(4), diff.Fixed(4)))
				}
			}
			if ov.keys > 0 {
				sh.OverviewKeys = ov.keys
				if ov.keys != sh.KeyCount {
					sh.Warnings = append(sh.Warnings, fmt.Sprintf("明细里有 %d 个 Key，总览页写的是 %d 个", sh.KeyCount, ov.keys))
				}
			}
			if sh.PeriodStart == "" && ov.periodStart != "" {
				sh.PeriodStart, sh.PeriodEnd, sh.PeriodSource = ov.periodStart, ov.periodEnd, "sheet"
			}
		}
		if sh.PeriodStart == "" {
			if s, e, ok := mmPeriodFromFilename(fileName); ok {
				sh.PeriodStart, sh.PeriodEnd, sh.PeriodSource = s, e, "filename"
			}
		}
		out.Sheets = append(out.Sheets, *sh)
	}
	if len(out.Sheets) == 0 {
		return nil, fmt.Errorf("没有识别到「国内日模型明细 / 海外日模型明细」sheet，请确认这是官方的分 Key 消耗账单")
	}
	return out, nil
}

type mmOverviewInfo struct {
	total       *MMDec
	keys        int
	periodStart string
	periodEnd   string
}

// mmReadOverview 读「总览」页：账期说明、每个账户的结算原价与 Key 数。读不到不报错。
func mmReadOverview(f *excelize.File, raw excelize.Options) map[string]mmOverviewInfo {
	out := map[string]mmOverviewInfo{}
	var ps, pe string
	for _, name := range f.GetSheetList() {
		if !strings.Contains(name, "总览") {
			continue
		}
		rows, err := f.GetRows(name, raw)
		if err != nil {
			return out
		}
		var overviewCols map[string]int
		for _, row := range rows {
			joined := strings.Join(row, " ")
			if ps == "" {
				if s, e, ok := mmFindPeriodInText(joined); ok {
					ps, pe = s, e
				}
			}
			cols := map[string]int{}
			for i, c := range row {
				switch mmNormHeader(c) {
				case "账户":
					cols["acc"] = i
				case "结算原价":
					cols["list"] = i
				case "key数":
					cols["keys"] = i
				}
			}
			if _, ok := cols["acc"]; ok {
				// 「账户」打头的是一张表的表头。只有带「结算原价」列的才是账单汇总表；
				// 总览页下面可能还有别的表（如「10月原账券后 / 已发后成本…」的返券归属表），首列同样是账户、
				// 同样有「国内 / 海外」两行——绝不能沿用上一张表的列位置去读它，否则会把别的金额当成结算原价。
				if _, hasList := cols["list"]; hasList {
					overviewCols = cols
				} else {
					overviewCols = nil
				}
				continue
			}
			if overviewCols == nil {
				continue
			}
			if overviewCols["acc"] >= len(row) {
				continue
			}
			acc := ""
			switch strings.TrimSpace(row[overviewCols["acc"]]) {
			case "国内":
				acc = MMAccountCN
			case "海外":
				acc = MMAccountOS
			default:
				continue
			}
			if _, seen := out[acc]; seen {
				continue // 每个账户只认第一次出现的那一行
			}
			info := mmOverviewInfo{}
			if i, ok := overviewCols["list"]; ok && i < len(row) {
				if d, err := ParseMMDec(row[i]); err == nil {
					info.total = &d
				}
			}
			if i, ok := overviewCols["keys"]; ok && i < len(row) {
				if n, err := strconv.Atoi(strings.TrimSpace(row[i])); err == nil {
					info.keys = n
				}
			}
			out[acc] = info
		}
	}
	if ps != "" {
		for acc, info := range out {
			info.periodStart, info.periodEnd = ps, pe
			out[acc] = info
		}
		for _, acc := range []string{MMAccountCN, MMAccountOS} {
			if _, ok := out[acc]; !ok {
				out[acc] = mmOverviewInfo{periodStart: ps, periodEnd: pe}
			}
		}
	}
	return out
}

func mmParseDetailSheet(sheet, account string, rows [][]string, fileName string) (*MMParsedSheet, error) {
	hi := mmFindHeader(rows)
	if hi < 0 {
		return nil, fmt.Errorf("sheet「%s」前 %d 行内没找到同时含「Key ID」和「结算原价」的表头行", sheet, mmHeaderScanRows)
	}
	cols := mmMapColumns(rows[hi])
	for _, req := range []struct{ field, label string }{
		{"date", "日期"}, {"key_id", "Key ID"}, {"model", "模型"}, {"list", "结算原价"},
	} {
		if _, ok := cols[req.field]; !ok {
			return nil, fmt.Errorf("sheet「%s」缺少必需列「%s」", sheet, req.label)
		}
	}

	sh := &MMParsedSheet{SheetName: sheet, Account: account, HeaderRow: hi + 1}
	switch account {
	case MMAccountCN:
		sh.Currency = "CNY"
	default:
		sh.Currency = "USD"
	}
	// 表头上方的说明行：账期、币种。
	for i := 0; i < hi; i++ {
		text := strings.Join(rows[i], " ")
		if sh.PeriodStart == "" {
			if s, e, ok := mmFindPeriodInText(text); ok {
				sh.PeriodStart, sh.PeriodEnd, sh.PeriodSource = s, e, "sheet"
			}
		}
		if m := mmCurrencyRe.FindStringSubmatch(text); m != nil {
			c := strings.ToUpper(m[1])
			if c == "RMB" {
				c = "CNY"
			}
			sh.Currency = c
		}
	}

	keys := map[string]bool{}
	models := map[string]bool{}
	excluded := map[string]int{}
	for ri := hi + 1; ri < len(rows); ri++ {
		row := rows[ri]
		if mmBlankRow(row) {
			continue
		}
		rowNo := ri + 1
		wrap := func(err error) error { return fmt.Errorf("sheet「%s」第 %d 行: %w", sheet, rowNo, err) }

		keyRaw := mmCell(row, cols, "key_id")
		dateRaw := mmCell(row, cols, "date")
		if keyRaw == "" && dateRaw == "" {
			continue // 尾部合计行之类
		}
		date, err := mmParseDate(dateRaw)
		if err != nil {
			return nil, wrap(err)
		}
		keyName := mmCell(row, cols, "key_name")
		acctAdjust := mmIsAcctAdjust(keyRaw, keyName)
		keyID := ""
		if !acctAdjust {
			if keyID, err = NormalizeMMKeyID(keyRaw); err != nil {
				return nil, wrap(err)
			}
		}
		model := mmCell(row, cols, "model")
		if model == "" {
			return nil, wrap(fmt.Errorf("模型为空"))
		}
		line := MMRawLine{
			SrcRow: rowNo, BizDate: date, KeyID: keyID, AcctAdjust: acctAdjust,
			KeyName: keyName, Method: mmCell(row, cols, "method"), Model: model,
		}
		for _, fld := range []struct {
			name string
			dst  *MMDec
			req  bool
		}{
			{"in", &line.InQty, false}, {"out", &line.OutQty, false}, {"total", &line.Total, false},
			{"list", &line.List, true}, {"disc", &line.Disc, false}, {"rate", &line.Rate, false},
			{"voucher", &line.Voucher, false}, {"net", &line.Net, false},
		} {
			d, ok, err := mmDecCell(row, cols, fld.name)
			if err != nil {
				return nil, wrap(fmt.Errorf("列「%s」: %w", fld.name, err))
			}
			if !ok && fld.req {
				return nil, wrap(fmt.Errorf("结算原价为空"))
			}
			*fld.dst = d
		}
		if d, ok, err := mmDecCell(row, cols, "off_rate"); err != nil {
			return nil, wrap(err)
		} else if ok {
			line.ManualOff = &d
		}
		if d, ok, err := mmDecCell(row, cols, "cust_rate"); err != nil {
			return nil, wrap(err)
		} else if ok {
			line.ManualCust = &d
		}

		if scope := mmCell(row, cols, "scope"); scope != "" && scope != "计入" {
			sh.ExcludedRows++
			sh.ExcludedList = sh.ExcludedList.Add(line.List)
			excluded[scope]++
			continue
		}
		sh.Rows = append(sh.Rows, line)
		sh.ListTotal = sh.ListTotal.Add(line.List)
		if acctAdjust {
			sh.AcctAdjustRows++
			sh.AcctAdjustList = sh.AcctAdjustList.Add(line.List)
			sh.AcctAdjustNet = sh.AcctAdjustNet.Add(line.Net)
			continue
		}
		keys[keyID] = true
		models[model] = true
	}
	if sh.ExcludedRows > 0 {
		var parts []string
		for k, n := range excluded {
			parts = append(parts, fmt.Sprintf("%s %d 行", k, n))
		}
		sort.Strings(parts)
		sh.Warnings = append(sh.Warnings, fmt.Sprintf("有 %d 行的「统计口径」不是「计入」（%s，结算原价合计 %s），官方汇总不计这些行，系统也不导入",
			sh.ExcludedRows, strings.Join(parts, "、"), sh.ExcludedList.Fixed(4)))
	}
	if len(sh.Rows) == 0 {
		return nil, fmt.Errorf("sheet「%s」没有任何明细行", sheet)
	}
	sh.KeyCount, sh.ModelCount = len(keys), len(models)

	if sh.PeriodStart != "" {
		out := 0
		for _, r := range sh.Rows {
			if r.BizDate < sh.PeriodStart || r.BizDate > sh.PeriodEnd {
				out++
			}
		}
		if out > 0 {
			sh.Warnings = append(sh.Warnings, fmt.Sprintf("有 %d 行日期落在账期 %s ~ %s 之外", out, sh.PeriodStart, sh.PeriodEnd))
		}
	}
	return sh, nil
}

func mmBlankRow(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// MMFlagAcctAdjust 账户级调账行的标记。
const MMFlagAcctAdjust = "acct_adjust"

// mmIsAcctAdjust 判断是不是「账户级调账」行。
//
// 官方按月给的账单里，上游折扣常常没到位（折扣率写着 1，券后 = 原价），官方会在明细末尾补一行负数来冲抵：
// 国内的接口 / 模型写「账单调整」，海外写「manual_refund」，Key ID 一栏是「未归属」，Key 名称是「账户级调账」。
// 它是整个账户的调整，不属于任何 Key，也不是一个模型——不能进 Key / 模型主数据，更不能进任何客户的账单。
// 有真实 Key ID（纯数字）的行一律按 Key 的消费处理，哪怕名称里带「调账」。
func mmIsAcctAdjust(keyRaw, keyName string) bool {
	k := strings.TrimSpace(mmKeyPrefixRe.ReplaceAllString(strings.TrimSpace(keyRaw), ""))
	if mmKeyDigitsRe.MatchString(k) {
		return false
	}
	return k == "未归属" || strings.Contains(keyName, "账户级调")
}

// mmLineFlagOf 一行的类型：没有 Key 的是账户级调账，其余按金额判断。
func mmLineFlagOf(keyID string, list MMDec) string {
	if keyID == "" {
		return MMFlagAcctAdjust
	}
	return MMLineFlag(list)
}

// MMLineFlag 行类型：负数视为调账/退款，零金额单独标记。
func MMLineFlag(list MMDec) string {
	switch list.Sign() {
	case -1:
		return "adjust"
	case 0:
		return "zero"
	}
	return "normal"
}
