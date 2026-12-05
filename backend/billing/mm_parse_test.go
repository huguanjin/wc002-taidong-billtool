package billing

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestMMDecExactArithmetic(t *testing.T) {
	// float64 下 0.1+0.2 != 0.3；定点数必须精确。
	assert.True(t, MustMMDec("0.1").Add(MustMMDec("0.2")).Equal(MustMMDec("0.3")))
	assert.Equal(t, "0.3000", MustMMDec("0.1").Add(MustMMDec("0.2")).Fixed(4))
	// 四舍五入远离零
	assert.Equal(t, "0.0001", MustMMDec("0.00005").Fixed(4))
	assert.Equal(t, "-0.0001", MustMMDec("-0.00005").Fixed(4))
	assert.Equal(t, "0.0000", MustMMDec("-0.00004").Fixed(4))
	assert.Equal(t, "12.5", MustMMDec("12.500000").Trim(6))
	assert.Equal(t, "3", MustMMDec("3.0").Trim(6))
}

func TestMMDecSumUsesUnroundedValues(t *testing.T) {
	// 三行各 0.00005：逐行 round(4) 后每行 0.0001，求和 0.0003；
	// 先累加未舍入值 0.00015 再舍入才是 0.0002。
	rows := []MMDec{MustMMDec("0.00005"), MustMMDec("0.00005"), MustMMDec("0.00005")}
	rowRounded := MMDec{}
	for _, r := range rows {
		rowRounded = rowRounded.Add(r.Round(4))
	}
	assert.Equal(t, "0.0003", rowRounded.Fixed(4))
	assert.Equal(t, "0.0002", mmSum(rows...).Fixed(4))
}

func TestMMDecScanAndValueRoundTrip(t *testing.T) {
	var d MMDec
	require.NoError(t, d.Scan("221871.570800"))
	v, err := d.Value()
	require.NoError(t, err)
	assert.Equal(t, "221871.570800", v)
}

func TestNormalizeMMKeyIDKeepsAll19Digits(t *testing.T) {
	// 这两个 ID 转成 float64 后会相等（串号）。
	a, err := NormalizeMMKeyID("ID:2065349946021781603")
	require.NoError(t, err)
	b, err := NormalizeMMKeyID("ID:2065349946021781604")
	require.NoError(t, err)
	assert.Equal(t, "2065349946021781603", a)
	assert.NotEqual(t, a, b)

	_, err = NormalizeMMKeyID("2.0653499460217816e+18")
	assert.Error(t, err)
}

func TestMMFindPeriod(t *testing.T) {
	s, e, ok := mmFindPeriodInText("GID 1，币种 CNY，账期 2026-11-01 至 2026-11-30。")
	assert.True(t, ok)
	assert.Equal(t, "2026-11-01", s)
	assert.Equal(t, "2026-11-30", e)

	s, e, ok = mmPeriodFromFilename("网川云_2026年11月_国内海外分Key消耗.xlsx")
	assert.True(t, ok)
	assert.Equal(t, "2026-11-01", s)
	assert.Equal(t, "2026-11-30", e)

	_, _, ok = mmPeriodFromFilename("账单.xlsx")
	assert.False(t, ok, "解析不到账期时不能猜")
}

// 构造一份「表头不在固定行、列顺序被打乱、Key ID 是字符串」的账单。
func buildSyntheticMMBill(t *testing.T) []byte {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()
	name := "海外日模型明细"
	_, err := f.NewSheet(name)
	require.NoError(t, err)
	_ = f.DeleteSheet("Sheet1")

	rows := [][]interface{}{
		{"标题"},
		{"说明：币种 USD，账期 2026-11-01 至 2026-11-30。"},
		{},
		{"结算原价", "日期", "模型 model", "Key ID", "Key 名称", "接口 method", "输入用量", "输出用量", "总用量"},
		{"1.5000", "2026-11-03T00:00:00.000Z", "MiniMax-M2.7", "ID:2065349946021781603", "A", "chatcompletion-v2", 10, 5, 15},
		{"2", "2026-11-03T00:00:00.000Z", "MiniMax-M2.7", "ID:2065349946021781604", "B", "chatcompletion-v2", 1, 1, 2},
		{"-0.5", "2026-11-04T00:00:00.000Z", "MiniMax-M2.7", "ID:2065349946021781604", "B", "adjust", 0, 0, 0},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		require.NoError(t, f.SetSheetRow(name, cell, &r))
	}
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	return buf.Bytes()
}

func TestParseMMBillAdaptsHeaderAndKeepsKeyStrings(t *testing.T) {
	pf, err := ParseMMBill(buildSyntheticMMBill(t), "x.xlsx")
	require.NoError(t, err)
	require.Len(t, pf.Sheets, 1)
	sh := pf.Sheets[0]
	assert.Equal(t, MMAccountOS, sh.Account)
	assert.Equal(t, "USD", sh.Currency)
	assert.Equal(t, "2026-11-01", sh.PeriodStart)
	assert.Equal(t, "2026-11-30", sh.PeriodEnd)
	assert.Equal(t, 4, sh.HeaderRow)
	require.Len(t, sh.Rows, 3)
	assert.Equal(t, "2065349946021781603", sh.Rows[0].KeyID)
	assert.Equal(t, "2065349946021781604", sh.Rows[1].KeyID)
	assert.Equal(t, 2, sh.KeyCount, "相邻的两个 19 位 Key 不能串号")
	assert.Equal(t, "3.0000", sh.ListTotal.Fixed(4))
	assert.Equal(t, "adjust", MMLineFlag(sh.Rows[2].List))
	assert.Equal(t, 5, sh.Rows[0].SrcRow, "SrcRow 是原表行号")
}

// 官方账单末尾的「账户级调账」行（Key ID 写「未归属」）是对整个账户的补偿：
// 不是 Key、不是模型；「统计口径」不是「计入」的行官方自己也不算，不导入。
func buildMMBillWithAcctAdjust(t *testing.T, sheet, adjModel, adjAmount string, extra ...[]interface{}) []byte {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()
	_, err := f.NewSheet(sheet)
	require.NoError(t, err)
	_ = f.DeleteSheet("Sheet1")
	rows := [][]interface{}{
		{"说明：账期 2026-07-01 至 2026-07-31。"},
		{"日期", "Key ID", "Key 名称", "接口 method", "模型 model", "输入用量", "输出用量", "总用量", "结算原价", "折后金额", "折扣率", "已抵扣代金券", "券后消耗", "统计口径"},
		{"2026-07-01", "ID:2065349946021781603", "wcnb", "chatcompletion-v2", "MiniMax-M3-512k", 10, 5, 15, "100", "100", "1", "0", "100", "计入"},
		{"2026-07-02", "ID:2065349946021781603", "wcnb", "chatcompletion-v2", "MiniMax-M3-512k", 10, 5, 15, "100", "78", "0.78", "8", "70", "计入"},
		{"2026-07-03", "ID:2067165316965737074", "Dataeyes", "chatcompletion-v2", "MiniMax-M3-512k", 1, 1, 2, "50", "39", "0.78", "0", "39", "计入"},
	}
	rows = append(rows, extra...)
	rows = append(rows, []interface{}{"2026-07-31", "未归属", "账户级调账", adjModel, adjModel, 1, 0, 1, adjAmount, adjAmount, "0", "0", adjAmount, "计入"})
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		require.NoError(t, f.SetSheetRow(sheet, cell, &r))
	}
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	return buf.Bytes()
}

func TestParseMMBillAccountLevelAdjustIsNotAKeyOrModel(t *testing.T) {
	data := buildMMBillWithAcctAdjust(t, "国内日模型明细", "账单调整", "-15",
		[]interface{}{"2026-07-04", "ID:2067165316965737074", "Dataeyes", "video-generation", "MiniMax-H3-768P", 1, 1, 2, "40", "40", "1", "0", "40", "白名单排除"})
	pf, err := ParseMMBill(data, "x.xlsx")
	require.NoError(t, err)
	sh := pf.Sheets[0]

	require.Len(t, sh.Rows, 4, "3 行业务消耗 + 1 行调账；白名单排除的那行不导入")
	adj := sh.Rows[3]
	assert.True(t, adj.AcctAdjust)
	assert.Empty(t, adj.KeyID, "调账行没有 Key")
	assert.Equal(t, "账户级调账", adj.KeyName)
	assert.Equal(t, MMFlagAcctAdjust, mmLineFlagOf(adj.KeyID, adj.List))
	assert.Equal(t, 2, sh.KeyCount, "「未归属」不是 Key")
	assert.Equal(t, 1, sh.ModelCount, "「账单调整」不是模型；被排除行的模型也不算")
	assert.Equal(t, 1, sh.AcctAdjustRows)
	assert.Equal(t, "-15.0000", sh.AcctAdjustNet.Fixed(4))
	assert.Equal(t, "235.0000", sh.ListTotal.Fixed(4), "账单净额含调账：250 − 15，与官方总览同口径")

	assert.Equal(t, 1, sh.ExcludedRows)
	assert.Equal(t, "40.0000", sh.ExcludedList.Fixed(4))
	require.NotEmpty(t, sh.Warnings)
	assert.Contains(t, strings.Join(sh.Warnings, "\n"), "白名单排除 1 行")

	// 有真实 Key ID 的行，哪怕名称里带「调账」，仍是这个 Key 的消费。
	assert.False(t, mmIsAcctAdjust("ID:2065349946021781603", "账户级调账"))
	assert.True(t, mmIsAcctAdjust("未归属", "账户级调账"))
	assert.True(t, mmIsAcctAdjust("", "账户级调账"))
	assert.False(t, mmIsAcctAdjust("ID:2065349946021781603", "wcnb"))
}

func TestParseMMBillRejectsSummarySheetOnly(t *testing.T) {
	f := excelize.NewFile()
	defer f.Close()
	_ = f.SetSheetRow("Sheet1", "A1", &[]interface{}{"Key ID", "结算原价"})
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	_, err = ParseMMBill(buf.Bytes(), "x.xlsx")
	assert.Error(t, err)
}

func mmSampleFile(t *testing.T, month string) string {
	t.Helper()
	p := filepath.Join("..", "..", "data", "网川云_2026年"+month+"月_国内海外分Key消耗.xlsx")
	if _, err := os.Stat(p); err != nil {
		t.Skip("样板账单不存在: " + p)
	}
	return p
}

// 验收 1：2026-11 真实账单。
func TestParseMMBillNovemberSample(t *testing.T) {
	p := mmSampleFile(t, "11")
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	pf, err := ParseMMBill(data, filepath.Base(p))
	require.NoError(t, err)
	require.Len(t, pf.Sheets, 2)

	cn, os_ := pf.Sheets[0], pf.Sheets[1]
	assert.Equal(t, MMAccountCN, cn.Account)
	assert.Equal(t, "CNY", cn.Currency)
	assert.Equal(t, 1058, len(cn.Rows))
	assert.Equal(t, "221871.5708", cn.ListTotal.Fixed(4))
	assert.Equal(t, 14, cn.KeyCount)
	assert.Equal(t, "2026-11-01", cn.PeriodStart)
	assert.Equal(t, "2026-11-30", cn.PeriodEnd)

	assert.Equal(t, MMAccountOS, os_.Account)
	assert.Equal(t, "USD", os_.Currency)
	assert.Equal(t, 384, len(os_.Rows))
	assert.Equal(t, "23818.9939", os_.ListTotal.Fixed(4))
	assert.Equal(t, 9, os_.KeyCount)
	// 人工补全版里的折扣被读成对账参照
	require.NotNil(t, cn.Rows[0].ManualCust)
	assert.Equal(t, "0.8", cn.Rows[0].ManualCust.Trim(4))
}

// 10 月是官方原始未加折扣版，同样要能解析。
func TestParseMMBillOctoberSample(t *testing.T) {
	p := mmSampleFile(t, "10")
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	pf, err := ParseMMBill(data, filepath.Base(p))
	require.NoError(t, err)
	require.Len(t, pf.Sheets, 2)
	assert.Equal(t, "2026-10-01", pf.Sheets[0].PeriodStart)
	assert.Equal(t, "2026-10-31", pf.Sheets[0].PeriodEnd)
	assert.Nil(t, pf.Sheets[0].Rows[0].ManualCust)
	// 10 月的总览页下面多了一张「原账券后 / 已发后成本」表，不能把它的金额读成结算原价。
	for _, sh := range pf.Sheets {
		require.NotNil(t, sh.OverviewTotal, sh.SheetName)
		assert.Equal(t, sh.ListTotal.Fixed(4), sh.OverviewTotal.Fixed(4), sh.SheetName)
		assert.Empty(t, sh.Warnings, sh.SheetName)
	}
	assert.Equal(t, "103234.1109", pf.Sheets[0].ListTotal.Fixed(4))
	assert.Equal(t, "2839.1382", pf.Sheets[1].ListTotal.Fixed(4))
}

// buildMMBillWithOverview 带「总览」页的账单：汇总表下面还有一张首列同为「账户」的别的表。
// overviewList 是总览页上写的国内结算原价（明细实际合计是 250）。
func buildMMBillWithOverview(t *testing.T, overviewList interface{}) []byte {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()
	write := func(sheet string, rows [][]interface{}) {
		_, err := f.NewSheet(sheet)
		require.NoError(t, err)
		for i, r := range rows {
			cell, _ := excelize.CoordinatesToCellName(1, i+1)
			require.NoError(t, f.SetSheetRow(sheet, cell, &r))
		}
	}
	write("总览", [][]interface{}{
		{nil, "账期：2026-10-01 至 2026-10-31。"},
		{nil, "账户", "GID", "币种", "结算原价", "折后金额", "已抵扣代金券", "分Key券后合计", "Key 数", "账单明细行数"},
		{nil, "国内", "GID:1", "CNY", overviewList, 217, 0, 217, 2, 3},
		{},
		{nil, "口径说明"},
		{nil, "账户", "10月原账券后", "已发补差归属10月", "已发后成本", "待审批补差归属10月", "全部通过后预计成本", "币种"},
		{nil, "国内", 217, 0, 199.5, 10, 189.5, "CNY"},
	})
	write("国内日模型明细", [][]interface{}{
		{"日期", "Key ID", "Key 名称", "接口 method", "模型 model", "结算原价", "折后金额"},
		{"2026-10-01", "ID:2065349946021781603", "wcnb", "chatcompletion-v2", "MiniMax-M3-512k", "100", "100"},
		{"2026-10-02", "ID:2065349946021781603", "wcnb", "chatcompletion-v2", "MiniMax-M3-512k", "100", "78"},
		{"2026-10-03", "ID:2067165316965737074", "Dataeyes", "chatcompletion-v2", "MiniMax-M3-512k", "50", "39"},
	})
	_ = f.DeleteSheet("Sheet1")
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	return buf.Bytes()
}

// 总览页的第二张表首列也是「账户」、也有「国内」行：不能沿用汇总表的列位置去读它
// （否则「已发后成本」199.5 会被当成结算原价，出账时报金额不守恒）。
func TestParseMMBillOverviewIgnoresOtherTablesOnTheSheet(t *testing.T) {
	pf, err := ParseMMBill(buildMMBillWithOverview(t, 250), "x.xlsx")
	require.NoError(t, err)
	sh := pf.Sheets[0]
	require.NotNil(t, sh.OverviewTotal)
	assert.Equal(t, "250.0000", sh.OverviewTotal.Fixed(4), "只认带「结算原价」列的那张汇总表")
	assert.Equal(t, 2, sh.OverviewKeys)
	assert.Equal(t, "250.0000", sh.ListTotal.Fixed(4))
	assert.Empty(t, sh.Warnings)
	assert.Equal(t, "2026-10-01", sh.PeriodStart)

	// 总览与明细真的对不上时，导入照常，只给出警告。
	pf, err = ParseMMBill(buildMMBillWithOverview(t, 260), "x.xlsx")
	require.NoError(t, err)
	assert.Equal(t, "260.0000", pf.Sheets[0].OverviewTotal.Fixed(4))
	require.Len(t, pf.Sheets[0].Warnings, 1)
	assert.Contains(t, pf.Sheets[0].Warnings[0], "不一致")
}
