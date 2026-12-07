package billing

import (
	"bufio"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// TestTecdoHandoffAcceptance 用 tecdo3.0 的 2026-11 全量日志端到端验收（data/程序优化提示词.md 第五节）。
//
// 日志有 96,871 行、22MB，且是客户数据，不进仓库，所以默认跳过。要跑它：
//
//	cd backend
//	TECDO_HANDOFF_DIR=/path/to/tecdo3.0_bill_handoff go test ./billing/ -run TestTecdoHandoffAcceptance -v
//
// 目录里要有交接包解压出来的 tecdo3.0_202611.tsv 与 baseline_by_model.csv。
//
// 交接包的 TSV 是把 other 拆成列之后的形态，而程序读的是业务库原样导出的日志（other 是一段 JSON）。
// 这里先把它还原成原始形态再走完整的 GenerateBill，验的是真正出账的那条链路，
// 而不是另写一套读列的旁路。还原时有两处是 TSV 里没有、按证据补的：
//   - grok 系列的阶梯表达式（expr_b64）：TSV 没带，按逐行 quota 拟合出的系数重建，
//     系数与旧账单单价列上的数字一致（见 handoffGrokExprs）；
//   - 任务行的 task_id：旧账单把这 32 行算成了「补扣」，说明生产日志的任务消费行带 task_id。
func TestTecdoHandoffAcceptance(t *testing.T) {
	dir := os.Getenv("TECDO_HANDOFF_DIR")
	if dir == "" {
		t.Skip("未设置 TECDO_HANDOFF_DIR，跳过 tecdo3.0 交接包验收")
	}
	baseline := loadHandoffBaseline(t, filepath.Join(dir, "baseline_by_model.csv"))

	work := t.TempDir()
	logPath := filepath.Join(work, "日志查询_2026-11-01_2026-11-30_handoff.tsv")
	rowCount := convertHandoffLog(t, filepath.Join(dir, "tecdo3.0_202611.tsv"), logPath)
	assert.Equal(t, 96871, rowCount, "记录数")

	result, err := GenerateBill(logPath, "../../data/bill_template.xlsx", "../../data/price_table.xlsx",
		"../../data/db_price_cache.json", work, Params{
			Year: 2026, Month: 11, ExchangeRate: 7, PriceSource: PriceSourceDB,
		})
	require.NoError(t, err)
	assert.Equal(t, 96871, result.Summary.RowCount, "任务计费行必须入账，不能因为 token 为 0 被丢掉")
	assert.Empty(t, result.Summary.MissingPriceModels, "不该有未计价的模型")

	// ---- 账单文件本身算出来的数（公式求值），而不只是后端摘要 ----
	sheetRows := readBillSheet(t, result.BillPath)
	// 要留一份产物给人看时指定 TECDO_HANDOFF_OUT（临时目录在测试结束后会被清掉）。
	if out := os.Getenv("TECDO_HANDOFF_OUT"); out != "" {
		data, err := os.ReadFile(result.BillPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(out, filepath.Base(result.BillPath)), data, 0o644))
	}

	type modelTotals struct {
		tokens [5]float64
		settle float64
		sheet  float64
	}
	got := map[string]*modelTotals{}
	var tokenSum [5]float64
	var settleSum, sheetSum float64
	for _, r := range result.Summary.Rows {
		m := got[r.Model]
		if m == nil {
			m = &modelTotals{}
			got[r.Model] = m
		}
		for i, v := range []float64{r.Uncached, r.CacheRead, r.Output, r.CacheWrite5m, r.CacheWrite1h} {
			m.tokens[i] += v
			tokenSum[i] += v
		}
		m.settle += r.SettleCNY
		settleSum += r.SettleCNY
	}
	for _, r := range sheetRows {
		if m := got[r.model]; m != nil {
			m.sheet += r.settle
		}
		sheetSum += r.settle
	}

	// ---- 逐模型：金额对站点实扣（≤ 1 元），token 五列对基线 ----
	t.Logf("%-30s %14s %14s %14s %10s", "模型", "站点实扣", "账单(摘要)", "账单(表内公式)", "差额")
	for _, b := range baseline.models {
		m := got[b.model]
		if !assert.NotNil(t, m, "账单里缺少模型 %s", b.model) {
			continue
		}
		t.Logf("%-30s %14.2f %14.4f %14.4f %10.4f", b.model, b.siteCNY, m.settle, m.sheet, m.sheet-b.siteCNY)
		assert.InDelta(t, b.siteCNY, m.settle, 1.0, "%s 结算金额（摘要）", b.model)
		assert.InDelta(t, b.siteCNY, m.sheet, 1.0, "%s 结算金额（账单表内公式）", b.model)
		assert.InDelta(t, m.settle, m.sheet, 0.01, "%s 摘要与账单文件必须是同一个数", b.model)

		want := b.tokens
		if strings.HasPrefix(b.model, "grok-4") {
			// 基线把 grok 的整段 prompt 记成了「未命中」。grok 的 prompt 含缓存
			// （见 TestPromptIncludesCacheOutsideAnthropic），未命中 = prompt − 缓存命中。
			want[0] -= want[1]
		}
		for i, name := range []string{"未命中", "缓存命中", "输出", "5m 缓存创建", "1h 缓存创建"} {
			assert.Equal(t, want[i], m.tokens[i], "%s %s token", b.model, name)
		}
	}

	// ---- 合计 ----
	t.Logf("合计：站点实扣 %.2f，账单(摘要) %.4f，账单(表内公式) %.4f", baseline.total.siteCNY, settleSum, sheetSum)
	assert.InDelta(t, 8409.82, settleSum, 1.0, "结算金额合计")
	assert.InDelta(t, 8409.82, sheetSum, 1.0, "账单文件合计行")
	assert.Equal(t, 19204224603.0, tokenSum[1], "缓存命中 token")
	assert.Equal(t, 113365375.0, tokenSum[2], "输出 token")
	assert.Equal(t, 1261168089.0, tokenSum[3], "5min 缓存创建")
	assert.Equal(t, 483813.0, tokenSum[4], "1h 缓存创建")
	// 未命中比基线少 71,537,280：全部是 grok 六个模型被重复计了一次的缓存命中量。
	assert.Equal(t, 278475870.0-71537280.0, tokenSum[0], "未命中 token（grok 已按 prompt − cache 修正）")

	var quota float64
	for _, r := range result.Summary.Rows {
		quota += r.Quota
	}
	assert.Equal(t, 4204914477.0, quota, "quota 合计")

	// ---- P0-1：单价列必须是日志里实际生效的单价，不是价表输入价 × 0.1 ----
	for _, r := range sheetRows {
		switch r.model {
		case "claude-opus-5-5":
			assert.InDelta(t, 4, r.unit[0], 1e-9)
			assert.InDelta(t, 0.2, r.unit[1], 1e-9, "claude-opus-5-5 缓存命中价 = 4 × cache_ratio 0.05")
			assert.InDelta(t, 20, r.unit[2], 1e-9)
			assert.InDelta(t, 5, r.unit[3], 1e-9)
			assert.InDelta(t, 8, r.unit[4], 1e-9)
		case "claude-sonnet-5-5":
			assert.InDelta(t, 0.1, r.unit[1], 1e-9, "claude-sonnet-5-5 缓存命中价 = 2 × cache_ratio 0.05")
		case "claude-opus-4-8":
			assert.InDelta(t, 0.5, r.unit[1], 1e-9, "对照：cache_ratio 0.1 的模型不受影响")
		}
	}
}

// handoffGrokExprs 交接包没带 expr_b64，这里按逐行 quota 拟合的系数重建 grok 的阶梯表达式。
// 系数与旧账单单价列一致（如 grok-4.6：输入 2 / 缓存 0.5 / 输出 6）；
// grok-4.7 的 base 档最大上下文 187,741、tier_2 档最小 203,307，档位界在 200,000。
var handoffGrokExprs = map[string]string{
	"grok-4.20-0309-non-reasoning": `tier("base", p*1.25 + c*2.5 + cr*0.2)`,
	"grok-4.20-0309-reasoning":     `tier("base", p*1.5 + c*2.5 + cr*0.2)`,
	"grok-4.3":                     `tier("base", p*1.25 + c*2.5 + cr*0.2)`,
	"grok-4.5":                     `tier("base", p*2 + c*6 + cr*0.3)`,
	"grok-4.6":                     `tier("base", p*2 + c*6 + cr*0.5)`,
	"grok-4.7":                     `len <= 200000 ? tier("base", p*2 + c*6 + cr*0.5) : tier("tier_2", p*4 + c*12 + cr*1)`,
}

// convertHandoffLog 把交接包的「已拆列」TSV 还原成业务库导出的原始日志形态，返回数据行数。
func convertHandoffLog(t *testing.T, src, dst string) int {
	t.Helper()
	in, err := os.Open(src)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(dst)
	require.NoError(t, err)
	defer out.Close()
	w := bufio.NewWriterSize(out, 1<<20)
	defer w.Flush()

	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	require.True(t, sc.Scan(), "交接包 TSV 为空")
	col := map[string]int{}
	for i, h := range strings.Split(sc.Text(), "\t") {
		col[h] = i
	}
	require.NoError(t, writeTSVRecord(w, LogExportColumnsFor(false, true)))

	// num 把一列按数字放进 other；NULL（该行没有这个字段）不放。
	num := func(other map[string]interface{}, cells []string, column, key string) {
		v := cells[col[column]]
		if v == "NULL" || v == "" {
			return
		}
		f, err := strconv.ParseFloat(v, 64)
		require.NoError(t, err, "列 %s 的值 %q 不是数字", column, v)
		other[key] = f
	}

	n := 0
	for sc.Scan() {
		cells := strings.Split(sc.Text(), "\t")
		if len(cells) < len(col) {
			continue
		}
		get := func(name string) string { return cells[col[name]] }
		model := get("model_name")

		other := map[string]interface{}{}
		for _, k := range []string{
			"cache_tokens", "cache_creation_tokens", "cache_creation_tokens_5m", "cache_creation_tokens_1h",
			"cache_ratio", "cache_creation_ratio", "cache_creation_ratio_1h",
			"group_ratio", "model_ratio", "completion_ratio", "model_price",
		} {
			num(other, cells, k, k)
		}
		for _, k := range []string{"matched_tier", "usage_semantic", "request_path"} {
			if v := get(k); v != "NULL" && v != "" {
				other[k] = v
			}
		}
		if v := get("usage_facts"); v != "NULL" && v != "" {
			var facts map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(v), &facts))
			other["usage_facts"] = facts
		}
		if get("is_task") == "true" {
			other["is_task"] = true
			other["task_id"] = "task_" + get("id")
		}
		if expr, ok := handoffGrokExprs[model]; ok {
			other["billing_mode"] = BillingModeTieredExpr
			other["expr_b64"] = base64.StdEncoding.EncodeToString([]byte(expr))
		}
		otherJSON, err := json.Marshal(other)
		require.NoError(t, err)

		require.NoError(t, writeTSVRecord(w, []string{
			get("id"), get("username"), "2", get("created_at"), "0", get("token_name"),
			model, get("group"), get("prompt_tokens"), get("completion_tokens"),
			get("quota"), get("use_time"), get("is_stream"), get("request_id"),
			string(otherJSON), "1",
		}))
		n++
	}
	require.NoError(t, sc.Err())
	return n
}

type handoffBaselineRow struct {
	model   string
	tokens  [5]float64
	quota   float64
	siteCNY float64
}

type handoffBaseline struct {
	models []handoffBaselineRow
	total  handoffBaselineRow
}

func loadHandoffBaseline(t *testing.T, path string) handoffBaseline {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	require.NoError(t, err)

	col := map[string]int{}
	for i, h := range records[0] {
		col[strings.TrimPrefix(h, "\ufeff")] = i
	}
	parse := func(rec []string, name string) float64 {
		v, err := strconv.ParseFloat(rec[col[name]], 64)
		require.NoError(t, err)
		return v
	}
	var b handoffBaseline
	for _, rec := range records[1:] {
		row := handoffBaselineRow{
			model: rec[col["model"]],
			tokens: [5]float64{
				parse(rec, "uncached_in"), parse(rec, "cache_hit"), parse(rec, "output"),
				parse(rec, "cache_write_5m"), parse(rec, "cache_write_1h"),
			},
			quota: parse(rec, "quota"), siteCNY: parse(rec, "site_cny"),
		}
		if row.model == "" {
			b.total = row
			continue
		}
		b.models = append(b.models, row)
	}
	return b
}

type billSheetRow struct {
	model  string
	unit   [5]float64 // E/G/I/K/M 单价列
	settle float64    // V 列（按表内公式求值）
}

// readBillSheet 读回账单文件并对 V 列的公式求值——验的是客户打开文件看到的数。
func readBillSheet(t *testing.T, path string) []billSheetRow {
	t.Helper()
	f, err := excelize.OpenFile(path)
	require.NoError(t, err)
	defer f.Close()
	sheet := f.GetSheetName(0)

	cell := func(axis string) float64 {
		v, err := f.CalcCellValue(sheet, axis, excelize.Options{RawCellValue: true})
		require.NoError(t, err, "单元格 %s 求值失败", axis)
		if v == "" {
			return 0
		}
		n, err := strconv.ParseFloat(v, 64)
		require.NoError(t, err, "单元格 %s 的值 %q 不是数字", axis, v)
		return n
	}

	var rows []billSheetRow
	for r := 3; ; r++ {
		model, _ := f.GetCellValue(sheet, fmt.Sprintf("B%d", r))
		if model == "" {
			break
		}
		row := billSheetRow{model: model, settle: cell(fmt.Sprintf("V%d", r))}
		for i, c := range []string{"E", "G", "I", "K", "M"} {
			row.unit[i] = cell(fmt.Sprintf("%s%d", c, r))
		}
		require.False(t, math.IsNaN(row.settle))
		rows = append(rows, row)
	}
	return rows
}
