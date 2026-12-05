package billing

import "fmt"

// MMComputeWriteBack 为某份已导入的官方账单（按文件 hash）算出回写值：
// 每行的官方折扣 / 官方折扣金额（全部行），以及该行 Key 所属客户的客户折扣 / 客户结算金额（Key 已绑定才有）。
// 同样遵守 R = J × Q、P = J × O，绝不拿折后金额去乘折扣。
func MMComputeWriteBack(cfg PGConfig, fileHash string) (map[string]map[int]MMWriteBackVals, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT i.account, l.src_row, l.biz_date::text, l.key_id, l.model, l.list_amount::text
		FROM mm_bill_line l JOIN mm_bill_import i ON i.id = l.import_id
		WHERE i.file_hash = $1 AND l.src_row > 0 AND l.key_id IS NOT NULL`, fileHash)
	if err != nil {
		return nil, fmt.Errorf("读取导入明细失败: %w", err)
	}
	type item struct {
		account, date, key, model string
		row                       int
		list                      MMDec
	}
	var items []item
	for rows.Next() {
		var it item
		var list string
		if err := rows.Scan(&it.account, &it.row, &it.date, &it.key, &it.model, &list); err != nil {
			rows.Close()
			return nil, err
		}
		it.list = MustMMDec(list)
		items = append(items, it)
	}
	rows.Close()
	if len(items) == 0 {
		return nil, fmt.Errorf("没有找到这份账单的导入记录，请先导入")
	}

	owner := map[string]int64{}
	orows, err := db.Query(`SELECT key_id, customer_id FROM mm_customer_key`)
	if err != nil {
		return nil, err
	}
	for orows.Next() {
		var k string
		var c int64
		if err := orows.Scan(&k, &c); err != nil {
			orows.Close()
			return nil, err
		}
		owner[k] = c
	}
	orows.Close()

	off, err := loadMMRules(db, MMOwnerOfficial, 0)
	if err != nil {
		return nil, err
	}
	cust, err := loadMMRules(db, MMOwnerCustomer, -1)
	if err != nil {
		return nil, err
	}
	rs := NewMMRuleSet(append(off, cust...))
	series, err := mmLoadModelSeries(db)
	if err != nil {
		return nil, err
	}

	out := map[string]map[int]MMWriteBackVals{}
	for _, it := range items {
		ser := series[it.model]
		if ser == "" {
			ser = MMSeriesUnclassified
		}
		or := rs.Match(MMOwnerOfficial, 0, it.date, it.model, ser)
		o, hasOff := MMRuleDiscount(or)
		v := MMWriteBackVals{Off: o, OffAmt: it.list.Mul(o), HasOff: hasOff}
		if cid := owner[it.key]; cid != 0 {
			q, hasCust := MMRuleDiscount(rs.Match(MMOwnerCustomer, cid, it.date, it.model, ser))
			v.Cust, v.CustAmt, v.HasCust = q, it.list.Mul(q), hasCust
		}
		if out[it.account] == nil {
			out[it.account] = map[int]MMWriteBackVals{}
		}
		out[it.account][it.row] = v
	}
	return out, nil
}
