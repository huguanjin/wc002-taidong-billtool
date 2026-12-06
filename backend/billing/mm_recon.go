package billing

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// 盈亏核算（官方对账，仅内部）。
//
// 官方按月给的账单里，上游折扣经常没到位（折扣率写 1、券后 = 原价），事后用代金券或一行「账户级调账」补一部分。
// 这里把整个账期的账摊开，回答两个问题：客户该付多少、官方还该补多少。
//
//	达夫承诺价 P = 结算原价 J × 官方（达夫）折扣 O      ——按承诺我们最多该付这么多
//	券后消耗   N = 折后金额 K − 已抵扣代金券 M          ——账单上实际要付的
//	客户结算   R = J × 客户折扣 Q                        ——我们向客户收的（只算已绑定客户的 Key）
//	毛利       = R − N
//	券后超承诺价 = N − P（正数 = 官方多收了）
//	官方仍应补偿 = (N − P) + 账户级调账（调账为负数，冲抵多收的部分）
//
// 「官方应补偿多少」只依赖导入的官方账单与官方折扣，不需要绑定客户，也不需要出客户账单；
// 客户结算与毛利是附带的内部视角，缺客户数据时相关提示放在各账户的 MarginNotes 里，不混进 Warnings。
//
// 账户级调账可能对应往期费用（如 7 月的调账补的是 6 月），单月看会有错位，跨月累计看才准。

const mmReconGapTolerance = "0.005" // 实际折扣比承诺折扣高出 0.5 个百分点以上才算「未生效」

// MMReconInput 盈亏核算的全部输入。
type MMReconInput struct {
	PeriodStart string
	PeriodEnd   string
	Lines       []MMLine
	KeyOwner    map[string]int64
	OwnerNames  map[int64]string
	KeyNames    map[string]string
	ModelSeries map[string]string
	Rules       *MMRuleSet // 官方规则 + 全部客户规则
	Imports     []MMImportMeta
}

// MMReconLine 核算后的一行（导出明细用）。
type MMReconLine struct {
	MMLine
	KeyDisplay   string
	CustomerName string
	Bound        bool  // Key 已绑定客户
	O            MMDec // 官方折扣（未配置按 1.0）
	P            MMDec // 达夫承诺价 = J × O
	N            MMDec // 券后 = K − M
	HasOff       bool
	Gap          bool  // 这一行的实际折扣没到承诺折扣（折扣未生效）
	Q            MMDec // 客户折扣（仅 Bound）
	R            MMDec // 客户结算 = J × Q（仅 Bound）
	HasCust      bool
}

// MMReconKey 按 Key 汇总。
type MMReconKey struct {
	KeyID        string `json:"keyId"`
	KeyName      string `json:"keyName"`
	CustomerID   int64  `json:"customerId"`
	CustomerName string `json:"customerName"`
	Rows         int    `json:"rows"`
	List         MMDec  `json:"list"`
	Disc         MMDec  `json:"disc"`
	Voucher      MMDec  `json:"voucher"`
	Net          MMDec  `json:"net"`
	Promised     MMDec  `json:"promised"`
	Settle       MMDec  `json:"settle"`
	Margin       MMDec  `json:"margin"`
	MarginRate   string `json:"marginRate"`
	OverPromise  MMDec  `json:"overPromise"`
	DiscGap      MMDec  `json:"discGap"`
	Verdict      string `json:"verdict"` // 盈利 / 亏损 / 持平 / 未绑定
}

// MMReconGap 折扣未生效：某个 Key 的某个模型，实际折扣没到承诺折扣的那些行。
type MMReconGap struct {
	KeyID         string `json:"keyId"`
	KeyName       string `json:"keyName"`
	CustomerName  string `json:"customerName"`
	Model         string `json:"model"`
	Promised      string `json:"promised"`   // 承诺折扣；区间内有变动时写成「0.35~0.8」
	ActualRate    string `json:"actualRate"` // 未生效行的 折后 ÷ 原价
	Rows          int    `json:"rows"`
	List          MMDec  `json:"list"`
	Gap           MMDec  `json:"gap"` // Σ(折后 − 承诺价)
	First         string `json:"first"`
	Last          string `json:"last"`
	EffectiveFrom string `json:"effectiveFrom"` // 之后第一个按承诺折扣结算的日期；空 = 账期内一直没生效
}

// MMReconAdjust 一行账户级调账。
type MMReconAdjust struct {
	BizDate string `json:"bizDate"`
	Method  string `json:"method"`
	Model   string `json:"model"`
	Amount  MMDec  `json:"amount"`
}

// MMReconAccount 一个账户（币种）的盈亏核算；国内 CNY、海外 USD 永不合并。
type MMReconAccount struct {
	Account      string `json:"account"`
	AccountLabel string `json:"accountLabel"`
	Currency     string `json:"currency"`
	Rows         int    `json:"rows"` // 业务 Key 的明细行数（不含账户级调账）
	List         MMDec  `json:"list"`
	Disc         MMDec  `json:"disc"`
	Voucher      MMDec  `json:"voucher"`
	Net          MMDec  `json:"net"`
	Promised     MMDec  `json:"promised"`
	OverPromise  MMDec  `json:"overPromise"` // N − P
	DiscGap      MMDec  `json:"discGap"`     // K − P

	Settle     MMDec  `json:"settle"`   // 已绑定客户的 Key 的客户结算
	BoundNet   MMDec  `json:"boundNet"` // 这些 Key 的券后成本
	Margin     MMDec  `json:"margin"`   // Settle − BoundNet
	MarginRate string `json:"marginRate"`

	UnboundKeys int   `json:"unboundKeys"`
	UnboundRows int   `json:"unboundRows"`
	UnboundNet  MMDec `json:"unboundNet"`

	AdjustRows    int   `json:"adjustRows"`
	AdjustAmount  MMDec `json:"adjustAmount"`  // 账户级调账合计（负数 = 官方退回）
	NetWithAdjust MMDec `json:"netWithAdjust"` // 账单净额 = 券后 + 调账
	Outstanding   MMDec `json:"outstanding"`   // 官方仍应补偿 = (N − P) + 调账

	OffUnmatchedRows  int `json:"offUnmatchedRows"`
	CustUnmatchedRows int `json:"custUnmatchedRows"`
	// 只影响客户结算 / 毛利的提示（Key 未绑定客户、客户折扣未配置），与官方补偿无关。
	MarginNotes []string `json:"marginNotes"`

	Keys     []MMReconKey    `json:"keys"`
	Gaps     []MMReconGap    `json:"gaps"`
	GapRows  int             `json:"gapRows"`
	GapList  MMDec           `json:"gapList"`
	GapTotal MMDec           `json:"gapTotal"`
	Adjusts  []MMReconAdjust `json:"adjusts"`
}

// MMRecon 盈亏核算结果。
type MMRecon struct {
	PeriodStart string           `json:"periodStart"`
	PeriodEnd   string           `json:"periodEnd"`
	PeriodLabel string           `json:"periodLabel"`
	Accounts    []MMReconAccount `json:"accounts"`
	Warnings    []string         `json:"warnings"` // 会让「官方应补偿」算不准的问题：官方折扣没配全、缺导入数据、批次重叠

	Lines []MMReconLine `json:"-"`
}

func mmVerdict(bound bool, margin MMDec) string {
	if !bound {
		return "未绑定"
	}
	tol := MustMMDec("0.005")
	switch {
	case margin.Cmp(tol.Neg()) < 0:
		return "亏损"
	case margin.Cmp(tol) > 0:
		return "盈利"
	}
	return "持平"
}

// MMComputeRecon 纯函数：按口径核算整个账期。
func MMComputeRecon(in MMReconInput) *MMRecon {
	out := &MMRecon{PeriodStart: in.PeriodStart, PeriodEnd: in.PeriodEnd, PeriodLabel: MMPeriodLabel(in.PeriodStart, in.PeriodEnd),
		Accounts: []MMReconAccount{}, Warnings: []string{}}

	type gapAgg struct {
		g        MMReconGap
		disc     MMDec
		promised map[string]bool
		okDates  []string // 按承诺折扣结算的日期
	}
	accs := map[string]*MMReconAccount{}
	keys := map[string]map[string]*MMReconKey{}
	gaps := map[string]map[string]*gapAgg{}
	offMiss := map[string]map[string]MMDec{} // 账户 → 没配官方折扣的模型 → 结算原价
	var order []string
	acc := func(a, cur string) *MMReconAccount {
		if s, ok := accs[a]; ok {
			return s
		}
		s := &MMReconAccount{Account: a, AccountLabel: MMAccountLabel(a), Currency: cur,
			Keys: []MMReconKey{}, Gaps: []MMReconGap{}, Adjusts: []MMReconAdjust{}, MarginNotes: []string{}}
		accs[a], keys[a], gaps[a], offMiss[a] = s, map[string]*MMReconKey{}, map[string]*gapAgg{}, map[string]MMDec{}
		order = append(order, a)
		return s
	}
	tol := MustMMDec(mmReconGapTolerance)
	minGap := MustMMDec("0.0001")

	for _, l := range in.Lines {
		s := acc(l.Account, l.Currency)
		n := l.Disc.Sub(l.Voucher)
		if l.KeyID == "" {
			s.AdjustRows++
			s.AdjustAmount = s.AdjustAmount.Add(n)
			s.Adjusts = append(s.Adjusts, MMReconAdjust{BizDate: l.BizDate, Method: l.Method, Model: l.Model, Amount: n})
			out.Lines = append(out.Lines, MMReconLine{MMLine: l, KeyDisplay: l.KeyNameRaw, N: n})
			continue
		}
		series := in.ModelSeries[l.Model]
		if series == "" {
			series = MMSeriesUnclassified
		}
		rl := MMReconLine{MMLine: l, N: n, KeyDisplay: in.KeyNames[l.KeyID]}
		if rl.KeyDisplay == "" {
			rl.KeyDisplay = l.KeyNameRaw
		}
		rl.O, rl.HasOff = MMRuleDiscount(in.Rules.Match(MMOwnerOfficial, 0, l.BizDate, l.Model, series))
		rl.P = l.List.Mul(rl.O)
		owner := in.KeyOwner[l.KeyID]
		if owner != 0 {
			rl.Bound, rl.CustomerName = true, in.OwnerNames[owner]
			rl.Q, rl.HasCust = MMRuleDiscount(in.Rules.Match(MMOwnerCustomer, owner, l.BizDate, l.Model, series))
			rl.R = l.List.Mul(rl.Q)
		}
		nonZero := !l.List.IsZero()

		s.Rows++
		s.List, s.Disc, s.Voucher, s.Net = s.List.Add(l.List), s.Disc.Add(l.Disc), s.Voucher.Add(l.Voucher), s.Net.Add(n)
		s.Promised = s.Promised.Add(rl.P)
		if !rl.HasOff && nonZero {
			s.OffUnmatchedRows++
			offMiss[l.Account][l.Model] = offMiss[l.Account][l.Model].Add(l.List)
		}
		if rl.Bound {
			s.Settle, s.BoundNet = s.Settle.Add(rl.R), s.BoundNet.Add(n)
			if !rl.HasCust && nonZero {
				s.CustUnmatchedRows++
			}
		} else {
			s.UnboundRows++
			s.UnboundNet = s.UnboundNet.Add(n)
		}

		k := keys[l.Account][l.KeyID]
		if k == nil {
			k = &MMReconKey{KeyID: l.KeyID, KeyName: rl.KeyDisplay, CustomerID: owner, CustomerName: rl.CustomerName}
			keys[l.Account][l.KeyID] = k
		}
		k.Rows++
		k.List, k.Disc, k.Voucher, k.Net = k.List.Add(l.List), k.Disc.Add(l.Disc), k.Voucher.Add(l.Voucher), k.Net.Add(n)
		k.Promised, k.Settle = k.Promised.Add(rl.P), k.Settle.Add(rl.R)

		// 折扣未生效：只看配置了官方折扣、且有正数消费的行。
		if rl.HasOff && l.List.Sign() > 0 {
			gk := l.KeyID + "\x00" + l.Model
			g := gaps[l.Account][gk]
			if g == nil {
				g = &gapAgg{g: MMReconGap{KeyID: l.KeyID, KeyName: rl.KeyDisplay, CustomerName: rl.CustomerName, Model: l.Model}, promised: map[string]bool{}}
				gaps[l.Account][gk] = g
			}
			actual, _ := l.Disc.Quo(l.List)
			// 金额极小的行，账单按 4 位小数舍入后算出来的「实际折扣」会失真（原价 0.0018、折后 0.0010 → 0.56），
			// 所以除了比率超出容差，差额本身也要超过舍入粒度才算。
			if actual.Sub(rl.O).Cmp(tol) > 0 && l.Disc.Sub(rl.P).Cmp(minGap) > 0 {
				rl.Gap = true
				g.g.Rows++
				g.g.List, g.disc = g.g.List.Add(l.List), g.disc.Add(l.Disc)
				g.g.Gap = g.g.Gap.Add(l.Disc.Sub(rl.P))
				g.promised[rl.O.Trim(4)] = true
				if g.g.First == "" || l.BizDate < g.g.First {
					g.g.First = l.BizDate
				}
				if l.BizDate > g.g.Last {
					g.g.Last = l.BizDate
				}
			} else {
				g.okDates = append(g.okDates, l.BizDate)
			}
		}
		out.Lines = append(out.Lines, rl)
	}

	sort.Strings(order)
	for _, a := range order {
		s := accs[a]
		s.OverPromise, s.DiscGap = s.Net.Sub(s.Promised), s.Disc.Sub(s.Promised)
		s.Margin = s.Settle.Sub(s.BoundNet)
		s.MarginRate = mmRate(s.Margin, s.Settle)
		s.NetWithAdjust = s.Net.Add(s.AdjustAmount)
		s.Outstanding = s.OverPromise.Add(s.AdjustAmount)
		for _, k := range keys[a] {
			bound := k.CustomerID != 0
			k.OverPromise, k.DiscGap = k.Net.Sub(k.Promised), k.Disc.Sub(k.Promised)
			if bound {
				k.Margin = k.Settle.Sub(k.Net)
				k.MarginRate = mmRate(k.Margin, k.Settle)
			} else {
				s.UnboundKeys++
			}
			k.Verdict = mmVerdict(bound, k.Margin)
			s.Keys = append(s.Keys, *k)
		}
		sort.Slice(s.Keys, func(i, j int) bool {
			if c := s.Keys[i].Net.Cmp(s.Keys[j].Net); c != 0 {
				return c > 0
			}
			return s.Keys[i].KeyID < s.Keys[j].KeyID
		})
		for _, g := range gaps[a] {
			if g.g.Rows == 0 {
				continue
			}
			ps := make([]string, 0, len(g.promised))
			for p := range g.promised {
				ps = append(ps, p)
			}
			sort.Strings(ps)
			g.g.Promised = ps[0]
			if len(ps) > 1 {
				g.g.Promised = ps[0] + "~" + ps[len(ps)-1]
			}
			g.g.ActualRate = mmRate(g.disc, g.g.List)
			for _, d := range g.okDates {
				if d > g.g.Last && (g.g.EffectiveFrom == "" || d < g.g.EffectiveFrom) {
					g.g.EffectiveFrom = d
				}
			}
			s.GapRows += g.g.Rows
			s.GapList, s.GapTotal = s.GapList.Add(g.g.List), s.GapTotal.Add(g.g.Gap)
			s.Gaps = append(s.Gaps, g.g)
		}
		sort.Slice(s.Gaps, func(i, j int) bool {
			if c := s.Gaps[i].Gap.Cmp(s.Gaps[j].Gap); c != 0 {
				return c > 0
			}
			if s.Gaps[i].KeyID != s.Gaps[j].KeyID {
				return s.Gaps[i].KeyID < s.Gaps[j].KeyID
			}
			return s.Gaps[i].Model < s.Gaps[j].Model
		})

		if s.OffUnmatchedRows > 0 {
			names := make([]string, 0, len(offMiss[a]))
			var sum MMDec
			for m, d := range offMiss[a] {
				names = append(names, m)
				sum = sum.Add(d)
			}
			sort.Slice(names, func(i, j int) bool {
				if c := offMiss[a][names[i]].Cmp(offMiss[a][names[j]]); c != 0 {
					return c > 0
				}
				return names[i] < names[j]
			})
			shown := strings.Join(names, "、")
			if len(names) > 12 {
				shown = strings.Join(names[:12], "、") + " 等"
			}
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s账户有 %d 个模型（%d 行，结算原价 %s）没有配置官方折扣，承诺价按原价计，应补偿金额会偏小，请先到「模型折扣维护」补配：%s",
				s.AccountLabel, len(names), s.OffUnmatchedRows, sum.Fixed(4), shown))
		}
		if s.UnboundKeys > 0 {
			s.MarginNotes = append(s.MarginNotes, fmt.Sprintf("有 %d 个 Key（%d 行，券后 %s）没有绑定客户，不计入客户结算与毛利", s.UnboundKeys, s.UnboundRows, s.UnboundNet.Fixed(4)))
		}
		if s.CustUnmatchedRows > 0 {
			s.MarginNotes = append(s.MarginNotes, fmt.Sprintf("有 %d 行没有命中客户折扣，客户结算按原价计", s.CustUnmatchedRows))
		}
		if missing := mmUncoveredRanges(in.Imports, a, in.PeriodStart, in.PeriodEnd); len(missing) > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s账户缺少 %s 的导入数据", s.AccountLabel, strings.Join(missing, "、")))
		}
		out.Accounts = append(out.Accounts, *s)
	}
	for i := range in.Imports {
		for j := i + 1; j < len(in.Imports); j++ {
			x, y := in.Imports[i], in.Imports[j]
			if x.Account == y.Account && mmRangesOverlap(x.PeriodStart, x.PeriodEnd, y.PeriodStart, y.PeriodEnd) {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s账户的导入批次 #%d（%s ~ %s）与 #%d（%s ~ %s）账期重叠，同一天的消费被算了两次，请删除其一",
					MMAccountLabel(x.Account), x.ID, x.PeriodStart, x.PeriodEnd, y.ID, y.PeriodStart, y.PeriodEnd))
			}
		}
	}
	return out
}

// ComputeMMRecon 读库并核算。
func ComputeMMRecon(cfg PGConfig, start, end string) (*MMRecon, error) {
	if err := validBillPeriod(start, end); err != nil {
		return nil, err
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	in := MMReconInput{PeriodStart: start, PeriodEnd: end}
	if in.Lines, err = mmLoadPeriodLines(tx, start, end); err != nil {
		return nil, err
	}
	if len(in.Lines) == 0 {
		return nil, fmt.Errorf("账期 %s ~ %s 内没有导入的官方账单", start, end)
	}
	if in.KeyOwner, in.OwnerNames, in.KeyNames, err = mmLoadKeyMeta(tx); err != nil {
		return nil, err
	}
	if in.ModelSeries, err = mmLoadModelSeriesQ(tx); err != nil {
		return nil, err
	}
	rules, err := loadMMRules(tx, "", 0) // 官方 + 全部客户
	if err != nil {
		return nil, err
	}
	in.Rules = NewMMRuleSet(rules)
	rows, err := tx.Query(`SELECT id, account, currency, period_start::text, period_end::text FROM mm_bill_import
		WHERE period_start <= $2::date AND period_end >= $1::date ORDER BY id`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m MMImportMeta
		if err := rows.Scan(&m.ID, &m.Account, &m.Currency, &m.PeriodStart, &m.PeriodEnd); err != nil {
			return nil, err
		}
		in.Imports = append(in.Imports, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return MMComputeRecon(in), nil
}

const mmReconTextMaxItems = 15

// MMReconText 可复制的补偿说明（发给官方要补偿时用）。只有官方口径：结算原价、承诺折扣、折后、代金券、调账，
// 不含客户折扣、客户结算与毛利。allItems 为 false 时每个账户最多列 mmReconTextMaxItems 项未生效明细。
func MMReconText(r *MMRecon, allItems bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "【MiniMax 折扣补偿说明】账期：%s 至 %s\n", r.PeriodStart, r.PeriodEnd)
	for _, a := range r.Accounts {
		fmt.Fprintf(&sb, "\n■ %s账户（%s）\n", a.AccountLabel, a.Currency)
		fmt.Fprintf(&sb, "  结算原价 %s，按承诺折扣应付 %s；账单折后 %s，已抵扣代金券 %s，券后 %s。\n",
			mmMoney(a.List), mmMoney(a.Promised), mmMoney(a.Disc), mmMoney(a.Voucher), mmMoney(a.Net))
		fmt.Fprintf(&sb, "  券后比承诺价%s %s", mmMoreLess(a.OverPromise), mmMoney(a.OverPromise.Abs()))
		if a.AdjustRows > 0 {
			fmt.Fprintf(&sb, "；账单内账户级调账 %s（%d 行）", mmMoney(a.AdjustAmount), a.AdjustRows)
			switch a.Outstanding.Sign() {
			case 1:
				fmt.Fprintf(&sb, "；冲抵后仍需补偿 %s %s。\n", mmMoney(a.Outstanding), a.Currency)
			case -1:
				fmt.Fprintf(&sb, "；冲抵后已多补 %s %s（调账可能对应往期费用）。\n", mmMoney(a.Outstanding.Abs()), a.Currency)
			default:
				sb.WriteString("；已补齐。\n")
			}
		} else if a.Outstanding.Sign() > 0 {
			fmt.Fprintf(&sb, "；需补偿 %s %s。\n", mmMoney(a.Outstanding), a.Currency)
		} else {
			sb.WriteString("；本期无需补偿。\n")
		}
		if len(a.Gaps) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "  折扣未按承诺生效的明细（共 %d 行，结算原价 %s，折扣差 %s；折扣差 = 折后金额 − 承诺价，未扣代金券）：\n",
			a.GapRows, mmMoney(a.GapList), mmMoney(a.GapTotal))
		for i, g := range a.Gaps {
			if !allItems && i == mmReconTextMaxItems {
				var rest MMDec
				for _, x := range a.Gaps[i:] {
					rest = rest.Add(x.Gap)
				}
				fmt.Fprintf(&sb, "    ……另有 %d 项未列出，折扣差合计 %s\n", len(a.Gaps)-i, mmMoney(rest))
				break
			}
			eff := "账期内一直未生效"
			if g.EffectiveFrom != "" {
				eff = g.EffectiveFrom + " 起生效"
			}
			fmt.Fprintf(&sb, "    - %s（Key %s）｜ %s：承诺 %s，实际 %s，%s ~ %s 共 %d 行，原价 %s，折扣差 %s（%s）\n",
				g.KeyName, g.KeyID, g.Model, g.Promised, g.ActualRate, g.First, g.Last, g.Rows, mmMoney(g.List), mmMoney(g.Gap), eff)
		}
	}
	sb.WriteString("\n口径：承诺价 = 结算原价 × 承诺折扣；券后 = 折后金额 − 已抵扣代金券；需补偿 = 券后 − 承诺价 + 账户级调账（调账为负数，表示已退回）。国内（CNY）与海外（USD）分别统计。\n")
	return sb.String()
}

func mmMoreLess(d MMDec) string {
	if d.Sign() < 0 {
		return "低"
	}
	return "高"
}
