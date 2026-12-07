package billing

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

// pricedRow 一行日志的计费解析结果。
//
// 抽出来是为了让「主账单聚合」与「成本利润表按渠道聚合」共用同一份定价实现。
// 之前每处各写一遍分支的代价已经显现过：ratio 路径漏算缓存创建那一项，
// 在月账单上差了 311.97 元（7%）而无人察觉。同一口径只能有一份实现。
type pricedRow struct {
	// 用量（已按 usage_semantic 归一：uncached 是「未命中」量）
	Uncached     float64
	CacheRead    float64
	CacheWrite5m float64
	CacheWrite1h float64
	Output       float64
	Quota        float64

	// 官方美金刊例（该行的计价结果）
	OfficialUSD float64
	// ListOrigin 刊例来源（见 ListOrigin*）
	ListOrigin ListOrigin
	// BillingMode token | per_call | tiered_expr
	BillingMode string
	// BillingExpr 该行命中的阶梯表达式（非阶梯为空）
	BillingExpr string
	MatchedTier string
	// ExprUnitCurrency 表达式系数的计价币种：CNY / USD
	ExprUnitCurrency string
	// WebSearchCalls 网页搜索次数
	WebSearchCalls float64
	// ImagePerCallCount 按次计费时的调用次数
	ImagePerCallCount float64
	// PerCallCountUncertain 按次计费的行没能从日志反推出张数，已按 1 次计。
	// 调用方据此在账单备注里说明，避免客户拿「单价 × 用量」核对时对不上却不知道为什么。
	PerCallCountUncertain bool
	// HasCache 该行是否出现缓存用量
	HasCache bool
	// SiteRatioList 刊例是由日志自带的计费快照（表达式 / model_ratio / 按次价）算出的，
	// 即 quota = 刊例 × group_ratio 这条恒等式成立，该行可以直接按分组倍率结算。
	SiteRatioList bool

	// BaseUSD 按日志计价事实复算出的刊例里「单价 × 用量」能解释的那部分
	// （token 分项之和 / 表达式结果 / 按次价 × 次数），不含工具附加费与站点差额。
	BaseUSD float64
	// TokenUSD 五项 token 各自的美金分项，Rates 是本行适用的五项单价；
	// HasRates=false 表示本行不是按「单价 × token」计的（表达式、按次、任务），两者无意义。
	TokenUSD [5]float64
	Rates    TokenRates
	HasRates bool
	// DefaultedRates 本行确有用量、而日志没给对应缓存倍率、于是用了内置默认倍率的项。
	DefaultedRates [5]bool
	// WebSearchUSD 网页搜索附加费（已计入 OfficialUSD）；ToolUSD 其余工具附加费。
	WebSearchUSD float64
	ToolUSD      float64
	// WebSearchListedUSD 本行刊例里、账单 O 列（网页搜索次数 × 10 / 1000）会再加回来的那部分。
	WebSearchListedUSD float64
	// SiteAdjustUSD 站点实扣与上述复算结果的差额（美金刊例口径，正数 = 站点多扣）。
	// 非零说明这一行按日志倍率复算不出站点扣的数，差额已并入 OfficialUSD，由账单备注如实报出。
	SiteAdjustUSD float64
	// IsTask 任务计费行（视频/图片生成等异步任务的消费行）；TaskSeconds 取自 usage_facts.seconds。
	IsTask      bool
	TaskSeconds float64
	// Unpriced 这一行确实算不出刊例（没有任何计价依据），金额为 0，必须在账单上显式报出。
	Unpriced bool
}

// IsTaskQuotaAdjustment 该行是不是异步任务的额度调整行（退款或补扣结算），而不是一次消费。
//
// 判据是 other 里的 task_id 与 is_task，**不是** content 文本：
//   - 结算行（RecalculateTaskQuota）与退款行（RefundTaskQuota、midjourney 构图失败）
//     带 task_id、不带 is_task —— 它们是调整行；
//   - 任务的消费行带 is_task=true。有的站点版本在消费行上也写 task_id，
//     所以**只看 task_id 会把消费行误判成「补扣」**：额度进了调整项、刊例却是 0，
//     账单上这一行的金额就成了 0（视频生成的 32 条记录就是这样整批没入账的）；
//   - 退款（type=6）永远不是消费，哪怕它带着 is_task。
//
// 用 type 单值判会漏：补扣的结算行也是 type=2（与消费行同类型），所以两者都要看。
func IsTaskQuotaAdjustment(other, logType string) bool {
	hasTaskID, isTask := taskMarkers(other)
	if !hasTaskID {
		return false
	}
	return !isTask || strings.TrimSpace(logType) == "6"
}

// taskMarkers 取 other 里的两个任务标记：是否带 task_id、是否 is_task=true。
func taskMarkers(other string) (hasTaskID, isTask bool) {
	text := strings.TrimSpace(other)
	if text == "" {
		return false, false
	}
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(text), &data); err != nil || data == nil {
		return false, false
	}
	// 兼容数字与字符串两种写法：JSON 里的 id 可能是 123 也可能是 "123"，
	// 空串与 0 都当作「没有 task_id」。
	switch t := data["task_id"].(type) {
	case nil:
	case string:
		hasTaskID = strings.TrimSpace(t) != "" && strings.TrimSpace(t) != "0"
	default:
		hasTaskID = jsonNumber(t) != 0
	}
	return hasTaskID, jsonTruthy(data["is_task"])
}

// jsonTruthy 兼容 true / "true" / 1 三种写法。
func jsonTruthy(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "true") || strings.TrimSpace(t) == "1"
	case float64:
		return t != 0
	}
	return false
}

// taskSeconds 任务计费事实里的时长（other.usage_facts.seconds），没有则为 0。
// usage_facts 可能是对象，也可能是被序列化成字符串的 JSON。
func taskSeconds(other string) float64 {
	data := parseOtherJSON(strings.TrimSpace(other))
	if data == nil {
		return 0
	}
	switch facts := data["usage_facts"].(type) {
	case map[string]interface{}:
		return jsonNumber(facts["seconds"])
	case string:
		var m map[string]interface{}
		if json.Unmarshal([]byte(facts), &m) == nil {
			return jsonNumber(m["seconds"])
		}
	}
	return 0
}

// siteQuotaTolerance 站点实扣与复算额度之间允许的舍入误差（单位：quota）。
// 站点逐请求取整，正常偏差不到 1；再放一点相对量，免得超大请求的浮点尾数触发告警。
func siteQuotaTolerance(quota, computed float64) float64 {
	return math.Max(2, 1e-4*math.Max(quota, computed))
}

// QuotaAdjustmentDelta 额度调整行的带符号净额（单位：quota）。
//
// **正数表示退还**，调用方要用减法并入结算；这与日志里 quota 恒为正数的形态有关：
// 站内的退款日志（type=6）写的是 `quota = 退还额`（正数），补扣的结算行
// （type=2、delta>0）写的是 `quota = 补扣额`（正数）。所以方向必须靠 type 判，
// 不能指望 quota 的符号。
//
// 无法识别 type 时返回 0 并返回 false：宁可这行不冲抵（金额偏高、可被人工发现），
// 也不要按猜错的方向冲抵（金额偏低且看起来合理，没人会去查）。
func QuotaAdjustmentDelta(logType string, quota float64) (float64, bool) {
	switch strings.TrimSpace(logType) {
	case "6":
		// 退款：站点把预扣的额度还回来，净结算要减掉。
		return quota, true
	case "2":
		// 补扣结算行：任务是按预扣全额记的消费，这里把差额补上，净结算要加上。
		return -quota, true
	default:
		return 0, false
	}
}

// priceRow 解析并计价一行日志。
//
// model/group/other 与该行的 token 明细；at 是该请求发生的时刻——带 hour()
// 一类峰谷倍率的表达式必须按请求当时判断，不能用 now()。
func priceRow(model, other string, prompt, completion, cacheRead, cacheWrite5m, cacheWrite1h, quota float64,
	book *PriceBook, exchangeRate float64, preferPriceTable bool, exprSetting *BillingExprSetting, at time.Time) pricedRow {

	// 是否按次计费，由**日志自带的证据**决定，不靠模型名猜。
	//
	// 站点按次卖的模型会在 other 里写 model_price > 0，这就是最可靠的依据；
	// 而 model_price 取不到时返回 -1，取到 0 也是 0，两者都表示「站点这次不是按固定价计费的」。
	//
	// 原先的判据是 ImageBillingMode(model)=="per_call"，即「名字像 gpt-image* 就当按次」。
	// 那个启发式把 gpt-image-2.5-flare / -sunburst 误判成按次，于是跳过了 ratio 与表达式
	// 两条路径，而站点对它们并没有配固定价——最终刊例恒为 0，客户拿到账单发现这些模型白送。
	// 更隐蔽的是它不报错：0 会一路写进 AC 列，看起来只是「这个模型没价」。
	modelPrice := ParseModelPrice(other)
	perCall := modelPrice > 0
	_, isTask := taskMarkers(other)
	rowGroupRatio, hasGroupRatio := GroupRatioFromOther(other)

	semantic := RowUsageSemantic(model, UsageSemanticFromOther(other), prompt, cacheRead, cacheWrite5m, cacheWrite1h)
	uncached := UncachedInputTokens(prompt, cacheRead, cacheWrite5m, cacheWrite1h, semantic)
	wsCalls, wsPrice := ParseWebSearch(other)

	r := pricedRow{
		Uncached: uncached, CacheRead: cacheRead, CacheWrite5m: cacheWrite5m,
		CacheWrite1h: cacheWrite1h, Output: completion, Quota: quota,
		WebSearchCalls: wsCalls,
		ListOrigin:     ListOriginNone,
		// 表达式系数默认按美金计价；国产供应商家族在下面改成 CNY。
		ExprUnitCurrency: "USD",
		BillingMode:      ImageBillingMode(model),
		IsTask:           isTask,
	}
	if r.BillingMode == "" {
		r.BillingMode = "token"
	}
	r.HasCache = cacheRead != 0 || cacheWrite5m != 0 || cacheWrite1h != 0

	// baseUSD 是「单价 × 用量」能解释的刊例；工具附加费与站点差额在函数末尾另行并入。
	var baseUSD float64
	// siteScale 把本行刊例换回站点计费口径要乘的数：国产模型的刊例在下面除过汇率
	// （见各分支），与站点额度做恒等式核对时要乘回来；其余为 1。
	siteScale := 1.0
	// tokenPriced 本行走的是按 token 计价的路径（ratio 快照 / 价表），工具附加费只在这类行上单列。
	tokenPriced := false
	// setTokenRates 按五项单价计本行刊例，并留下分项与单价供账单的单价列使用。
	setTokenRates := func(rates TokenRates) {
		r.Rates, r.HasRates = rates, true
		r.TokenUSD = tokenListUSD(rates, uncached, cacheRead, completion, cacheWrite5m, cacheWrite1h)
		baseUSD = sum5(r.TokenUSD)
		tokenPriced = true
	}
	// priceByTable 没有日志计费快照时按价表计价；查不到价时本行记为未计价。
	priceByTable := func() {
		basePrice, _ := ResolvePrice(model, book, preferPriceTable, exchangeRate)
		// basePrice 为 nil 只表示「价表里查不到」，此时用阶梯表的低档价兜底。
		// 这里原本还判 basePrice.Source == "per_call"，但 ResolvePrice 已不再
		// 产出那个来源（按次与否改由日志的 model_price 决定），留着是死条件。
		if tier, ok := TieredModelPrices[model]; ok && basePrice == nil {
			basePrice = &ModelPrice{InputPerM: tier.Low[0], OutputPerM: tier.Low[1], Currency: "USD", Source: "tiered_low"}
		}
		if rates, ok := PriceTableRates(model, prompt, basePrice); ok {
			setTokenRates(rates)
		} else {
			tokenPriced = true
		}
	}

	// 表达式优先取日志自带的（计费当时生效的规则），其次取 options 表当前配置——
	// 但只有当日志自己既没有 expr_b64、也没有 model_ratio/completion_ratio 快照时，
	// 才允许回落到 options 表现在的配置。模型在账期内可能从 ratio 计费切换成
	// billing_expr 阶梯计费，若日志本身是切换前的 ratio 快照，绝不能套用「现在」的表达式，
	// 否则会把整条历史请求按今天才生效的计费口径重算，刊例严重失真。
	exprStr := ""
	rowModelRatio, rowCompletionRatio, _, hasRowRatio := ParseRowRatioPricing(other)
	// 只有按次计费的行才跳过表达式：按次卖的行刊例就是 model_price，不该再套
	// 按 token 计费的表达式。反过来，**不按次的行一律照走**——原先这里是
	// `imgMode != "per_call"`，让所有名字像图片的模型都被拦在表达式之外。
	//
	// 另一个例外是任务计费（视频/图片生成）且没有固定单次价的行：站点按「时长 × 分辨率档位」
	// 一类的任务事实计价（usage_facts），那些量不是 token，这里的表达式入参给不出来。
	// 这类行的刊例直接由站点恒等式还原：quota = 刊例 × group_ratio × QuotaPerCNY。
	taskByQuota := isTask && !perCall && hasGroupRatio && rowGroupRatio > 0 && quota > 0
	if !perCall && !taskByQuota {
		exprStr = ParseBillingExpr(other)
		if exprStr == "" && !hasRowRatio && exprSetting != nil {
			exprStr = exprSetting.Expr(model)
		}
		if exprStr != "" {
			r.BillingMode = BillingModeTieredExpr
		}
	}

	switch {
	case perCall:
		// 反推张数 n：日志 other 里没有 n 这个键，但站内计费式是
		//   quota = model_price × QuotaPerCNY × group_ratio × n
		// 反解即可。验算过一份真实日志：45000 / (0.12 × 500000 × 0.75) = 1。
		//
		// 反推不出接近整数的正数，说明这行日志的形态与上式不符（比如 group_ratio 缺失），
		// 此时**不猜**：退回 n = 1，并由调用方在备注里标明张数无法确认。
		// 猜错方向的代价不对称——猜大了向客户多收钱，比少收难解释得多。
		n := 1.0
		// 国产模型的按次价沿用原来的折扣路径（价表折扣 / 反推），不走「按倍率结算」：
		// 它们的倍率折扣口径是「倍率本身」而不是 倍率÷7（见 RatioDiscount），
		// 而这里的 model_price 没有按人民币归一，硬套会把金额放大一个汇率倍数。
		siteListed := VendorFamily(model) == ""
		if hasGroupRatio {
			est := quota / (modelPrice * QuotaPerCNY * rowGroupRatio)
			switch {
			case est >= 1 && math.Abs(est-math.Round(est)) < 1e-6:
				n = math.Round(est)
				r.SiteRatioList = siteListed
			case isTask && est > 0:
				// 任务的单次价会再乘时长、尺寸等系数，n 不是整数属正常：
				// 刊例按 model_price × 实际系数计（与站点扣费恒等），次数仍记 1 个任务。
				baseUSD = modelPrice * est
				r.SiteRatioList = siteListed
			default:
				r.PerCallCountUncertain = true
			}
		} else {
			r.PerCallCountUncertain = true
		}
		if baseUSD == 0 {
			baseUSD = modelPrice * n
		}
		r.ImagePerCallCount = n
		// 按次计费的固定美金价来自日志 model_price，是一份外部刊例。
		r.ListOrigin = ListOriginExternal

	case taskByQuota:
		baseUSD = quota / (QuotaPerCNY * rowGroupRatio)
		if VendorFamily(model) != "" {
			// 国产模型在站上按人民币报价，刊例统一落成美金口径（见下方表达式分支的说明）。
			baseUSD /= exchangeRate
			siteScale = exchangeRate
		}
		r.ImagePerCallCount = 1
		r.TaskSeconds = taskSeconds(other)
		r.MatchedTier = ParseMatchedTier(other)
		r.SiteRatioList = true
		// 任务价由站点自己的阶梯式算出，不是外部对标价。
		r.ListOrigin = ListOriginExpr

	case exprStr != "":
		img, imgO, ai, ao := ParseExtraTokens(other)
		// 表达式入参必须传原始 prompt，不是扣过缓存的 uncached：
		// BuildExprParams 内部会按表达式引用的子类变量扣一次，传 uncached 会扣两次，
		// 把缓存命中的请求算少，并让阶梯档位判断用错长度（跨 272000 阈值会判错档，
		// 单价差一倍）。与主库 BuildTieredTokenParams 同口径。
		//
		// 语义用本行实际的（含日志显式标记），与上面算 uncached 的是同一个：
		// 两处各推一遍的话，未命中列与表达式入参会对同一行给出两种口径。
		params := BuildExprParamsFor(semantic, prompt, completion,
			cacheRead, cacheWrite5m, cacheWrite1h, img, imgO, ai, ao, exprStr)
		res, err := RunBillingExpr(exprStr, params, at)
		if err != nil {
			// 表达式跑不通时回落到按量价表，宁可价格略有偏差也不整行失败。
			priceByTable()
			r.BillingMode = "token"
			r.ListOrigin = ListOriginExternal
		} else {
			baseUSD = res.USD / 1_000_000
			if VendorFamily(model) != "" {
				// 国产供应商家族的 billing_expr 系数是人民币、不是美元；这里先除回
				// exchangeRate，下游 OfficialListCNY = officialUSD * exchangeRate 才能正确
				// 换回原始人民币刊例，否则会被多乘一次汇率，把国产模型的"官方刊例"放大约 exchangeRate 倍。
				//
				// 注意这是载荷性写法，不是重复除法：OfficialUSD 必须是「美金」口径
				// （AC 列按美金、S 列再 ×汇率还原人民币），除去的这一层由下游乘回来。
				// 同一币种还要传给单价列（见 ExprUnitCurrency），否则单价列留着人民币数字
				// 被当成美金，AC 的「单价×用量」公式会整体放大 exchangeRate 倍。
				baseUSD /= exchangeRate
				siteScale = exchangeRate
				r.ExprUnitCurrency = "CNY"
			}
			r.BillingExpr = exprStr
			r.MatchedTier = res.MatchedTier
			r.SiteRatioList = true
			// 刊例由站内表达式算出，不是外部对标价：这一行不能参与折扣反推。
			r.ListOrigin = ListOriginExpr
		}

	case hasRowRatio:
		// 该请求当时是按 ModelRatio/CompletionRatio/CacheRatio 直接计费（未命中
		// billing_expr），系数换算方式与 fetchModelPricesFromDB 保持一致：
		// ratio=1 对应官方基准 $0.002/1K token（$2/MTok）。
		//
		// 五项单价全部取这一行日志自带的倍率（见 RowRatioRates）。缓存读、缓存创建
		// 都不能用内置倍数：曾经缓存创建漏算，月账单差了 311.97 元（7%）；
		// 缓存读按内置 0.1 倍算，又在 cache_ratio=0.05 的模型上多算了一倍。
		rates, defaulted := RowRatioRates(other, rowModelRatio, rowCompletionRatio)
		if VendorFamily(model) != "" {
			// 国产供应商家族的 ModelRatio 在这套系统里是按人民币报价（1 元=1 美金充值），
			// 先除回 exchangeRate，避免换回人民币时被多乘一次汇率。
			rates = rates.scaled(exchangeRate)
			siteScale = exchangeRate
		}
		setTokenRates(rates)
		// 只在这一行确有对应用量时才算「用了默认倍率」：没有缓存用量的行缺这个字段是常态。
		for i, usage := range [5]float64{0, cacheRead, 0, cacheWrite5m, cacheWrite1h} {
			r.DefaultedRates[i] = defaulted[i] && usage > 0
		}
		r.BillingMode = "token"
		r.SiteRatioList = true
		// ratio 快照的换算基准是官方锚点（ratio=1 → $2/MTok），算外部对标价。
		r.ListOrigin = ListOriginExternal

	default:
		priceByTable()
	}

	listUSD := baseUSD
	// wsListed 本行刊例里对应账单 O 列「网页搜索次数 × 10 / 1000」的那部分。
	wsListed := 0.0
	if tokenPriced {
		// 工具附加费只在按 token 计价的行上单列：表达式与按次计费的行，
		// 站点扣了多少由下面的恒等式核对兜住，不在这里重复加。
		if wsCalls > 0 {
			// 日志没给网页搜索单价时按 10 美金/千次计——账单 S 列的公式本来就是这么加的
			// （O×10/1000），刊例里不算这一项的话，页面摘要会比账单文件少一截。
			price := wsPrice
			if price <= 0 {
				price = 10
			}
			r.WebSearchUSD = wsCalls * price / 1000.0
			wsListed = wsCalls * 10 / 1000.0
		}
		r.ToolUSD = ParseToolSurchargeUSD(other)
		listUSD += r.WebSearchUSD + r.ToolUSD
		if listUSD > 0 && r.ListOrigin == ListOriginNone {
			r.ListOrigin = ListOriginExternal
		}
	}

	// 站点恒等式核对：刊例由日志计费快照算出的行，必有
	//   quota = 刊例 × group_ratio × QuotaPerCNY
	// 复算结果与站点实扣对不上时（超出逐请求取整的误差），以站点实扣为准，
	// 差额单独记进 SiteAdjustUSD——它会在账单备注里按「多扣 / 少扣」如实报出。
	//
	// 以站点实扣为准而不是以复算为准，是因为账单要回答的是「客户实际被扣了多少」；
	// 但差额绝不能被吞掉：它要么是日志没给明细的附加费（网页搜索等工具调用），
	// 要么说明复算口径有错（grok 的输入没扣缓存那次，差额高达 70%）。
	// 两种都得让人看见，而不是混进一个反推出来的折扣里。
	// 额度列缺失（quota 为 0）时无从核对，跳过：那种日志只能信复算结果。
	if r.SiteRatioList && hasGroupRatio && rowGroupRatio > 0 && quota > 0 {
		perUSD := QuotaPerCNY * rowGroupRatio * siteScale
		computed := listUSD * perUSD
		if diff := quota - computed; math.Abs(diff) > siteQuotaTolerance(quota, computed) {
			r.SiteAdjustUSD = diff / perUSD
			listUSD += r.SiteAdjustUSD
		}
		wsListed = wsCalls * 10 / 1000.0
	}

	r.BaseUSD = baseUSD
	r.OfficialUSD = listUSD
	// 账单的 S 列固定是 (AC + O×10/1000) × 汇率，所以 AC 里要扣掉 O 列会再加回来的那部分。
	r.WebSearchListedUSD = wsListed
	// 未计价 = 没有任何计价依据（既没有日志快照也查不到价表），不是「用量为 0」。
	r.Unpriced = listUSD <= 0 && !r.HasRates && !r.SiteRatioList
	return r
}
