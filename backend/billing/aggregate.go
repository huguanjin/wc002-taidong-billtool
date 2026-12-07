package billing

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SanitizedRowWriter 脱敏日志的行写入接口，由 excel_write.go / csv_write.go 实现。
type SanitizedRowWriter interface {
	WriteRow(row []string, cacheRead, cacheWrite5m, cacheWrite1h float64, details RowDetails) error
}

// SanitizedWriter 脱敏日志写出器：在 SanitizedRowWriter 基础上要求实现收尾关闭。
type SanitizedWriter interface {
	SanitizedRowWriter
	Close() error
}

// AggregateResult 汇总结果，附带推断出的账期与统计信息。
type AggregateResult struct {
	Rows          []*AggRow
	Month         int
	Year          int
	RowCount      int
	CacheHitRows  int
	WebSearchRows int
}

var cstLocation = time.FixedZone("CST", 8*3600)

// CSTLocation 北京时间固定时区。对外的入口：日期/时间一律按 +08:00 解释，
// 与容器时区无关（容器通常是 UTC，用 time.Local 会整体偏 8 小时、错切账期）。
func CSTLocation() *time.Location { return cstLocation }

// AggregateFromRows 对应 log_to_bill.py 的 aggregate_from_rows：逐行解析缓存/语义/计费，
// 按 (model, group) 聚合，同时可选地把展开缓存列后的脱敏行写给 sanitizedWriter。
//
// exprSetting 提供 options 表里的阶梯计费表达式（可为 nil）。命中表达式的模型，
// 其官方美金刊例直接由表达式算出，不再依赖 ModelRatio/ModelPrice 那套表。
//
// includeBilling 控制写给 sanitizedWriter 的 RowDetails 是否附带站点内部计费参数
// （见 BillingDetails），不影响聚合/账单逻辑。
func AggregateFromRows(rows [][]string, headers []string, book *PriceBook, exchangeRate float64, preferPriceTable bool, exprSetting *BillingExprSetting, includeBilling bool, sanitizedWriter SanitizedRowWriter) (*AggregateResult, error) {
	col := map[string]int{}
	for i, h := range headers {
		if h != "" {
			col[h] = i
		}
	}
	required := []string{"model_name", "group", "prompt_tokens", "completion_tokens"}
	var missing []string
	for _, name := range required {
		if _, ok := col[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("日志缺少列: %v；实际列: %v", missing, headers)
	}

	idxModel := col["model_name"]
	idxGroup := col["group"]
	idxPrompt := col["prompt_tokens"]
	idxCompletion := col["completion_tokens"]
	idxQuota, hasQuota := col["quota"]
	idxOther, hasOther := col["other"]
	idxCreated, hasCreated := col["created_at"]
	idxType, hasType := col["type"]

	// 聚合键包含「本次请求实际使用的分组倍率」：同一分组在账期内可能出现过
	// 多种倍率，而站内结算额 = 表达式美金 × 倍率，用一个折扣算不全这一组。
	// 倍率取自日志 other.group_ratio，按 4 位小数归桶以抗浮点误差。
	buckets := map[[3]string]*AggRow{}
	// 分组展示顺序仍按原始分组名的首次出现顺序。
	var groupOrder []string
	groupSeen := map[string]bool{}
	monthCounter := map[int]int{}
	yearCounter := map[int]int{}
	rowCount, cacheHitRows, webSearchRows := 0, 0, 0

	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		model := strings.TrimSpace(cellAt(row, idxModel))
		group := strings.TrimSpace(cellAt(row, idxGroup))
		if model == "" && group == "" {
			continue
		}
		prompt := ToFloat(cellAt(row, idxPrompt))
		completion := ToFloat(cellAt(row, idxCompletion))
		quota := 0.0
		if hasQuota {
			quota = ToFloat(cellAt(row, idxQuota))
		}
		other := ""
		if hasOther {
			other = cellAt(row, idxOther)
		}
		// 本次请求实际使用的分组倍率：分桶与结算都靠它。
		// 取不到时记 0，该行单独成桶并交回原有折扣逻辑，不硬套倍率结算。
		groupRatio, _ := GroupRatioFromOther(other)

		// 倍率归桶：0 表示日志没给 group_ratio，单独成一桶，不与其他倍率混。
		ratioBucket := ""
		if groupRatio > 0 {
			ratioBucket = strconv.FormatFloat(round(groupRatio, 4), 'f', -1, 64)
		}
		key := [3]string{model, group, ratioBucket}

		// 异步任务的结算/退款行：只把额度调整并进桶，不做任何计价，也不写进脱敏日志。
		//
		// 这些行不是新的消费——任务提交时已经按预扣全额记过一条消费日志了，
		// 它们只是把预扣调回真实值。所以 token 列、刊例、按次张数全部加 0：
		// 刊例代表「这次请求值多少钱」，退款不改变这个事实，改变的是最终结算了多少。
		// 混进刊例会连带污染折扣反推的分母，算出一个两边都不对的折扣。
		//
		// 放在这个位置（脱敏写出之前、时间解析之前）是刻意的：客户版脱敏日志里
		// 不该出现退款行——那是站点与用户之间的额度往来，属于商务决定（已确认：
		// 客户版只给消费明细，账单金额已含冲抵）。放在这里一处拦下，比在写出路径里
		// 再加一层过滤更难漏。
		logType := ""
		if hasType {
			logType = cellAt(row, idxType)
		}
		if IsTaskQuotaAdjustment(other, logType) {
			if delta, ok := QuotaAdjustmentDelta(logType, quota); ok {
				agg, exists := buckets[key]
				if !exists {
					agg = &AggRow{
						Model: model, Group: bucketGroupKey(group, ratioBucket, model),
						KeyGroup: group, GroupRatio: round(groupRatio, 4),
					}
					buckets[key] = agg
					if !groupSeen[group] {
						groupSeen[group] = true
						groupOrder = append(groupOrder, group)
					}
				}
				agg.QuotaDelta += delta
				agg.HasQuotaAdjustment = true
				// Rows 刻意不加：它不是一次请求，混进「请求行数」会让客户以为
				// 这个模型多了一次调用。
			}
			// 无论是否识别出 type，都不继续走下面的计价与写出分支。
			continue
		}

		// 缓存列与 other 里都可能记着缓存量，取用规则见 rowCacheTokens。
		cacheRead, cacheWrite5m, cacheWrite1h := rowCacheTokens(row, col, other)

		// 该请求发生的时间：日志的 created_at 是 Unix 秒。出账面对历史日志，
		// 带 hour() 一类的表达式必须按请求当时的时刻判断（见 RunBillingExpr）。
		at := time.Now()
		if hasCreated {
			if ts, ok := parseUnixTimestamp(cellAt(row, idxCreated)); ok && ts > 0 {
				at = time.Unix(ts, 0)
			}
		}

		// 计费口径统一走 priceRow（见 rowpricing.go）：主账单与成本利润表共用同一份实现，
		// 分支语义只在一处维护。这里只负责把它算出的结果并进桶。
		pr := priceRow(model, other, prompt, completion,
			cacheRead, cacheWrite5m, cacheWrite1h, quota,
			book, exchangeRate, preferPriceTable, exprSetting, at)

		if pr.WebSearchCalls > 0 {
			webSearchRows++
		}
		if pr.HasCache {
			cacheHitRows++
		}
		if sanitizedWriter != nil {
			details := ParseRowDetails(other, includeBilling)
			details.UncachedInputTokens = pr.Uncached
			details.WebSearchCalls = pr.WebSearchCalls
			if err := sanitizedWriter.WriteRow(row, cacheRead, cacheWrite5m, cacheWrite1h, details); err != nil {
				return nil, err
			}
		}
		agg, exists := buckets[key]
		if !exists {
			// Group 是「含倍率层级」的桶键，折扣、结算、备注都按它查；
			// KeyGroup 保留原分组名供展示与价表折扣匹配（见 bucketGroupKey）。
			agg = &AggRow{
				Model: model, Group: bucketGroupKey(group, ratioBucket, model),
				KeyGroup: group, GroupRatio: round(groupRatio, 4),
			}
			buckets[key] = agg
			if !groupSeen[group] {
				groupSeen[group] = true
				groupOrder = append(groupOrder, group)
			}
		}
		// 累加统一走 addPriced：主账单与成本利润表共用，新加的口径不会只在一边生效。
		agg.addPriced(pr)
		rowCount++

		if hasCreated {
			if ts, ok := parseUnixTimestamp(cellAt(row, idxCreated)); ok && ts > 0 {
				dt := time.Unix(ts, 0)
				if dt.After(agg.LastAt) {
					agg.LastAt = dt
				}
				dt = dt.In(cstLocation)
				monthCounter[int(dt.Month())]++
				yearCounter[dt.Year()]++
			}
		}
	}

	if len(buckets) == 0 {
		return nil, fmt.Errorf("没有可汇总的日志行")
	}

	groupRank := map[string]int{}
	for i, g := range groupOrder {
		groupRank[g] = i
	}
	result := make([]*AggRow, 0, len(buckets))
	for _, agg := range buckets {
		result = append(result, agg)
	}
	// 排序键是 KeyGroup（原始分组名）而不是 Group：Group 现在是含倍率的桶键
	// （如 "AWS-专供分组|4.62"），拿它去查 groupRank 一律查不到、全为 0，
	// 结果退化成只按模型名排——同一分组的行被别的分组插在中间，
	// 客户看到「标识一、标识二、又回到标识一」。
	//
	// 同一个分组拆出的多个倍率桶排在一起，桶内按倍率、再按模型名，保证顺序稳定。
	sort.Slice(result, func(i, j int) bool {
		ri, rj := groupRank[result[i].KeyGroup], groupRank[result[j].KeyGroup]
		if ri != rj {
			return ri < rj
		}
		if result[i].KeyGroup != result[j].KeyGroup {
			return result[i].KeyGroup < result[j].KeyGroup
		}
		if result[i].GroupRatio != result[j].GroupRatio {
			return result[i].GroupRatio < result[j].GroupRatio
		}
		return result[i].Model < result[j].Model
	})
	markRatioAmbiguous(result)
	separateDiscountKeys(result)

	month := mostCommon(monthCounter)
	if month == 0 {
		month = int(time.Now().In(cstLocation).Month())
	}
	year := mostCommon(yearCounter)
	if year == 0 {
		year = time.Now().In(cstLocation).Year()
	}

	return &AggregateResult{
		Rows: result, Month: month, Year: year,
		RowCount: rowCount, CacheHitRows: cacheHitRows, WebSearchRows: webSearchRows,
	}, nil
}

// bucketGroupKey 账单桶的折扣键：分组 + 倍率（+ 国产标记）。
//
// 必须是复合键，否则同分组的不同倍率会共用同一个折扣，整组金额取决于第一行是哪个模型——
// 不可复现的错误。国产模型的折扣口径与海外不同（倍率本身 vs 倍率÷7），同一分组里若两类模型
// 共用一个桶键，折扣会被先出现的那类决定，所以单独成键、各算各的。
//
// 消费行与退款行都用它建桶：桶是先由哪一种行建出来的，键都得一样，
// 否则「上月提交、本月退款」的桶会落在一个不带倍率的键上，与同分组的其他桶串折扣。
func bucketGroupKey(group, ratioBucket, model string) string {
	if ratioBucket == "" {
		return group
	}
	key := group + "|" + ratioBucket
	if VendorFamily(model) != "" {
		key += "|cny"
	}
	return key
}

// markRatioAmbiguous 标出「同一个 (分组, 模型) 在账期内出现过多种倍率」的行（见 AggRow.RatioAmbiguous）。
// 按倍率的种数判而不是按行数：成本利润表里同一个桶还会按渠道再拆，行数多不代表倍率多。
func markRatioAmbiguous(rows []*AggRow) {
	ratios := map[[2]string]map[float64]bool{}
	for _, a := range rows {
		k := [2]string{a.KeyGroup, a.Model}
		if ratios[k] == nil {
			ratios[k] = map[float64]bool{}
		}
		ratios[k][a.GroupRatio] = true
	}
	for _, a := range rows {
		a.RatioAmbiguous = len(ratios[[2]string{a.KeyGroup, a.Model}]) > 1
	}
}

// separateDiscountKeys 让结算口径不同的桶不共用折扣键。
//
// 折扣是按 Group 键解析的，同一「分组|倍率」下的各模型共用一个折扣，而且**先定下来的是
// 倍率折扣**（见 ComputeGroupDiscounts）。只要键上有一个按分组倍率结算的桶，同键的其他桶
// 就都跟着用倍率折扣——哪怕它们并不满足那条恒等式。两类桶必须分开：
//
//   - 含额度调整（任务退款/补扣）的桶：要按「净额 ÷ 刊例」单独结算。共用的话这一桶的退款
//     等于没退，账单比站点实扣多收恰好等于退款额的钱。按模型单独成键。
//   - 刊例不是整桶来自日志计费快照的桶（按次张数反推不出来、other 解析失败只能查价表…）：
//     它们的刊例没有和站点扣费对过，直接套倍率折扣金额就不对。挪到同一个「|ext」键上，
//     彼此之间仍按原来的办法合并反推。
//
// 键上本来就没有倍率结算桶时什么都不动：整组一起反推，与以前一致。
func separateDiscountKeys(rows []*AggRow) {
	ratioKeys := map[string]bool{}
	for _, a := range rows {
		if a.HasRatioDiscount() {
			ratioKeys[a.Group] = true
		}
	}
	for _, a := range rows {
		switch {
		case a.HasQuotaAdjustment:
			a.Group += "|adj|" + a.Model
		case ratioKeys[a.Group] && !a.HasRatioDiscount():
			a.Group += "|ext"
		}
	}
}

// ExtractDistinctModels 提取日志中出现的去重模型名（按名称排序），用于生成账单前
// 检查价格覆盖情况，不做完整聚合。
func ExtractDistinctModels(headers []string, rows [][]string) ([]string, error) {
	col := map[string]int{}
	for i, h := range headers {
		if h != "" {
			col[h] = i
		}
	}
	idxModel, ok := col["model_name"]
	if !ok {
		return nil, fmt.Errorf("日志缺少列: [model_name]；实际列: %v", headers)
	}

	seen := map[string]bool{}
	var models []string
	for _, row := range rows {
		model := strings.TrimSpace(cellAt(row, idxModel))
		if model == "" || seen[model] {
			continue
		}
		seen[model] = true
		models = append(models, model)
	}
	sort.Strings(models)
	return models, nil
}

// ExtractDistinctGroups 提取日志中出现的去重分组标识（按名称排序），
// 供出账前勾选「国产/站内定价」分组——分组名是客户自己的业务分组，
// 事先无法枚举，只能从待出账的日志里现取。
func ExtractDistinctGroups(headers []string, rows [][]string) ([]string, error) {
	col := map[string]int{}
	for i, h := range headers {
		if h != "" {
			col[h] = i
		}
	}
	idxGroup, ok := col["group"]
	if !ok {
		return nil, fmt.Errorf("日志缺少列: [group]；实际列: %v", headers)
	}

	seen := map[string]bool{}
	var groups []string
	for _, row := range rows {
		group := strings.TrimSpace(cellAt(row, idxGroup))
		if group == "" || seen[group] {
			continue
		}
		seen[group] = true
		groups = append(groups, group)
	}
	sort.Strings(groups)
	return groups, nil
}

func containsString(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func parseUnixTimestamp(v string) (int64, bool) {
	s := strings.TrimSpace(v)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return int64(f), true
}

// mostCommon 返回出现次数最多的键；0 表示无数据（与 Python most_common 语义近似，
// 计数相同时的平局顺序不保证与 Python 完全一致，属可接受的边缘差异）。
func mostCommon(counter map[int]int) int {
	best, bestCount := 0, -1
	for k, c := range counter {
		if c > bestCount {
			best, bestCount = k, c
		}
	}
	return best
}
