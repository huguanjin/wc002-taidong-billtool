package billing

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// 这组测试需要真实 PostgreSQL（见 pg_integration_test.go 顶部说明），没配置时跳过。
// 覆盖任务书第七节的验收用例 1~6，以及出账 / 快照 / 重出 / 差异 / 回写 / 审计。

func mmImportNovember(t *testing.T, cfg PGConfig, overwrite bool) (*MMParsedFile, []*MMImportResult, error) {
	t.Helper()
	p := mmSampleFile(t, "11")
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	pf, err := ParseMMBill(data, filepath.Base(p))
	require.NoError(t, err)
	var out []*MMImportResult
	for _, sh := range pf.Sheets {
		r, err := MMImportSheet(cfg, pf, MMImportOptions{Account: sh.Account, Overwrite: overwrite, Actor: "tester"})
		if err != nil {
			return pf, out, err
		}
		out = append(out, r)
	}
	return pf, out, nil
}

func mmCount(t *testing.T, cfg PGConfig, q string, args ...interface{}) int {
	t.Helper()
	db := openPG(t, cfg)
	var n int
	require.NoError(t, db.QueryRow(q, args...).Scan(&n))
	return n
}

func mmClassifyAll(t *testing.T, cfg PGConfig) {
	t.Helper()
	models, err := ListMMModels(cfg, true)
	require.NoError(t, err)
	bySeries := map[string][]string{}
	for _, m := range models {
		s := mmSeriesOf(m.ModelName)
		bySeries[s] = append(bySeries[s], m.ModelName)
	}
	for s, ms := range bySeries {
		if s == MMSeriesUnclassified {
			continue
		}
		_, err := ClassifyMMModels(cfg, ms, s, "tester")
		require.NoError(t, err)
	}
}

func TestPGMMImportExtractAndIdempotency(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	require.NoError(t, EnsureMMSchema(cfg), "建表幂等")

	_, results, err := mmImportNovember(t, cfg, false)
	require.NoError(t, err)
	require.Len(t, results, 2)

	// 验收 1
	cn, os_ := results[0], results[1]
	assert.Equal(t, "cn", cn.Account)
	assert.Equal(t, 1058, cn.RowCount)
	assert.Equal(t, "221871.5708", cn.ListTotal)
	assert.Equal(t, 14, cn.KeyCount)
	assert.Equal(t, "CNY", cn.Currency)
	assert.Equal(t, "2026-11-01~2026-11-30", cn.Period)
	assert.Equal(t, 384, os_.RowCount)
	assert.Equal(t, "23818.9939", os_.ListTotal)
	assert.Equal(t, "USD", os_.Currency)

	// Key / 模型提取
	assert.Equal(t, 14, cn.Keys.New)
	assert.Equal(t, 9, os_.Keys.New, "海外 Key 与国内不重叠")
	assert.Equal(t, 23, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key`))
	assert.Greater(t, len(cn.NewModels), 0)
	unclassified, err := ListMMModels(cfg, true)
	require.NoError(t, err)
	assert.Equal(t, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model`), len(unclassified), "新模型默认未分类")

	// Key ID 必须是完整的 19 位字符串，相邻 Key 不串号。
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE key_id = $1`, keyDataeyes))
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE length(key_id) <> 19`))

	// 验收 6：重复导入同一文件 → 提示已导入；覆盖后行数与合计不变。
	_, _, err = mmImportNovember(t, cfg, false)
	require.Error(t, err)
	var dup *MMAlreadyImportedError
	require.ErrorAs(t, err, &dup)
	assert.Equal(t, 1442, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`))

	_, again, err := mmImportNovember(t, cfg, true)
	require.NoError(t, err)
	assert.True(t, again[0].Overwritten)
	assert.Equal(t, 1442, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`), "覆盖后行数不变")
	assert.Equal(t, 2, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_import`))
	assert.Equal(t, 0, again[0].Keys.New+again[0].Keys.Changed)
	assert.Equal(t, 14, again[0].Keys.Unchanged)
	assert.Equal(t, 2, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action='import.overwrite' AND target LIKE 'import#%' AND actor='tester'`), "覆盖要记审计（国内、海外各一条）")

	var listSum string
	db := openPG(t, cfg)
	require.NoError(t, db.QueryRow(`SELECT SUM(list_amount)::text FROM mm_bill_line l JOIN mm_bill_import i ON i.id=l.import_id WHERE i.account='cn'`).Scan(&listSum))
	assert.Equal(t, "221871.5708", MustMMDec(listSum).Fixed(4))
}

func TestPGMMKeyAliasKeepsHistoryNames(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))

	mk := func(period, name string, hash string) *MMParsedFile {
		start, end := period+"-01", period+"-28"
		return &MMParsedFile{FileName: "x.xlsx", FileHash: hash, Sheets: []MMParsedSheet{{
			Account: "cn", Currency: "CNY", PeriodStart: start, PeriodEnd: end,
			Rows: []MMRawLine{{SrcRow: 8, BizDate: end, KeyID: "2065349946021781603", KeyName: name, Method: "chatcompletion-v2", Model: "MiniMax-M2.7",
				List: MustMMDec("1")}},
			ListTotal: MustMMDec("1"), KeyCount: 1, ModelCount: 1}}}
	}
	r1, err := MMImportSheet(cfg, mk("2026-10", "旧名", "h1"), MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)
	assert.Equal(t, 1, r1.Keys.New)
	r2, err := MMImportSheet(cfg, mk("2026-11", "新名", "h2"), MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)
	assert.Equal(t, 1, r2.Keys.Changed)
	require.Len(t, r2.Keys.ChangedKeys, 1)
	assert.Equal(t, "旧名", r2.Keys.ChangedKeys[0].OldName)

	keys, err := ListMMKeys(cfg, MMKeyFilter{})
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "新名", keys[0].LatestName)
	assert.Equal(t, "新名 / 旧名", keys[0].DisplayName, "现名 / 曾用名")

	// 补导入更早的账期：不能把现名改回旧名。
	r3, err := MMImportSheet(cfg, mk("2026-09", "更旧的名", "h3"), MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)
	assert.Equal(t, 1, r3.Keys.Changed, "新增了一个曾用名")
	keys, _ = ListMMKeys(cfg, MMKeyFilter{})
	assert.Equal(t, "新名", keys[0].LatestName)
	assert.ElementsMatch(t, []string{"旧名", "更旧的名"}, keys[0].Aliases)
}

func TestPGMMCustomerBindingRules(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	_, _, err := mmImportNovember(t, cfg, false)
	require.NoError(t, err)

	a, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼", Currency: "CNY", FxRate: "7.2"}, "tester")
	require.NoError(t, err)
	b, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "别家", Currency: "CNY"}, "tester")
	require.NoError(t, err)
	_, err = UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼"}, "tester")
	assert.ErrorContains(t, err, "已存在")

	res, err := BindMMKeys(cfg, a.ID, []string{"ID:" + keyDataeyes, keyDataeyes2, keyDataeyes11}, "tester")
	require.NoError(t, err)
	assert.Len(t, res.Bound, 3)

	// 验收 5：同一 Key 绑定第二个客户 → 拒绝并提示现有归属。
	res, err = BindMMKeys(cfg, b.ID, []string{keyDataeyes}, "tester")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "数眼")
	require.Len(t, res.Conflicts, 1)
	assert.Equal(t, a.ID, res.Conflicts[0].CustomerID)
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_customer_key WHERE key_id=$1`, keyDataeyes))

	// 批量：部分冲突，其余照绑。
	res, err = BindMMKeys(cfg, b.ID, ParseMMKeyList("ID:2065349946021781603, 2065357406761652624\n"+keyDataeyes), "tester")
	require.NoError(t, err)
	assert.Len(t, res.Bound, 2)
	assert.Len(t, res.Conflicts, 1)

	// 未知 Key
	_, err = BindMMKeys(cfg, b.ID, []string{"9999999999999999999"}, "tester")
	assert.ErrorContains(t, err, "不在 Key 主数据")

	// 未绑定客户的 Key 清单
	unbound, err := ListMMKeys(cfg, MMKeyFilter{Unbound: true})
	require.NoError(t, err)
	assert.Equal(t, 23-3-2, len(unbound))

	// 解绑后历史明细不受影响
	before := mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`)
	n, err := UnbindMMKeys(cfg, b.ID, []string{"2065349946021781603"}, "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, before, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`))
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE key_id='2065349946021781603' AND customer_id IS NOT NULL`))

	// 汇率：客户有币种不同的消费时，不能把汇率清空。
	_, err = UpsertMMCustomer(cfg, MMCustomerInput{ID: a.ID, Name: "数眼", Currency: "CNY"}, "tester")
	assert.ErrorContains(t, err, "必须填写汇率")

	// 停用客户后不能再绑
	_, err = UpsertMMCustomer(cfg, MMCustomerInput{ID: b.ID, Name: "别家", Currency: "CNY", Status: "disabled"}, "tester")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, b.ID, []string{keyDataeyes}, "tester")
	assert.ErrorContains(t, err, "已停用")
}

func TestPGMMRuleSaveConflictBatchAndCopy(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	_, _, err := mmImportNovember(t, cfg, false)
	require.NoError(t, err)
	mmClassifyAll(t, cfg)
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼", Currency: "CNY", FxRate: "7.2"}, "tester")
	require.NoError(t, err)

	save := func(in MMRuleInput) (*MMRule, error) { return SaveMMRule(cfg, in, "tester") }
	base := MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Target: "MiniMax-M3-512k", Discount: "0.8", StartDate: "2026-11-01", EndDate: "2026-11-24"}
	r1, err := save(base)
	require.NoError(t, err)

	// 保存即报错：区间重叠
	dup := base
	dup.StartDate, dup.EndDate = "2026-11-24", ""
	_, err = save(dup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "规则冲突")
	assert.Contains(t, err.Error(), "MiniMax-M3-512k")

	// 相邻区间可保存
	dup.StartDate = "2026-11-25"
	dup.Discount = "0.7"
	_, err = save(dup)
	require.NoError(t, err)

	// 不存在的模型
	bad := base
	bad.Target, bad.StartDate, bad.EndDate = "no-such-model", "2026-12-01", ""
	_, err = save(bad)
	assert.ErrorContains(t, err, "不存在")

	// 修改自己不算冲突，并记前后值
	upd := base
	upd.ID, upd.Discount = r1.ID, "0.75"
	_, err = save(upd)
	require.NoError(t, err)
	db := openPG(t, cfg)
	var before, after string
	require.NoError(t, db.QueryRow(`SELECT before::text, after::text FROM mm_audit_log WHERE action='rule.update' ORDER BY id DESC LIMIT 1`).Scan(&before, &after))
	assert.Contains(t, before, `"0.8000"`)
	assert.Contains(t, after, `"0.7500"`)

	// 按系列批量：H3 系列所有模型各一条；有冲突则整体回滚
	h3, err := SaveMMSeriesRules(cfg, MMOwnerCustomer, cust.ID, "H3", "", "0.85", "2026-11-01", "", "H3 系列", "tester")
	require.NoError(t, err)
	assert.Equal(t, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model WHERE series_code='H3'`), len(h3))
	_, err = SaveMMSeriesRules(cfg, MMOwnerCustomer, cust.ID, "H3", "", "0.9", "2026-11-10", "", "", "tester")
	require.Error(t, err)
	assert.Equal(t, len(h3), mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule WHERE scope='model' AND target LIKE '%H3%'`), "批量失败整体回滚")

	// 复制下月：只复制有结束日期的规则（长期规则下月本来就生效），目标月份已有重叠规则的跳过并列出
	_, err = save(MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Target: "MiniMax-M2.7", Discount: "0.65", StartDate: "2026-11-11", EndDate: "2026-11-20"})
	require.NoError(t, err)
	cp, err := CopyMMRulesToNextMonth(cfg, MMOwnerCustomer, cust.ID, "2026-11", "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, cp.Count, "M2.7 的 11-11~11-20 平移到 12-11~12-20")
	assert.Len(t, cp.Skipped, 1, "M3-512k 的 11-01~11-24 与其 11-25 起的长期规则在 12 月冲突，被跳过并列出")
	var ns, ne string
	require.NoError(t, db.QueryRow(`SELECT start_date::text, end_date::text FROM mm_discount_rule WHERE target='MiniMax-M2.7' AND start_date >= '2026-12-01'`).Scan(&ns, &ne))
	assert.Equal(t, "2026-12-11", ns)
	assert.Equal(t, "2026-12-20", ne)
	cp, err = CopyMMRulesToNextMonth(cfg, MMOwnerCustomer, cust.ID, "2026-11", "tester")
	require.NoError(t, err)
	assert.Equal(t, 0, cp.Count, "重复执行不会重复创建")
	assert.Len(t, cp.Skipped, 2)

	// 官方规则 → 客户复制（含比例）；客户 → 客户复制
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Target: "M3", Discount: "0.78", StartDate: "2026-11-01"}, "tester")
	require.NoError(t, err)
	other, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "新客户", Currency: "CNY"}, "tester")
	require.NoError(t, err)
	oc, err := CopyMMOfficialToCustomer(cfg, other.ID, "2026-11", "1.1", "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, oc.Count)
	assert.Equal(t, "0.8580", oc.Created[0].Discount.Fixed(4), "0.78 × 1.1 = 0.858")
	cc, err := CopyMMCustomerRules(cfg, cust.ID, other.ID, "", "tester")
	require.NoError(t, err)
	assert.Greater(t, cc.Count, 0)

	// 倒挂：客户 0.7（M3-512k 11-25 起）低于官方 0.78
	views, err := ListMMRules(cfg, MMRuleFilter{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Target: "MiniMax-M3-512k", AsOf: "2026-11-30"})
	require.NoError(t, err)
	var inverted bool
	for _, v := range views {
		if v.StartDate == "2026-11-25" {
			inverted = v.Inverted
			assert.Equal(t, "0.7800", v.OfficialText)
		}
	}
	assert.True(t, inverted, "客户折扣系数低于官方 → 倒挂")
}

// 验收 2 / 3 / 4 + 出账、快照、重出、差异、导出、回写。
func TestPGMMOverrideRules(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	require.NoError(t, EnsureMMSchema(cfg))
	// 只用系列级规则（系列是建表时预置的），不依赖样板账单。
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼", Currency: "CNY", FxRate: "7.2"}, "tester")
	require.NoError(t, err)

	in := MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeSeries, Target: "M3", Discount: "0.8"}
	base, err := SaveMMRule(cfg, in, "tester") // 总折扣：不填开始日期
	require.NoError(t, err)
	assert.Equal(t, MMRuleOpenStart, base.StartDate)

	ov := in
	ov.Kind, ov.Discount, ov.StartDate, ov.EndDate = MMKindOverride, "0.6", "2026-11-20", "2026-11-22"
	saved, err := SaveMMRule(cfg, ov, "tester")
	require.NoError(t, err, "子规则可以与总折扣重叠")
	assert.Equal(t, 120, saved.Priority)

	ov2 := ov
	ov2.StartDate, ov2.EndDate = "2026-11-22", "2026-11-25"
	_, err = SaveMMRule(cfg, ov2, "tester")
	assert.ErrorContains(t, err, "规则冲突")

	views, err := ListMMRules(cfg, MMRuleFilter{OwnerType: MMOwnerCustomer, CustomerID: cust.ID})
	require.NoError(t, err)
	kinds := map[string]int{}
	for _, v := range views {
		kinds[v.Kind]++
	}
	assert.Equal(t, map[string]int{MMKindBase: 1, MMKindOverride: 1}, kinds)

	// 整月复制只复制有结束日期的规则：子规则会平移，总折扣（长期）不动。
	cp, err := CopyMMRulesToNextMonth(cfg, MMOwnerCustomer, cust.ID, "2026-11", "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, cp.Count)
	assert.Equal(t, MMKindOverride, cp.Created[0].Kind)
	assert.Equal(t, "2026-12-20", cp.Created[0].StartDate)

	// 删除总折扣：名下还有子规则时必须显式确认连带删除；单删子规则不受影响。
	_, err = DeleteMMRule(cfg, base.ID, false, "tester")
	assert.ErrorContains(t, err, "子规则")
	n, err := DeleteMMRule(cfg, cp.Created[0].ID, false, "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	n, err = DeleteMMRule(cfg, base.ID, true, "tester")
	require.NoError(t, err)
	assert.Equal(t, 2, n, "总折扣 + 剩下的一条子规则")
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule WHERE customer_id=$1`, cust.ID))
	assert.Equal(t, 3, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action='rule.delete'`), "连带删除的每条规则都留审计")
}

func TestPGMMSchemaRelaxesOldCustomerCurrencyConstraint(t *testing.T) {
	cfg := testPG(t)
	db := openPG(t, cfg)
	// 老版本的建表：结算币种有 NOT NULL DEFAULT 'CNY' 与 CHECK(CNY/USD)。
	_, err := db.Exec(`CREATE TABLE mm_customer (
		id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE,
		currency TEXT NOT NULL DEFAULT 'CNY' CHECK (currency IN ('CNY','USD')),
		fx_rate NUMERIC(20,6), status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
		note TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
	require.NoError(t, err)
	require.NoError(t, EnsureMMSchema(cfg))
	require.NoError(t, EnsureMMSchema(cfg))
	c, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "双公户客户"}, "tester")
	require.NoError(t, err)
	assert.Equal(t, "", c.Currency)
	c, err = UpsertMMCustomer(cfg, MMCustomerInput{Name: "只有海外", Currency: "CNY", FxRate: "7.2"}, "tester")
	require.NoError(t, err)
	assert.Equal(t, "CNY", c.Currency)
	assert.Equal(t, "7.2", c.FxRate)
	_, err = UpsertMMCustomer(cfg, MMCustomerInput{Name: "坏币种", Currency: "EUR"}, "tester")
	assert.Error(t, err)
}

func TestPGMMSeriesCreateRenameDelete(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	// 造一个模型（不依赖样板账单）。
	pf := &MMParsedFile{FileName: "x.xlsx", FileHash: "series-test", Sheets: []MMParsedSheet{{
		Account: "cn", Currency: "CNY", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		Rows: []MMRawLine{
			{SrcRow: 8, BizDate: "2026-11-02", KeyID: "2065349946021781603", KeyName: "k", Method: "t2a-v2", Model: "speech-2.8-hd", List: MustMMDec("1")},
			{SrcRow: 9, BizDate: "2026-11-02", KeyID: "2065349946021781603", KeyName: "k", Method: "t2a-v2", Model: "speech-2.8-turbo", List: MustMMDec("1")},
		},
		ListTotal: MustMMDec("2"), KeyCount: 1, ModelCount: 2}}}
	_, err := MMImportSheet(cfg, pf, MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)

	// 新增：重名报错，不会覆盖已有系列。
	require.NoError(t, CreateMMSeries(cfg, " tts语音系列 ", 55, "tester"))
	assert.ErrorContains(t, CreateMMSeries(cfg, "tts语音系列", 1, "tester"), "已存在")
	assert.ErrorContains(t, CreateMMSeries(cfg, "  ", 1, "tester"), "不能为空")

	_, err = ClassifyMMModels(cfg, []string{"speech-2.8-hd", "speech-2.8-turbo"}, "tts语音系列", "tester")
	require.NoError(t, err)
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼"}, "tester")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Target: "tts语音系列", Discount: "0.35"}, "tester")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Kind: MMKindOverride, Target: "tts语音系列", Discount: "0.3", StartDate: "2026-11-10", EndDate: "2026-11-12"}, "tester")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeSeries, Target: "tts语音系列", Discount: "0.5"}, "tester")
	require.NoError(t, err)
	// 同名的「模型级」规则目标不能被系列改名误伤。
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeModel, Target: "speech-2.8-hd", Discount: "0.4"}, "tester")
	require.NoError(t, err)

	find := func(name string) *MMSeries {
		list, err := ListMMSeries(cfg)
		require.NoError(t, err)
		for i := range list {
			if list[i].Code == name {
				return &list[i]
			}
		}
		return nil
	}
	s := find("tts语音系列")
	require.NotNil(t, s)
	assert.Equal(t, 2, s.ModelCount)
	assert.Equal(t, 3, s.RuleCount)

	// 改名：模型和按系列的规则跟着走；撞名、保留系列被拒绝。
	assert.ErrorContains(t, UpdateMMSeries(cfg, "tts语音系列", "语音", 55, "tester"), "已存在")
	assert.ErrorContains(t, UpdateMMSeries(cfg, MMSeriesUnclassified, "别的", 1, "tester"), "保留")
	assert.ErrorContains(t, UpdateMMSeries(cfg, "不存在的", "x", 1, "tester"), "不存在")
	require.NoError(t, UpdateMMSeries(cfg, "tts语音系列", "TTS", 56, "tester"))
	assert.Nil(t, find("tts语音系列"))
	s = find("TTS")
	require.NotNil(t, s)
	assert.Equal(t, "TTS", s.Name)
	assert.Equal(t, 56, s.Sort)
	assert.Equal(t, 2, s.ModelCount)
	assert.Equal(t, 3, s.RuleCount)
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule WHERE target='tts语音系列'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule WHERE scope='model' AND target='speech-2.8-hd'`))
	// 改名后规则照常命中：只改排序不动名称。
	require.NoError(t, UpdateMMSeries(cfg, "TTS", "TTS", 57, "tester"))
	assert.Equal(t, 57, find("TTS").Sort)

	// 删除：在用的系列要显式确认；确认后模型回未分类、按系列的规则（含子规则、客户的）一并删除。
	err = DeleteMMSeries(cfg, "TTS", false, "tester")
	var inUse *MMSeriesInUseError
	require.ErrorAs(t, err, &inUse)
	assert.Equal(t, 2, inUse.Models)
	assert.Equal(t, 3, inUse.Rules)
	assert.NotNil(t, find("TTS"), "没确认就不能删")
	assert.ErrorContains(t, DeleteMMSeries(cfg, MMSeriesUnclassified, true, "tester"), "保留")

	require.NoError(t, DeleteMMSeries(cfg, "TTS", true, "tester"))
	assert.Nil(t, find("TTS"))
	assert.Equal(t, 2, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model WHERE series_code=$1`, MMSeriesUnclassified))
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule WHERE scope='series'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_discount_rule`), "模型级规则不受影响")
	assert.Equal(t, 3, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action='rule.delete'`))
	for _, a := range []string{"series.create", "series.rename", "series.update", "series.delete"} {
		assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action=$1`, a), a)
	}

	// 空系列直接删。
	require.NoError(t, CreateMMSeries(cfg, "临时", 1, "tester"))
	require.NoError(t, DeleteMMSeries(cfg, "临时", false, "tester"))
}

func TestPGMMZeroDiscountAllowedAfterMigratingOldConstraint(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	db := openPG(t, cfg)
	// 还原成老库的样子：折扣约束从 0.01 起（列级 CHECK 的默认名字）。
	_, err := db.Exec(`ALTER TABLE mm_discount_rule DROP CONSTRAINT mm_discount_rule_discount_chk`)
	require.NoError(t, err)
	_, err = db.Exec(`ALTER TABLE mm_discount_rule ADD CONSTRAINT mm_discount_rule_discount_check CHECK (discount >= 0.01 AND discount <= 1)`)
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Target: "H3", Discount: "0"}, "tester")
	require.Error(t, err, "老约束下 0 存不进去")

	require.NoError(t, EnsureMMSchema(cfg))
	require.NoError(t, EnsureMMSchema(cfg))
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Target: "H3", Discount: "0.6"}, "tester")
	require.NoError(t, err)
	free, err := SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeSeries, Kind: MMKindOverride, Target: "H3",
		Discount: "0", StartDate: "2026-08-12", EndDate: "2026-08-16", Note: "免费体验"}, "tester")
	require.NoError(t, err)
	assert.True(t, free.Discount.IsZero())
	views, err := ListMMRules(cfg, MMRuleFilter{OwnerType: MMOwnerOfficial})
	require.NoError(t, err)
	require.Len(t, views, 2)

	// 数据库层仍然挡住范围外的值。
	_, err = db.Exec(`UPDATE mm_discount_rule SET discount = 1.5 WHERE id = $1`, free.ID)
	assert.Error(t, err)
	_, err = db.Exec(`UPDATE mm_discount_rule SET discount = -0.1 WHERE id = $1`, free.ID)
	assert.Error(t, err)
}

func TestPGMMBillingEndToEnd(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	_, _, err := mmImportNovember(t, cfg, false)
	require.NoError(t, err)
	mmClassifyAll(t, cfg)

	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼", Currency: "CNY", FxRate: "7.2"}, "tester")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, cust.ID, []string{keyDataeyes, keyDataeyes2, keyDataeyes11}, "tester")
	require.NoError(t, err)
	other, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "其他"}, "tester") // 默认：不指定结算币种
	require.NoError(t, err)
	var rest []string
	keys, err := ListMMKeys(cfg, MMKeyFilter{Unbound: true})
	require.NoError(t, err)
	for _, k := range keys {
		rest = append(rest, k.KeyID)
	}
	_, err = BindMMKeys(cfg, other.ID, rest, "tester")
	require.NoError(t, err)

	// 验收 4：折扣留空 → 预览列出未配置行，出账被拦；确认后才放行。
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeSeries, Target: "H3", Discount: "0.85", StartDate: "2026-01-01"}, "tester")
	require.NoError(t, err)
	pv, err := PreviewMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false)
	require.NoError(t, err)
	un := checkByCode(pv, "unmatched")
	assert.False(t, un.Passed)
	assert.Greater(t, un.ItemCount, 0)
	_, err = IssueMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false, nil, "tester")
	var be *MMBlockedError
	require.ErrorAs(t, err, &be)
	assert.False(t, be.Blocked)
	assert.Contains(t, be.NeedConfirm, "unmatched")
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill`), "没确认就不能落快照")

	// 补配：默认 8 折、工具原价、11-11 当天 M2.7 6.5 折（与人工版一致）。
	for _, in := range []MMRuleInput{
		{Scope: MMScopeDefault, Discount: "0.8", StartDate: "2026-01-01"},
		{Scope: MMScopeSeries, Target: "工具", Discount: "1", StartDate: "2026-01-01"},
		{Scope: MMScopeModel, Target: "MiniMax-M2.7", Discount: "0.65", StartDate: "2026-11-11", EndDate: "2026-11-11"},
	} {
		in.OwnerType, in.CustomerID = MMOwnerCustomer, cust.ID
		_, err := SaveMMRule(cfg, in, "tester")
		require.NoError(t, err)
	}
	for _, in := range []MMRuleInput{
		{Scope: MMScopeSeries, Target: "M3", Discount: "0.78", StartDate: "2026-01-01"},
		{Scope: MMScopeSeries, Target: "H3", Discount: "0.8", StartDate: "2026-01-01"},
	} {
		in.OwnerType = MMOwnerOfficial
		_, err := SaveMMRule(cfg, in, "tester")
		require.NoError(t, err)
	}

	// 验收 2
	pv, err = PreviewMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false)
	require.NoError(t, err)
	cn, os_ := accountOf(pv, MMAccountCN), accountOf(pv, MMAccountOS)
	assert.Equal(t, "195005.5547", cn.ListTotal.Fixed(4))
	assert.Equal(t, "156006.8647", cn.SettleTotal.Fixed(4))
	assert.Equal(t, "19695.1612", os_.ListTotal.Fixed(4))
	assert.Equal(t, "15756.1290", os_.SettleTotal.Fixed(4))
	assert.True(t, pv.CanIssue, "%+v", pv.Checks)
	assert.Empty(t, pv.NeedConfirm)
	for _, c := range []string{"rows", "amount", "unmatched", "unbound", "fx", "import_overlap"} {
		assert.True(t, checkByCode(pv, c).Passed, c)
	}

	// 出账 v1
	res, err := IssueMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false, nil, "tester")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Version)
	assert.Len(t, res.BillIDs, 2)
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line_snap WHERE r_cust <> round(list_amount * q_cust, 6) AND abs(r_cust - list_amount*q_cust) >= 0.000001`))
	v1, err := LoadMMBatch(cfg, res.BatchID)
	require.NoError(t, err)
	assert.Equal(t, "issued", v1.Info.Status)
	assert.Equal(t, "156006.8647", accountOf(&MMBillPreview{Accounts: v1.Accounts}, MMAccountCN).SettleTotal.Fixed(4))
	assert.Len(t, v1.Lines, len(pv.Lines))

	// 出账后改折扣不影响已出账单（快照冻结）：11-25 起 M3-512k 改 7 折。
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Target: "MiniMax-M3-512k", Discount: "0.7", StartDate: "2026-11-25"}, "tester")
	require.NoError(t, err)
	again, err := LoadMMBatch(cfg, res.BatchID)
	require.NoError(t, err)
	assert.Equal(t, "156006.8647", accountOf(&MMBillPreview{Accounts: again.Accounts}, MMAccountCN).SettleTotal.Fixed(4), "快照不随规则变化")

	// 验收 3：11-21~24 仍 8 折，11-25 起 7 折（预览按新规则实时计算）。
	pv2, err := PreviewMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false)
	require.NoError(t, err)
	var e, l int
	for _, ln := range pv2.Lines {
		if ln.Model != "MiniMax-M3-512k" {
			continue
		}
		if ln.BizDate >= "2026-11-25" {
			l++
			assert.Equal(t, "0.7", ln.Q.Trim(4))
		} else if ln.BizDate >= "2026-11-21" {
			e++
			assert.Equal(t, "0.8", ln.Q.Trim(4))
		}
	}
	assert.Greater(t, l, 0)
	assert.Greater(t, e, 0)

	// 重出 v2：v1 作废但快照保留；差异对比可见折扣变化。
	res2, err := IssueMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false, nil, "tester")
	require.NoError(t, err)
	assert.Equal(t, 2, res2.Version)
	assert.Equal(t, []int64{res.BatchID}, res2.Voided)
	v1again, err := LoadMMBatch(cfg, res.BatchID)
	require.NoError(t, err)
	assert.Equal(t, "void", v1again.Info.Status)
	assert.Len(t, v1again.Lines, len(v1.Lines))
	diff, err := DiffMMBatches(cfg, res.BatchID, res2.BatchID)
	require.NoError(t, err)
	assert.Equal(t, 0, diff.Added+diff.Removed)
	assert.Greater(t, diff.Changed, 0)
	for _, r := range diff.Rows {
		assert.Equal(t, "MiniMax-M3-512k", r.Model)
		assert.GreaterOrEqual(t, r.BizDate, "2026-11-25")
	}

	// 导出 + 说明文本
	v2, err := LoadMMBatch(cfg, res2.BatchID)
	require.NoError(t, err)
	data, err := MMBuildCustomerWorkbook(v2)
	require.NoError(t, err)
	xf, err := excelize.OpenReader(strings.NewReader(string(data)))
	require.NoError(t, err)
	assert.Equal(t, []string{"按Key汇总", "国内按模型汇总", "海外按模型汇总", "国内明细", "海外明细"}, xf.GetSheetList())
	rows, err := xf.GetRows("国内明细")
	require.NoError(t, err)
	assert.Equal(t, mmCustomerHeaders, rows[mmDetailHeadRow-1][:12])
	assert.Equal(t, keyDataeyes, rows[mmDetailFirstRow-1][1], "Key ID 以字符串导出")
	assert.Equal(t, "数眼_2026-11_MiniMax消耗账单_v2.xlsx", MMCustomerExportName(v2.Info))
	assert.Contains(t, MMBillSummaryText(v2), "v2")

	// 审计：出账、作废、规则改动都有记录
	for _, a := range []string{"bill.issue", "bill.void", "rule.create", "key.bind", "customer.create"} {
		assert.Greater(t, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action=$1`, a), 0, a)
	}

	// 回写官方账单：原文件不覆盖，另存为（价格维护版）。
	orig := mmSampleFile(t, "11")
	origHash := fileSHA(t, orig)
	vals, err := MMComputeWriteBack(cfg, mustFileHash(t, orig))
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), MMWriteBackName(filepath.Base(orig)))
	require.NoError(t, MMWriteBackOfficial(orig, out, vals))
	assert.Equal(t, origHash, fileSHA(t, orig), "原文件不覆盖")
	assert.Contains(t, filepath.Base(out), "（价格维护版）.xlsx")
	wf, err := excelize.OpenFile(out)
	require.NoError(t, err)
	wrows, err := wf.GetRows("国内日模型明细", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	// 数眼的 Key 才有客户折扣（「其他」客户没配规则，必须留空而不是写 1.0）；官方折扣只对命中规则的行填写。
	hi := mmFindHeader(wrows)
	cols := mmMapColumns(wrows[hi])
	cell := func(r []string, field string) string {
		if i := cols[field]; i < len(r) {
			return r[i]
		}
		return ""
	}
	custFilled, offFilled, checked := 0, 0, 0
	for _, r := range wrows[hi+1:] {
		if cell(r, "cust_amt") != "" {
			custFilled++
			if cell(r, "key_id") == "ID:"+keyDataeyes && checked < 20 {
				checked++
				j, q, amt := MustMMDec(cell(r, "list")), MustMMDec(cell(r, "cust_rate")), MustMMDec(cell(r, "cust_amt"))
				assert.True(t, amt.Sub(j.Mul(q)).Abs().Cmp(MustMMDec("0.000001")) < 0, "回写的客户结算 = 结算原价 × 客户折扣")
			}
		}
		if cell(r, "off_amt") != "" {
			offFilled++
		}
	}
	assert.Equal(t, 145, custFilled, "Dataeyes 121 行 + dataeyes-2 24 行")
	assert.Greater(t, offFilled, 0)
	assert.Less(t, offFilled, 1058, "官方折扣没命中的行留空")
	assert.Greater(t, checked, 0)
}

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func mustFileHash(t *testing.T, p string) string { return fileSHA(t, p) }

func TestPGMMDeleteImportRecomputesKeyPeriodsAndAudits(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	_, results, err := mmImportNovember(t, cfg, false)
	require.NoError(t, err)
	require.NoError(t, DeleteMMImport(cfg, results[0].ImportID, "tester"))
	assert.Equal(t, 384, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`))
	assert.Equal(t, 14, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE last_period IS NULL`), "国内 Key 没有明细了")
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action='import.delete'`))
	assert.Error(t, DeleteMMImport(cfg, results[0].ImportID, "tester"))
}

// 账期重叠但不相同的两个批次（如先导了单月、又导了跨月累计）：同一天的消费会被记两次，出账必须阻断。
// （账期完全相同的不算重叠——那是同一个月的新版本，直接覆盖，见下一个用例。）
func TestPGMMOverlappingImportsBlockBilling(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	mk := func(hash, start, end string) *MMParsedFile {
		return &MMParsedFile{FileName: hash + ".xlsx", FileHash: hash, Sheets: []MMParsedSheet{{
			Account: "cn", Currency: "CNY", PeriodStart: start, PeriodEnd: end,
			Rows:      []MMRawLine{{SrcRow: 8, BizDate: "2026-11-02", KeyID: keyDataeyes, KeyName: "Dataeyes", Method: "m", Model: "MiniMax-M3-512k", List: MustMMDec("1")}},
			ListTotal: MustMMDec("1"), KeyCount: 1, ModelCount: 1}}}
	}
	_, err := MMImportSheet(cfg, mk("monthly", "2026-11-01", "2026-11-30"), MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)
	chk, err := MMCheckImport(cfg, "cumulative", "cn", "2026-10-01", "2026-11-30")
	require.NoError(t, err)
	assert.Nil(t, chk.Existing)
	assert.Empty(t, chk.Replaces)
	assert.Len(t, chk.Overlaps, 1, "导入前就能提示重叠")
	res, err := MMImportSheet(cfg, mk("cumulative", "2026-10-01", "2026-11-30"), MMImportOptions{Account: "cn", Actor: "t"})
	require.NoError(t, err)
	assert.Empty(t, res.Replaced, "账期不同的批次不会被自动覆盖")
	assert.Equal(t, 2, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_import`))

	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼", Currency: "CNY", FxRate: "7.2"}, "t")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, cust.ID, []string{keyDataeyes}, "t")
	require.NoError(t, err)
	pv, err := PreviewMMBill(cfg, cust.ID, "2026-11-01", "2026-11-30", false)
	require.NoError(t, err)
	assert.False(t, checkByCode(pv, "import_overlap").Passed)
	assert.False(t, pv.CanIssue)
}

// 官方每月给一份账单：同账户同账期再导入（哪怕是内容不同的新文件）是覆盖，不是累加。
// 账户级调账行没有 Key：不进 Key / 模型主数据，不算未绑定的 Key，但留在明细里供盈亏核算。
func TestPGMMReimportSameMonthReplacesAndKeepsAcctAdjust(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	imp := func(data []byte, name string, overwrite bool) (*MMImportResult, error) {
		pf, err := ParseMMBill(data, name)
		require.NoError(t, err)
		return MMImportSheet(cfg, pf, MMImportOptions{Account: MMAccountCN, Overwrite: overwrite, Actor: "tester"})
	}
	v1 := buildMMBillWithAcctAdjust(t, "国内日模型明细", "账单调整", "-15",
		[]interface{}{"2026-07-05", "ID:2072241799606313087", "ephone", "chatcompletion-v2", "MiniMax-M2", 1, 1, 2, "9", "9", "1", "0", "9", "计入"})
	r1, err := imp(v1, "网川云_2026年7月.xlsx", false)
	require.NoError(t, err)
	assert.Equal(t, 5, r1.RowCount)
	assert.Equal(t, 1, r1.AcctAdjustRows)
	assert.Equal(t, "-15.0000", r1.AcctAdjustNet)
	assert.Equal(t, 3, r1.Keys.New, "三个业务 Key；「未归属」不是 Key")
	assert.ElementsMatch(t, []string{"MiniMax-M3-512k", "MiniMax-M2"}, r1.NewModels, "「账单调整」不是模型")
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE key_id = '未归属'`))
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model WHERE model_name = '账单调整'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line WHERE key_id IS NULL AND flag = 'acct_adjust'`))

	// 同一份文件重复导入：仍要显式覆盖（幂等，不重复记账）。
	_, err = imp(v1, "网川云_2026年7月.xlsx", false)
	var dup *MMAlreadyImportedError
	require.ErrorAs(t, err, &dup)

	// 官方重新给了 7 月账单（调账金额变了、少了 ephone 的那行）：导入即覆盖。
	v2 := buildMMBillWithAcctAdjust(t, "国内日模型明细", "账单调整", "-20")
	pf2, err := ParseMMBill(v2, "网川云_2026年7月_更正.xlsx")
	require.NoError(t, err)
	chk, err := MMCheckImport(cfg, pf2.FileHash, MMAccountCN, "2026-07-01", "2026-07-31")
	require.NoError(t, err)
	assert.Nil(t, chk.Existing)
	require.Len(t, chk.Replaces, 1, "导入前就告知会覆盖哪个批次")
	assert.Equal(t, r1.ImportID, chk.Replaces[0].ID)
	assert.Empty(t, chk.Overlaps)

	r2, err := imp(v2, "网川云_2026年7月_更正.xlsx", false)
	require.NoError(t, err)
	require.Len(t, r2.Replaced, 1)
	assert.Equal(t, r1.ImportID, r2.Replaced[0].ID)
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_import`), "只剩新批次")
	assert.Equal(t, 4, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line`), "行数是新文件的，不是 5 + 4")
	var sum string
	require.NoError(t, openPG(t, cfg).QueryRow(`SELECT SUM(list_amount)::text FROM mm_bill_line`).Scan(&sum))
	assert.Equal(t, "230.0000", MustMMDec(sum).Fixed(4), "250 − 20")
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action='import.replace'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE key_id='2072241799606313087' AND last_period IS NULL`),
		"只在旧批次里出现过的 Key 保留在主数据里，但不再有消费账期")

	// 出账：调账行不算「未绑定的 Key」，行数守恒；盈亏核算里单列并冲抵。
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼"}, "t")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, cust.ID, []string{"2065349946021781603", "2067165316965737074"}, "t")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeDefault, Discount: "0.8"}, "t")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerOfficial, Scope: MMScopeModel, Target: "MiniMax-M3-512k", Discount: "0.78"}, "t")
	require.NoError(t, err)
	pv, err := PreviewMMBill(cfg, cust.ID, "2026-07-01", "2026-07-31", false)
	require.NoError(t, err)
	assert.True(t, checkByCode(pv, "rows").Passed, checkByCode(pv, "rows").Message)
	assert.True(t, checkByCode(pv, "amount").Passed)
	assert.True(t, checkByCode(pv, "unbound").Passed)
	assert.Equal(t, 1, pv.Counts.AcctAdjust)
	assert.Equal(t, 3, pv.Counts.Billed)
	assert.True(t, pv.CanIssue, "%+v", pv.Checks)

	rec, err := ComputeMMRecon(cfg, "2026-07-01", "2026-07-31")
	require.NoError(t, err)
	require.Len(t, rec.Accounts, 1)
	a := rec.Accounts[0]
	assert.Equal(t, "195.0000", a.Promised.Fixed(4))
	assert.Equal(t, "209.0000", a.Net.Fixed(4))
	assert.Equal(t, "-20.0000", a.AdjustAmount.Fixed(4))
	assert.Equal(t, "-6.0000", a.Outstanding.Fixed(4), "多收 14，调账退 20")
	assert.Equal(t, "200.0000", a.Settle.Fixed(4), "250 × 0.8")

	cov, err := ComputeMMCoverage(cfg, MMOwnerOfficial, 0, "2026-07-01", "2026-07-31")
	require.NoError(t, err)
	assert.Equal(t, 1, cov.TotalModels, "覆盖率不把「账单调整」当模型")

	// 回写官方账单：调账行不填折扣列，其余行照常。
	vals, err := MMComputeWriteBack(cfg, pf2.FileHash)
	require.NoError(t, err)
	assert.Len(t, vals[MMAccountCN], 3)
}

// 老版本把「未归属」导成了一个 Key、把「账单调整」导成了模型：升级后启动时自动修正。
func TestPGMMSchemaMigratesLegacyAcctAdjustKey(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	db := openPG(t, cfg)
	_, err := db.Exec(`INSERT INTO mm_key (key_id, latest_name) VALUES ('未归属','账户级调账'), ('2065349946021781603','wcnb')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO mm_model (model_name) VALUES ('账单调整'), ('MiniMax-M3-512k')`)
	require.NoError(t, err)
	var imp int64
	require.NoError(t, db.QueryRow(`INSERT INTO mm_bill_import (file_hash, account, currency, period, period_start, period_end, row_count, list_total)
		VALUES ('h','cn','CNY','2026-07-01~2026-07-31','2026-07-01','2026-07-31',2,85) RETURNING id`).Scan(&imp))
	_, err = db.Exec(`INSERT INTO mm_bill_line (import_id, biz_date, key_id, key_name_raw, model, list_amount, flag) VALUES
		($1,'2026-07-01','2065349946021781603','wcnb','MiniMax-M3-512k',100,'normal'),
		($1,'2026-07-31','未归属','账户级调账','账单调整',-15,'adjust')`, imp)
	require.NoError(t, err)

	require.NoError(t, EnsureMMSchema(cfg))
	require.NoError(t, EnsureMMSchema(cfg), "幂等")
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key WHERE key_id = '未归属'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_key`))
	assert.Equal(t, 0, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model WHERE model_name = '账单调整'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_model WHERE model_name = 'MiniMax-M3-512k'`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_bill_line WHERE key_id IS NULL AND flag = 'acct_adjust' AND list_amount = -15`))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action = 'migrate.acct_adjust'`))
}

// 旧版把总览页另一张表的金额存成了 overview_total：升级后启动时用原件重读并更正；文件里总览本来就对不上的不动。
func TestPGMMRepairOverviewTotalsFromUploadedFile(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	dir := t.TempDir()
	imp := func(data []byte, name string) (*MMParsedFile, *MMImportResult) {
		pf, err := ParseMMBill(data, name)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, pf.FileHash+".xlsx"), data, 0o644))
		res, err := MMImportSheet(cfg, pf, MMImportOptions{Account: MMAccountCN, Actor: "t"})
		require.NoError(t, err)
		return pf, res
	}
	_, good := imp(buildMMBillWithOverview(t, 250), "10月.xlsx")
	db := openPG(t, cfg)
	// 模拟旧版存下的错值（「已发后成本」）。
	_, err := db.Exec(`UPDATE mm_bill_import SET overview_total = 199.5 WHERE id = $1`, good.ImportID)
	require.NoError(t, err)
	// 另一个账期：文件自己的总览就写错了（260 ≠ 明细 250），不是读错。
	pf2, err := ParseMMBill(buildMMBillWithOverview(t, 260), "x.xlsx")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, pf2.FileHash+".xlsx"), buildMMBillWithOverview(t, 260), 0o644))
	bad, err := MMImportSheet(cfg, pf2, MMImportOptions{Account: MMAccountCN, PeriodStart: "2026-09-01", PeriodEnd: "2026-09-30", Actor: "t"})
	require.NoError(t, err)
	// 原件已不在服务器上的批次：不动。
	_, err = db.Exec(`INSERT INTO mm_bill_import (file_hash, account, currency, period, period_start, period_end, row_count, list_total, overview_total)
		VALUES ('gone','cn','CNY','2026-08-01~2026-08-31','2026-08-01','2026-08-31',1,10,7)`)
	require.NoError(t, err)

	n, err := RepairMMOverviewTotals(cfg, dir)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	read := func(where string, args ...interface{}) string {
		var v string
		require.NoError(t, db.QueryRow(`SELECT overview_total::text FROM mm_bill_import WHERE `+where, args...).Scan(&v))
		return MustMMDec(v).Fixed(4)
	}
	assert.Equal(t, "250.0000", read("id = $1", good.ImportID), "按原件更正")
	assert.Equal(t, "260.0000", read("id = $1", bad.ImportID), "文件里就是这个数，不改")
	assert.Equal(t, "7.0000", read("file_hash = 'gone'"))
	assert.Equal(t, 1, mmCount(t, cfg, `SELECT COUNT(*) FROM mm_audit_log WHERE action = 'import.repair_overview'`))

	n, err = RepairMMOverviewTotals(cfg, dir)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "幂等")

	// 更正后出账不再报总览不一致。（先删掉上面那个为了测试硬塞进 9 月账期的批次：它的明细日期其实在 10 月。）
	require.NoError(t, DeleteMMImport(cfg, bad.ImportID, "t"))
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼"}, "t")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, cust.ID, []string{"2065349946021781603", "2067165316965737074"}, "t")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeDefault, Discount: "0.8"}, "t")
	require.NoError(t, err)
	pv, err := PreviewMMBill(cfg, cust.ID, "2026-10-01", "2026-10-31", false)
	require.NoError(t, err)
	assert.True(t, checkByCode(pv, "amount").Passed)
	assert.True(t, checkByCode(pv, "overview").Passed)
	assert.True(t, pv.CanIssue)
	assert.Empty(t, pv.NeedConfirm)
}

// 折扣备注随快照冻结：出账后再改规则备注，已出账单不变；重出才带上新备注。
func TestPGMMCustNoteFrozenInSnapshot(t *testing.T) {
	cfg := testPG(t)
	require.NoError(t, EnsureMMSchema(cfg))
	pf, err := ParseMMBill(buildMMBillWithAcctAdjust(t, "国内日模型明细", "账单调整", "-15"), "7月.xlsx")
	require.NoError(t, err)
	_, err = MMImportSheet(cfg, pf, MMImportOptions{Account: MMAccountCN, Actor: "t"})
	require.NoError(t, err)
	cust, err := UpsertMMCustomer(cfg, MMCustomerInput{Name: "数眼"}, "t")
	require.NoError(t, err)
	_, err = BindMMKeys(cfg, cust.ID, []string{"2065349946021781603", "2067165316965737074"}, "t")
	require.NoError(t, err)
	_, err = SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeDefault, Discount: "0.8"}, "t")
	require.NoError(t, err)
	free, err := SaveMMRule(cfg, MMRuleInput{OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Kind: MMKindOverride,
		Target: "MiniMax-M3-512k", Discount: "0", StartDate: "2026-07-02", EndDate: "2026-07-02", Note: "官方免费体验"}, "t")
	require.NoError(t, err)

	notesOf := func(batchID int64) map[string]string {
		b, err := LoadMMBatch(cfg, batchID)
		require.NoError(t, err)
		out := map[string]string{}
		for _, l := range b.Lines {
			out[l.BizDate] = l.CustNote
		}
		return out
	}
	v1, err := IssueMMBill(cfg, cust.ID, "2026-07-01", "2026-07-31", false, nil, "t")
	require.NoError(t, err)
	want := map[string]string{"2026-07-01": "", "2026-07-02": "官方免费体验", "2026-07-03": ""}
	assert.Equal(t, want, notesOf(v1.BatchID))

	_, err = SaveMMRule(cfg, MMRuleInput{ID: free.ID, OwnerType: MMOwnerCustomer, CustomerID: cust.ID, Scope: MMScopeModel, Kind: MMKindOverride,
		Target: "MiniMax-M3-512k", Discount: "0", StartDate: "2026-07-02", EndDate: "2026-07-02", Note: "新品限时免费"}, "t")
	require.NoError(t, err)
	assert.Equal(t, want, notesOf(v1.BatchID), "已出账单的备注不跟着规则变")

	v2, err := IssueMMBill(cfg, cust.ID, "2026-07-01", "2026-07-31", false, nil, "t")
	require.NoError(t, err)
	assert.Equal(t, "新品限时免费", notesOf(v2.BatchID)["2026-07-02"])
	b2, err := LoadMMBatch(cfg, v2.BatchID)
	require.NoError(t, err)
	assert.Contains(t, MMBillSummaryText(b2), "    - 新品限时免费：MiniMax-M3-512k，2026-07-02，折扣 0，1 行，结算原价 100.0000，客户结算 0.0000")
	_, err = MMBuildCustomerWorkbook(b2)
	require.NoError(t, err)
}
