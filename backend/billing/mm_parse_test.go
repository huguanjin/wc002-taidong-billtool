package billing

import (
	"os"
	"path/filepath"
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
}
