package billing

import (
	"fmt"
	"sort"
)

// 折扣覆盖率：某账期内有消费的模型，多少已配规则、多少还在走原价。

// MMCoverageModel 一个模型的覆盖情况。
type MMCoverageModel struct {
	Model      string `json:"model"`
	Series     string `json:"series"`
	Rows       int    `json:"rows"`
	Covered    int    `json:"covered"`
	Uncovered  int    `json:"uncovered"`
	ViaModel   int    `json:"viaModel"`
	ViaSeries  int    `json:"viaSeries"`
	ViaDefault int    `json:"viaDefault"`
	List       string `json:"list"`
	Status     string `json:"status"` // full / partial / none
	FirstMiss  string `json:"firstMiss"`
	LastMiss   string `json:"lastMiss"`
	Currencies string `json:"currencies"`
}

// MMCoverage 覆盖率统计。
type MMCoverage struct {
	OwnerType     string            `json:"ownerType"`
	CustomerID    int64             `json:"customerId"`
	PeriodStart   string            `json:"periodStart"`
	PeriodEnd     string            `json:"periodEnd"`
	TotalModels   int               `json:"totalModels"`
	FullModels    int               `json:"fullModels"`
	PartialModels int               `json:"partialModels"`
	NoneModels    int               `json:"noneModels"`
	Rows          int               `json:"rows"`
	UncoveredRows int               `json:"uncoveredRows"`
	Rate          string            `json:"rate"` // 行覆盖率
	Models        []MMCoverageModel `json:"models"`
}

// MMComputeCoverage 纯函数：给定账期内的明细、规则与模型→系列映射，统计覆盖率。
// keyFilter 非空时只统计这些 Key 的消费（客户折扣只看该客户名下的 Key）。
func MMComputeCoverage(lines []MMLine, rules *MMRuleSet, ownerType string, customerID int64, modelSeries map[string]string, keyFilter map[string]bool) *MMCoverage {
	type agg struct {
		m   MMCoverageModel
		sum MMDec
		cur map[string]bool
	}
	byModel := map[string]*agg{}
	for _, l := range lines {
		if keyFilter != nil && !keyFilter[l.KeyID] {
			continue
		}
		if l.KeyID == "" || MMLineFlag(l.List) == "zero" {
			continue // 账户级调账不是模型消费；零金额行不需要折扣
		}
		series := modelSeries[l.Model]
		if series == "" {
			series = MMSeriesUnclassified
		}
		a := byModel[l.Model]
		if a == nil {
			a = &agg{m: MMCoverageModel{Model: l.Model, Series: series}, cur: map[string]bool{}}
			byModel[l.Model] = a
		}
		a.m.Rows++
		a.sum = a.sum.Add(l.List)
		a.cur[l.Currency] = true
		r := rules.Match(ownerType, customerID, l.BizDate, l.Model, series)
		if r == nil {
			a.m.Uncovered++
			if a.m.FirstMiss == "" || l.BizDate < a.m.FirstMiss {
				a.m.FirstMiss = l.BizDate
			}
			if l.BizDate > a.m.LastMiss {
				a.m.LastMiss = l.BizDate
			}
			continue
		}
		a.m.Covered++
		switch r.Scope {
		case MMScopeModel:
			a.m.ViaModel++
		case MMScopeSeries:
			a.m.ViaSeries++
		default:
			a.m.ViaDefault++
		}
	}
	cov := &MMCoverage{OwnerType: ownerType, CustomerID: customerID, Models: []MMCoverageModel{}}
	for _, a := range byModel {
		m := a.m
		m.List = a.sum.Fixed(4)
		for c := range a.cur {
			if m.Currencies != "" {
				m.Currencies += "/"
			}
			m.Currencies += c
		}
		switch {
		case m.Uncovered == 0:
			m.Status = "full"
			cov.FullModels++
		case m.Covered == 0:
			m.Status = "none"
			cov.NoneModels++
		default:
			m.Status = "partial"
			cov.PartialModels++
		}
		cov.Rows += m.Rows
		cov.UncoveredRows += m.Uncovered
		cov.Models = append(cov.Models, m)
	}
	cov.TotalModels = len(cov.Models)
	sort.Slice(cov.Models, func(i, j int) bool {
		if cov.Models[i].Uncovered != cov.Models[j].Uncovered {
			return cov.Models[i].Uncovered > cov.Models[j].Uncovered
		}
		return cov.Models[i].Model < cov.Models[j].Model
	})
	if cov.Rows > 0 {
		cov.Rate = MMDecFromInt(int64(cov.Rows - cov.UncoveredRows)).Mul(MMDecFromInt(100)).MustQuo(MMDecFromInt(int64(cov.Rows))).Fixed(2)
	} else {
		cov.Rate = "100.00"
	}
	return cov
}

// MustQuo 除法，除数为 0 时返回 0（覆盖率这类展示场景用）。
func (d MMDec) MustQuo(o MMDec) MMDec {
	q, ok := d.Quo(o)
	if !ok {
		return MMDec{}
	}
	return q
}

// ComputeMMCoverage 读库并统计覆盖率。customerID>0 时统计客户折扣覆盖率（只看其名下 Key），否则是官方折扣覆盖率。
func ComputeMMCoverage(cfg PGConfig, ownerType string, customerID int64, start, end string) (*MMCoverage, error) {
	if err := validBillPeriod(start, end); err != nil {
		return nil, err
	}
	if ownerType == MMOwnerCustomer && customerID <= 0 {
		return nil, fmt.Errorf("请选择客户")
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT l.biz_date::text, l.key_id, l.model, l.list_amount::text, i.currency
		FROM mm_bill_line l JOIN mm_bill_import i ON i.id = l.import_id
		WHERE l.biz_date BETWEEN $1 AND $2 AND l.key_id IS NOT NULL`, start, end)
	if err != nil {
		return nil, fmt.Errorf("读取明细失败: %w", err)
	}
	var lines []MMLine
	for rows.Next() {
		var l MMLine
		var list string
		if err := rows.Scan(&l.BizDate, &l.KeyID, &l.Model, &list, &l.Currency); err != nil {
			rows.Close()
			return nil, err
		}
		l.List = MustMMDec(list)
		lines = append(lines, l)
	}
	rows.Close()

	var keyFilter map[string]bool
	if ownerType == MMOwnerCustomer {
		keyFilter = map[string]bool{}
		krows, err := db.Query(`SELECT key_id FROM mm_customer_key WHERE customer_id=$1`, customerID)
		if err != nil {
			return nil, err
		}
		for krows.Next() {
			var k string
			if err := krows.Scan(&k); err != nil {
				krows.Close()
				return nil, err
			}
			keyFilter[k] = true
		}
		krows.Close()
	}
	rules, err := loadMMRules(db, ownerType, customerID)
	if err != nil {
		return nil, err
	}
	series, err := mmLoadModelSeries(db)
	if err != nil {
		return nil, err
	}
	cov := MMComputeCoverage(lines, NewMMRuleSet(rules), ownerType, customerID, series, keyFilter)
	cov.PeriodStart, cov.PeriodEnd = start, end
	return cov, nil
}
