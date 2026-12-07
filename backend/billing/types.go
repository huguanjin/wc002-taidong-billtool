package billing

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ModelPrice 单模型单价（已换算为 USD/MTok）。
type ModelPrice struct {
	InputPerM  float64
	OutputPerM float64
	Currency   string // USD | CNY
	Source     string
	Category   string
	Channel    string
}

// AggRow 按 (模型, 分组) 汇总的一行。
type AggRow struct {
	Model        string
	Group        string
	Uncached     float64
	CacheRead    float64
	Output       float64
	CacheWrite5m float64
	CacheWrite1h float64
	Quota        float64
	Rows         int
	// 按请求累计的官方美金刊例（含阶梯价与 web_search）
	OfficialUSD    float64
	WebSearchCalls float64
	// 图片按次计费的调用次数；按量图片模型此字段为 0
	ImagePerCallCount float64
	BillingMode       string // token | per_call | tiered_expr
	// BillingExpr 该模型的阶梯计费表达式（来自日志 other.expr_b64 或 options 表）；
	// 非阶梯模型为空。
	BillingExpr string
	// ExprTiers 本账期内表达式命中的档位名集合（按首次命中顺序），
	// 用于在账单里说明这行的刊例由哪几档混合而成。
	ExprTiers []string
	// LastAt 本行最后一次请求发生的时刻（日志 created_at），为零值表示日志没有该列。
	// 折算表达式单价时必须用它，而不是出账时刻——deepseek-v4.1-flash 这类
	// 表达式带 hour("Asia/Shanghai") 峰谷倍率，用 now() 会得到与账期无关的单价。
	LastAt time.Time
	// KeyGroup 原始分组标识，用于账单展示（C 列）与价表折扣匹配。
	// 与 Group 的区别：Group 可能是「分组+倍率」的复合键（见 GroupRatio），
	// 而 KeyGroup 始终是日志里那个原始分组名。
	KeyGroup string
	// GroupRatio 本桶实际使用的分组倍率（日志 other.group_ratio）。
	//
	// 必须把它纳入聚合维度：同一个分组在账期内可能出现过多种倍率（换套餐、
	// 渠道切换、GroupGroupRatio 变更、共享分组被多个套餐使用），而站内结算额是
	// 「表达式美金 × 本次倍率」，用单一折扣无法把这组账算对。0 表示日志没给该字段。
	GroupRatio float64
	// SiteListRows 本桶中刊例来自日志计费快照（表达式 / model_ratio）的行数，
	// 与 Rows 相等才说明整桶都满足 quota = 刊例 × group_ratio（见 HasRatioDiscount）。
	SiteListRows int
	// ListOrigin 本行 OfficialUSD 的来源（见 ListOrigin* 常量）。
	// 只有外部对标价才能当折扣反推的分母；站内公式自算出来的数字反推不出商务折扣。
	ListOrigin ListOrigin
	// ExprUnitCurrency 表达式系数的计价币种："CNY" 表示该模型在站上按人民币报价
	// （1元=1美金的充值比例，系数 p*1 就是「每百万 1 元」），"USD" 表示系数本身即美金。
	//
	// 这个标记只影响单价列与 AC 列的显示换算：账单模板的单价列表头写的是
	// 「美金/百万token」，人民币系数原样填进去，客户按美金读会虚高 7 倍，
	// 且 AC 列公式（单价×用量）会连带把总金额放大约汇率倍。
	// 聚合口径（OfficialUSD 已折算成美金、×汇率还原人民币）与它无关。
	ExprUnitCurrency string
	// QuotaDelta 本桶内**额度调整行**的净额，单位与 Quota 相同（quota 计数）。
	//
	// 额度调整行指异步任务的结算与退款日志（other 里带 task_id）：任务提交时按预扣
	// 全额记一条消费日志，完成或失败后再补一条差额/退款日志。这些行**不是**新的消费，
	// 只是把预扣的额度调回真实值，所以：
	//   - 正数表示站点退还给用户（type=6 退款），净结算要减掉它；
	//   - 负数表示补扣（type=2 的 delta>0 结算行），净结算要加上它。
	//
	// 它们绝不能累加进 Quota / OfficialUSD / 各 token 列：刊例代表「这次请求本来就
	// 值多少钱」，退款不改变这个事实，改变的是最终结算了多少。混进刊例会连带污染
	// 折扣反推的分母（见 HasRatioDiscount 的说明）。
	QuotaDelta float64
	// HasQuotaAdjustment 本桶是否含额度调整行。
	// 含退款时 HasRatioDiscount 的恒等式不成立，该桶必须退出「按精确倍率结算」那条路。
	HasQuotaAdjustment bool

	// ---- 以下字段把「刊例是怎么来的」拆开记，供账单的单价列、AC 列与备注使用 ----

	// TokenUSD 五项 token 的美金分项合计（顺序同 TokenRates.array），RatedRows 是按
	// 「单价 × token」计价的行数。RatedRows == Rows 时，单价列取 分项 ÷ 用量 得到的
	// **实际生效单价**，AC 的「单价 × 用量」公式才能还原刊例。
	//
	// 单价列不能再去查价表：价表只有输入/输出两个价，缓存读、缓存创建只能按固定倍数推，
	// 遇到站点另配了缓存倍率的模型（cache_ratio=0.05），账单会比站点实扣多出一倍的缓存费。
	TokenUSD  [5]float64
	RatedRows int
	// UnitRates 各项首次出现的单价：某项整月没有用量时，单价列仍显示它而不是 0。
	// rateFromUsage 标出该单价是否来自确有用量的行；UnitRatesMixed 表示账期内单价变过。
	UnitRates      [5]float64
	rateFromUsage  [5]bool
	rateSeen       [5]bool
	UnitRatesMixed bool
	// DefaultedRateRows 日志没给缓存倍率、按内置默认倍率（0.1 / 1.25 / 2）计价的行数。
	DefaultedRateRows int
	// AdjustUSD 刊例里既不是「单价 × 用量」、也不是 O 列网页搜索的那部分：
	// 工具附加费、网页搜索单价与 10 美金/千次的差、以及站点实扣与复算的差额。
	// 它会作为一个显式的加项出现在 AC 列，并在备注里拆开说明。
	AdjustUSD float64
	// WebSearchListedUSD 刊例里对应 O 列「网页搜索次数 × 10 / 1000」的那部分（S 列公式会再加回来）。
	WebSearchListedUSD float64
	// ToolUSD 日志 tool_surcharges 里网页搜索以外的工具附加费。
	ToolUSD float64
	// SiteSurcharge* 站点实扣**高于**按日志倍率复算的行数与差额（多为日志没给明细的工具调用）；
	// SiteShort* 站点实扣**低于**复算的行数与差额（正数）。两者都已按站点实扣入账。
	SiteSurchargeRows int
	SiteSurchargeUSD  float64
	SiteShortRows     int
	SiteShortUSD      float64
	// TaskRows 任务计费（视频/图片生成）的消费行数；TaskSeconds 是它们的时长合计。
	TaskRows    int
	TaskSeconds float64
	// UnpricedRows 没有任何计价依据的行数；UnpricedQuota 是这些行的站点实扣额度。
	UnpricedRows  int
	UnpricedQuota float64
	// RatioAmbiguous 同一个 (分组, 模型) 在账期内出现过多种倍率、被拆成了多行，
	// C 列要带上倍率才分得清（见 DisplayGroup）。
	RatioAmbiguous bool
}

// addPriced 把一行日志的计价结果并进本桶。
//
// 主账单（AggregateFromRows）与成本利润表（AggregateCostByChannel）都走这一处：
// 两边各写一遍累加的话，新加的字段迟早只在一边生效——成本表里的行曾经就没累加
// SiteListRows，同一个桶在两张表上走了两条不同的折扣路径。
func (a *AggRow) addPriced(pr pricedRow) {
	if a.Rows == 0 {
		// 计费模式与币种以第一条消费行为准（桶可能是先被退款行建出来的）。
		a.BillingMode = pr.BillingMode
		a.ExprUnitCurrency = pr.ExprUnitCurrency
	} else if pr.ExprUnitCurrency == "CNY" {
		// 币种要一致：只要有一行是人民币系数，这一桶的单价列就得按人民币归一，
		// 否则单价列会混着两种量纲的数字，客户没法读。
		a.ExprUnitCurrency = "CNY"
	}
	// 同一 (模型,分组) 内可能混着两种口径：账期中途从 ratio 计费切到表达式，
	// 或表达式降级行按价表算。整桶来源只有在完全一致时才可信，
	// 不一致就记成 mixed，让折扣反推跳过这一桶而不是用半截分母算出个错数。
	a.ListOrigin = mergesListOrigin(a.ListOrigin, pr.ListOrigin)
	if pr.BillingExpr != "" {
		a.BillingExpr = pr.BillingExpr
	}
	if pr.MatchedTier != "" && !containsString(a.ExprTiers, pr.MatchedTier) {
		a.ExprTiers = append(a.ExprTiers, pr.MatchedTier)
	}
	a.Uncached += pr.Uncached
	a.CacheRead += pr.CacheRead
	a.Output += pr.Output
	a.CacheWrite5m += pr.CacheWrite5m
	a.CacheWrite1h += pr.CacheWrite1h
	a.Quota += pr.Quota
	a.OfficialUSD += pr.OfficialUSD
	a.WebSearchCalls += pr.WebSearchCalls
	a.ImagePerCallCount += pr.ImagePerCallCount
	a.Rows++
	if pr.SiteRatioList {
		a.SiteListRows++
	}

	if pr.HasRates {
		a.RatedRows++
		usage := [5]float64{pr.Uncached, pr.CacheRead, pr.Output, pr.CacheWrite5m, pr.CacheWrite1h}
		for i, rate := range pr.Rates.array() {
			a.TokenUSD[i] += pr.TokenUSD[i]
			used := usage[i] > 0
			switch {
			case !a.rateSeen[i], used && !a.rateFromUsage[i]:
				// 优先记「确有用量的行」的单价：没有用量的行可能带着默认倍率。
				a.UnitRates[i], a.rateSeen[i], a.rateFromUsage[i] = rate, true, used
			case used && math.Abs(rate-a.UnitRates[i]) > 1e-9:
				a.UnitRatesMixed = true
			}
		}
	}
	for _, d := range pr.DefaultedRates {
		if d {
			a.DefaultedRateRows++
			break
		}
	}
	a.WebSearchListedUSD += pr.WebSearchListedUSD
	a.AdjustUSD += pr.OfficialUSD - pr.BaseUSD - pr.WebSearchListedUSD
	a.ToolUSD += pr.ToolUSD
	switch {
	case pr.SiteAdjustUSD > 0:
		a.SiteSurchargeRows++
		a.SiteSurchargeUSD += pr.SiteAdjustUSD
	case pr.SiteAdjustUSD < 0:
		a.SiteShortRows++
		a.SiteShortUSD -= pr.SiteAdjustUSD
	}
	if pr.IsTask {
		a.TaskRows++
		a.TaskSeconds += pr.TaskSeconds
	}
	if pr.Unpriced {
		a.UnpricedRows++
		a.UnpricedQuota += pr.Quota
	}
}

// UnitListUSD 刊例里应当由「单价 × 用量」还原的那部分：总刊例减去显式加项（AdjustUSD）
// 与 O 列网页搜索。没有任何加项时就是 OfficialUSD 本身。
func (a *AggRow) UnitListUSD() float64 {
	return a.OfficialUSD - a.AdjustUSD - a.WebSearchListedUSD
}

// EffectiveRates 本桶实际生效的五项单价（美金/百万 token）：分项美金 ÷ 用量。
//
// ok=false 表示本桶不是整桶按「单价 × token」计价的（含表达式、按次、任务行，或有行缺价），
// 这时没有单价可言。某项没有用量时取首次出现的单价（见 UnitRates）。
//
// 账期内单价变过时这里得到的是按用量加权的平均值——它不是任何一天的牌价，
// 但「单价 × 用量」能精确还原刊例，这正是单价列存在的意义。
func (a *AggRow) EffectiveRates() (TokenRates, bool) {
	if a.Rows == 0 || a.RatedRows != a.Rows {
		return TokenRates{}, false
	}
	usage := [5]float64{a.Uncached, a.CacheRead, a.Output, a.CacheWrite5m, a.CacheWrite1h}
	var out [5]float64
	for i := range out {
		out[i] = a.UnitRates[i]
		if usage[i] > 0 {
			// 取 10 位小数：0.2 这类牌价不会因为浮点累加显示成 0.19999999999999998，
			// 而百亿级用量下由此带来的金额误差仍在 1e-6 美金以内。
			out[i] = round(a.TokenUSD[i]/usage[i]*1_000_000, 10)
		}
	}
	return TokenRates{out[0], out[1], out[2], out[3], out[4]}, true
}

// ExprUnitDivisor 表达式单价列落成「美金/百万token」要除的数：
// 人民币计价的系数除汇率，美金计价的不除。汇率缺失时按 1 处理（等于不换算），
// 宁可显示原值也不要把行弄成 0 单价。
func (a *AggRow) ExprUnitDivisor(exchangeRate float64) float64 {
	if a.ExprUnitCurrency != "CNY" || exchangeRate <= 0 {
		return 1
	}
	return exchangeRate
}

// HasRatioDiscount 该行能否直接按「本次请求实际使用的分组倍率」结算。
//
// 成立的前提是这一桶的刊例**全部来自日志自带的计费快照**（阶梯表达式、model_ratio
// 倍率、按次价），因为站内的 quota 就是由同一份快照算出来的：
//
//	quota = 刊例USD × GroupRatio × QuotaPerCNY
//
// 于是 结算额 = OfficialUSD × 汇率 × (GroupRatio / 汇率) = quota / QuotaPerCNY，
// 与站内实收逐行严格相等。折扣取的是日志里记的分组倍率——站点的配置值，
// 不是拿「结算 ÷ 刊例」倒推出来的数：倒推值永远和结算额自洽，校验不了任何东西。
//
// 刊例取自价表/官网价的行不满足这个关系（它们的 GroupRatio 与「对标价」之间没有
// 这种推导关系），硬套会把金额算错，所以返回 false 交回原逻辑。
//
// 桶内含额度调整（任务退款/补扣）时同样返回 false：那个恒等式的两边一边用 quota、
// 一边用 OfficialUSD，退款只会动 quota（净额变了而刊例没变），等式立刻不成立。
// 硬按倍率结算会让这一桶少收/多收恰好等于退款额的钱，而且看起来一切正常。
// 交回反推路径后，结算系数会由「净结算 / 刊例人民币」算出，账实重新相符。
func (a *AggRow) HasRatioDiscount() bool {
	if a.HasQuotaAdjustment || a.GroupRatio <= 0 {
		return false
	}
	if a.exprBilled() {
		return true
	}
	return a.Rows > 0 && a.SiteListRows == a.Rows
}

// exprBilled 本桶按站内阶梯表达式计费。
func (a *AggRow) exprBilled() bool {
	return a.BillingMode == BillingModeTieredExpr && a.BillingExpr != ""
}

// IsCNYListed 该模型在站上按人民币报价（与 priceRow 里换算币种用同一个判据）。
func (a *AggRow) IsCNYListed() bool {
	return VendorFamily(a.Model) != ""
}

// RatioDiscount 本次请求实际使用倍率对应的折扣。
//
// 海外模型：倍率 / DiscountBaseFactor（倍率 1 对应折扣 1/7，见 group_ratio_source.md）。
// 国产模型：倍率本身。配置价格时 1 倍率就是官方原价（人民币），所以 0.75 倍率
// 显示给客户就是 75 折，不再除汇率基数。
func (a *AggRow) RatioDiscount() float64 {
	if a.IsCNYListed() {
		return a.GroupRatio
	}
	return a.GroupRatio / DiscountBaseFactor
}

// DisplayGroup 账单 C 列展示用的分组名。
//
// 同一分组下出现多种倍率时会被拆成多行，光看「Codex」两行会困惑，
// 因此把倍率缀在名字后面（Codex(0.4)）让客户能对上号。
//
// 按 token 倍率计费的海外模型只在确实被拆成多行时才带后缀（RatioAmbiguous）：
// 这类行原本不带，客户已经按「分组名」核对过，倍率唯一时保持原样。
func (a *AggRow) DisplayGroup() string {
	if !a.HasRatioDiscount() {
		return a.KeyGroup
	}
	if !a.exprBilled() && !a.IsCNYListed() && !a.RatioAmbiguous {
		return a.KeyGroup
	}
	return fmt.Sprintf("%s(%s)", a.KeyGroup, trimRatio(a.GroupRatio))
}

// trimRatio 倍率转成展示文本：去掉多余的 0（0.4000 → 0.4，1.0000 → 1）。
func trimRatio(r float64) string {
	return strconv.FormatFloat(r, 'f', -1, 64)
}

// ListOrigin 标出官方刊例（AggRow.OfficialUSD）是从哪里来的。
//
// 这个区分是「能不能反推折扣」的唯一依据，比按厂商名猜国产/海外更可靠：
// 反推的分母必须是一份与站点自身定价无关的外部对标价，否则 Σ结算/Σ总金额
// 恢复出来的只是站点自己的 group_ratio，不是商务谈定的折扣。
type ListOrigin string

const (
	// ListOriginExternal 外部对标价：内置官网价、人工维护报价表、业务库实时价、
	// 阶梯绝对价、按次固定价，或日志自带的 ratio 快照。
	// 注意 ratio 快照虽由日志给出，换算基准（ratio=1 → $2/MTok）是官方锚点，
	// 不是站内自定的公式，因此算外部对标价。
	ListOriginExternal ListOrigin = "external"
	// ListOriginExpr 站内 billing_expr 表达式自算的刊例：站点自己的定价公式。
	// 拿它当分母反推，得到的是式子里隐含的 group_ratio，与商务折扣无关。
	ListOriginExpr ListOrigin = "expr"
	// ListOriginMixed 该 (模型,分组) 行内部混用了多种来源，分母口径不统一，不可反推。
	ListOriginMixed ListOrigin = "mixed"
	// ListOriginNone 一点价都取不到。
	ListOriginNone ListOrigin = "none"
)

// mergesListOrigin 把新出现的来源并入桶上已记录的来源：
// 只有整桶来源一致且为外部对标价时，这一桶的分母口径才可信。
func mergesListOrigin(current, incoming ListOrigin) ListOrigin {
	if current == "" {
		return incoming
	}
	if current == incoming {
		return current
	}
	return ListOriginMixed
}

// SiteCNY 站点人民币净结算额。
//
// 站点实收 = Σ(消费行 quota) − Σ(退款) + Σ(补扣)，见 QuotaDelta 的符号约定。
// 没有额度调整行时就是 Quota / 500000，与改动前逐位一致。
//
// 刻意不加 Max(0, ...)：某期退款多于消费时净额就是负的，夹到 0 会把差异藏起来，
// 而「账面上看起来正常、实际少了钱」正是这次要消灭的失败模式。
func (a *AggRow) SiteCNY() float64 {
	return (a.Quota - a.QuotaDelta) / QuotaPerCNY
}

// PriceBook 报价表加载结果。
type PriceBook struct {
	ByModel   map[string]ModelPrice
	Discounts map[string]float64
}

func NewPriceBook() *PriceBook {
	return &PriceBook{ByModel: map[string]ModelPrice{}, Discounts: map[string]float64{}}
}

// PriceSource 模型单价来源：内置官方价 / 人工维护报价表(xlsx) / 业务数据库实时。
type PriceSource string

// 出账模板标识。
const (
	// BillTemplateStandard 模板一：29 列明细账单。空值等同于此。
	BillTemplateStandard = "standard"
	// BillTemplateSimple 模板二：按 (分组, 模型) 汇总的简易账单，金额 = 额度 / 500000。
	BillTemplateSimple = "simple"
)

// IsSimpleBillTemplate 是否走简易账单模板。空值按标准模板处理。
func IsSimpleBillTemplate(t string) bool {
	return strings.TrimSpace(t) == BillTemplateSimple
}

const (
	PriceSourceOfficial   PriceSource = "official"
	PriceSourcePriceTable PriceSource = "price_table"
	PriceSourceDB         PriceSource = "db"
)

// ManualPriceInput 用户在「检查模型价格覆盖」环节手动补全的单模型单价（USD/MTok）。
type ManualPriceInput struct {
	InputPerM  float64 `json:"inputPerM"`
	OutputPerM float64 `json:"outputPerM"`
}

// Params 一次出账请求的参数，对应 log_to_bill.py 的命令行参数。
type Params struct {
	// BillTemplate 出账模板：空 / BillTemplateStandard = 模板一（29 列明细，
	// 刊例 × 折扣、带脱敏日志与成本利润表）；BillTemplateSimple = 模板二
	// （按分组+模型的汇总，金额直接取 quota 折算，不参与定价）。
	//
	// 留空即模板一是刻意的：老的计划任务与前端缓存里都没有这个字段，
	// 默认值必须是「与改动前完全一致」的那一个。
	BillTemplate string

	Month    int      // 0 表示未指定，从日志推断
	Year     int      // 0 表示未指定，从日志推断
	Discount *float64 // nil 表示不强制，按分组自动反推
	// ManualDiscounts 按「客户 + 分组」手工维护的折扣：键是日志里的原始分组名
	// （AggRow.KeyGroup，如 Codex），值是该分组的结算折扣。
	//
	// 由调用方在出账前从本地 PG 读好传入（见 CustomerGroupDiscountMap），
	// 与全局的 Discount 一起合成 DiscountOverrides。为空表示没有手工折扣，
	// 一切照旧走反推——手动上传日志那条路径没有客户概念，就留空。
	ManualDiscounts map[string]float64
	ExchangeRate    float64
	KeepLog         bool
	SanitizedLog    bool
	SanitizedFormat string      // "xlsx"（默认，为空时等同）| "csv" | "tsv"
	PriceSource     PriceSource // 空值等同 PriceSourceOfficial
	Sheet           string
	Encoding        string
	// ManualPrices 缺失定价模型的手动补全价格，键为日志里的原始模型名，
	// 生成账单时会合并进 PriceBook.ByModel（Source: "manual_override"）。
	ManualPrices map[string]ManualPriceInput
	// IncludeBillingParams 控制脱敏日志是否附带站点内部计费参数列（见 SanitizedBillingColumns）。
	// 默认 false：这些字段暴露内部定价倍率，是否对客户可见属于商务决定。
	IncludeBillingParams bool
	// GenerateCost 是否额外生成一张成本利润表（账单全部列 + 渠道/上游折扣/上游成本）。
	// 需要日志含 channel_id 列，且日志用到的渠道都已维护上游倍率。
	//
	// 只对模板一有意义：模板二的账单本身就有成本三列，不需要另一张表。
	GenerateCost bool
	// CheckCost 成本核算开关：是否要求把成本算对。
	//
	// 与 GenerateCost 分开是刻意的：前者管「要不要那张成本利润表」，这个管
	// 「成本要不要算得出来」。模板二用它决定成本三列填不填——
	// 一个只要汇总账单的客户，出账的人照样想知道这一期的成本。
	//
	// 对模板一它只影响执行前的检查（见 taskrun.go），出账本身不看它：
	// 模板一的成本口径由 GenerateCost 决定，多一层判断只会让两个开关打架。
	CheckCost bool
	// ChannelUpstreamRatios 渠道 ID → 上游倍率。由 handler 从本地 PG 读好传入，
	// billing 包不直接连 PG——保持「读配置」与「算账」分离，也便于测试注入。
	ChannelUpstreamRatios map[int]float64
	// ChannelDomestic 渠道 ID → 是否国模渠道（只含标了的）。与 ChannelUpstreamRatios 成对使用：
	// 上游折扣 = f(倍率, 是否国模)，见 UpstreamDiscountFor。nil 表示一个都没标，全按海外口径算。
	ChannelDomestic map[int]bool
	// ChannelNames 渠道 ID → 渠道名称（来自本地渠道清单快照）。
	ChannelNames map[int]string
	// ChannelInfos 渠道 ID → 渠道信息，用于成本估算前的倍率检查。
	ChannelInfos map[int]ChannelInfo
	// ChannelKnownIDs 本地渠道清单里存在的渠道号集合。用来区分「清单里有、只是没填倍率」
	// 与「清单里根本没有」——前者补一下就能算成本，后者补不了（业务库已删）。
	ChannelKnownIDs map[int]bool

	// CustomerName 客户名，只用于给产物文件名加后缀。
	//
	// 产物都落在同一个 job 目录（下载用），但用户会同时下载好几个客户的账单，
	// 落到本地 Downloads 里全叫「账单_xxx.xlsx」，分不清谁是谁。
	// 手动上传日志那条路径没有客户概念，留空即可——为空时文件名与原来完全一致。
	CustomerName string

	// SummaryHeader 成本利润摘要开头的定位行（客户、账号、时段），由调用方拼好后传入。
	// billing 包不认识「客户」这个概念，也不知道时段是从哪来的，所以这里只负责原样印出去。
	// 为空表示不写——手动上传日志那条路径没有这些信息。
	SummaryHeader []string

	// DomesticMarkers 人工标记的国产/站内定价标识：一条一个，可以是分组标识
	// （精确匹配，如「国产模型」），也可以是模型名前缀（前缀匹配，如「doubao」）。
	// 命中的 (模型,分组) 不参与折扣反推——模型名推厂商家族覆盖不全，识别不到时
	// 会静默按海外处理、折扣悄悄算错，这里给用户一个显式兜底。
	DomesticMarkers []string

	// StrictPerCall 严格区分按次计费（见 percallcost.go），目前只对模板二的成本三列生效。
	// ChannelModelBilling 是 (渠道, 模型) → 上游计费方式，由调用方从本地 PG 读好传入。
	StrictPerCall       bool
	ChannelModelBilling map[ChannelModelKey]UpstreamBilling
}

// RowDetails 脱敏日志需要额外展开的单行明细，全部来自日志 other 字段
// 或聚合循环已算出的计费口径值。指针字段为 nil 表示「该日志没有这个字段」，
// 写出时留空，不要写成 0；UncachedInputTokens / WebSearchCalls 是计费口径值，
// 与现有 4 个缓存列行为一致，始终写数字（含 0）。
type RowDetails struct {
	UncachedInputTokens float64
	UsageSemantic       string
	InputTokensTotal    *float64
	CacheWriteTokens    *float64
	TextInput           *float64
	TextOutput          *float64
	AudioInput          *float64
	AudioOutput         *float64
	ImageOutput         *float64
	ReasoningTokens     *float64
	WebSearchCalls      float64
	ToolSurcharges      string
	// FRTMs 首字响应时间（毫秒），来自 other.frt；仅流式请求有值，缺失或 <=0 时为 nil。
	FRTMs *float64
	// Billing 仅当 Params.IncludeBillingParams 为真时才会被填充。
	Billing BillingDetails
}

// BillingDetails 站点内部计费参数（可选输出，默认关闭，见 SanitizedBillingColumns）。
type BillingDetails struct {
	ModelRatio           *float64
	CompletionRatio      *float64
	GroupRatio           *float64
	UserGroupRatio       *float64
	CacheRatio           *float64
	CacheCreationRatio   *float64
	CacheCreationRatio5m *float64
	CacheCreationRatio1h *float64
	ModelPrice           *float64
	BillingMode          string
	MatchedTier          string
	PreConsumedQuota     *float64
	ActualQuota          *float64
}

// Summary 返回给前端展示的结果摘要。
type Summary struct {
	Year               int          `json:"year"`
	Month              int          `json:"month"`
	Rows               []RowSummary `json:"rows"`
	SettleCNYTotal     float64      `json:"settleCnyTotal"`
	ListCNYTotal       float64      `json:"listCnyTotal"`
	OverallDiscount    float64      `json:"overallDiscount"`
	MissingPriceModels []string     `json:"missingPriceModels"`
	RowCount           int          `json:"rowCount"`
	CacheHitRows       int          `json:"cacheHitRows"`
	WebSearchRows      int          `json:"webSearchRows"`
	// Warnings 出账时需要人工看一眼的核对结果，一行账单一条：站点实扣与按日志倍率复算
	// 对不上、缓存倍率缺失而用了默认值、有行未计价。与账单 AB 列的文字同源。
	//
	// 这些情况都**不会让出账失败**（金额已按站点实扣入账或如实留空），所以必须在页面上
	// 明示——只写在 xlsx 的备注列里，出账的人不会去翻。
	Warnings []string `json:"warnings,omitempty"`
	// CostTotals 成本利润表的合计，仅当成本利润表**成功生成**时非 nil。
	// 由后端算好而不是让前端去解析 xlsx：金额口径必须与表内公式（成本=AC×AF×汇率）
	// 完全一致，两边各算一份必然随时间漂移。
	CostTotals *CostTotals `json:"costTotals,omitempty"`
}

// CostTotals 成本利润表的三个合计数，供结果区展示与复制。
//
// 注意 CostCNY 只累加**已维护倍率**的行：未维护的渠道按 nil 跳过，
// 所以 PricedRows 可能小于总行数，此时利润是「已覆盖部分」的利润而非全量。
// 前端必须把这个区别说出来，否则会被读成整体毛利。
type CostTotals struct {
	// SettleCNY 结算额合计（对应成本利润表 V 列合计）。
	SettleCNY float64 `json:"settleCny"`
	// CostCNY 上游成本合计（对应 AG 列合计，未维护倍率的行不计入）。
	CostCNY float64 `json:"costCny"`
	// ProfitCNY 利润合计 = SettleCNY − CostCNY。
	ProfitCNY float64 `json:"profitCny"`
	// PricedRows 参与了成本合计的行数；TotalRows 是成本利润表的全部行数。
	PricedRows int `json:"pricedRows"`
	TotalRows  int `json:"totalRows"`
	// ChannelCount 成本利润表里覆盖到的渠道数（去重）。
	ChannelCount int `json:"channelCount"`
	// RateCNYPerUSD 算出上列人民币金额时用的汇率（人民币/美金）。
	//
	// 有的客户按美金结算，摘要要同时给出美金金额；而换算用的汇率必须跟着一起写出来——
	// 单给一个美金数字，收件人无法判断它是对着 7.0 还是 7.3 算的，对账时就会吵架。
	//
	// 字段名不叫 exchangeRate：设置里那个 exchangeRate 是**当前默认值**，
	// 这个是**本次出账实际用的值**（历史任务用的是当时的设置，两者会不一样）。
	RateCNYPerUSD float64 `json:"rateCnyPerUsd"`
}

// RowSummary 单个 (模型, 分组) 汇总行，供前端表格展示。
type RowSummary struct {
	Model        string  `json:"model"`
	Group        string  `json:"group"`
	Uncached     float64 `json:"uncached"`
	CacheRead    float64 `json:"cacheRead"`
	Output       float64 `json:"output"`
	CacheWrite5m float64 `json:"cacheWrite5m"`
	CacheWrite1h float64 `json:"cacheWrite1h"`
	Quota        float64 `json:"quota"`
	SettleCNY    float64 `json:"settleCny"`
	ListCNY      float64 `json:"listCny"`
	// Discount 展示用折扣（已按 DiscountDecimals 取整）。
	Discount float64 `json:"discount"`
	// SettleFactor 结算用系数：按倍率结算与反推结算时它是**精确值**，
	// 不是 Discount 的取整值。SettleCNY == round(ListCNY × SettleFactor, 4)，
	// 用 Discount 去乘只能得到近似值（差额来自显示精度，不是业务差异）。
	// 页面/账单要复核金额时应该乘这个。
	SettleFactor float64 `json:"settleFactor"`
	Rows         int     `json:"rows"`
	HasPrice     bool    `json:"hasPrice"`
}
