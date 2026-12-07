package billing

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// MiniMax 出账的数据库侧：加载输入、预览、出账（快照）、重出、作废、版本差异。

type mmQ interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(query string, args ...interface{}) *sql.Row
}

func validBillPeriod(start, end string) error {
	if !mmValidDate(start) || !mmValidDate(end) {
		return fmt.Errorf("账期日期不合法")
	}
	if start > end {
		return fmt.Errorf("账期开始日期不能晚于结束日期")
	}
	return nil
}

// loadMMBillInput 在同一个（可重复读）事务里读全部输入，保证行数 / 金额对账看到的是同一份数据。
func loadMMBillInput(q mmQ, customerID int64, start, end string, includeZero bool) (*MMBillInput, error) {
	if err := validBillPeriod(start, end); err != nil {
		return nil, err
	}
	cust, err := getMMCustomer(q, customerID)
	if err != nil {
		return nil, err
	}
	in := &MMBillInput{
		Customer: *cust, PeriodStart: start, PeriodEnd: end, IncludeZero: includeZero,
		KeyOwner: map[string]int64{}, OwnerNames: map[int64]string{}, KeyNames: map[string]string{},
		DBListTotals: map[string]MMDec{}, OverlappingBills: []string{},
	}

	if in.Lines, err = mmLoadPeriodLines(q, start, end); err != nil {
		return nil, err
	}

	if err := q.QueryRow(`SELECT COUNT(*) FROM mm_bill_line WHERE biz_date BETWEEN $1 AND $2`, start, end).Scan(&in.DBRowCount); err != nil {
		return nil, err
	}

	if in.KeyOwner, in.OwnerNames, in.KeyNames, err = mmLoadKeyMeta(q); err != nil {
		return nil, err
	}

	if in.ModelSeries, err = mmLoadModelSeriesQ(q); err != nil {
		return nil, err
	}

	off, err := loadMMRules(q, MMOwnerOfficial, 0)
	if err != nil {
		return nil, err
	}
	cr, err := loadMMRules(q, MMOwnerCustomer, customerID)
	if err != nil {
		return nil, err
	}
	in.Rules = NewMMRuleSet(append(off, cr...))

	rows, err := q.Query(`SELECT id, account, currency, period_start::text, period_end::text, row_count, list_total::text,
		COALESCE(overview_total::text,''), file_name FROM mm_bill_import
		WHERE period_start <= $2::date AND period_end >= $1::date ORDER BY id`, start, end)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m MMImportMeta
		var lt, ot string
		if err := rows.Scan(&m.ID, &m.Account, &m.Currency, &m.PeriodStart, &m.PeriodEnd, &m.RowCount, &lt, &ot, &m.FileName); err != nil {
			rows.Close()
			return nil, err
		}
		m.ListTotal = MustMMDec(lt)
		if ot != "" {
			d := MustMMDec(ot)
			m.OverviewTotal = &d
		}
		in.Imports = append(in.Imports, m)
	}
	rows.Close()
	for _, m := range in.Imports {
		var exp MMDec
		if m.PeriodStart >= start && m.PeriodEnd <= end {
			// 批次整个落在账期内：用导入时记下的明细行合计。
			// （与官方「总览」页的比对是另一项校验：那是官方文件自己对不对得上的问题，不影响按明细出的客户账单。）
			exp = m.ListTotal
		} else {
			var s string
			if err := q.QueryRow(`SELECT COALESCE(SUM(list_amount),0)::text FROM mm_bill_line WHERE import_id=$1 AND biz_date BETWEEN $2 AND $3`,
				m.ID, start, end).Scan(&s); err != nil {
				return nil, err
			}
			exp = MustMMDec(s)
		}
		in.DBListTotals[m.Account] = in.DBListTotals[m.Account].Add(exp)
	}

	if err := q.QueryRow(`SELECT COALESCE(MAX(version),0) FROM mm_bill WHERE customer_id=$1 AND period_start=$2 AND period_end=$3`,
		customerID, start, end).Scan(&in.PriorVersion); err != nil {
		return nil, err
	}
	rows, err = q.Query(`SELECT DISTINCT version, period_start::text, period_end::text FROM mm_bill
		WHERE customer_id=$1 AND status='issued' AND period_start <= $3::date AND period_end >= $2::date
		  AND NOT (period_start = $2::date AND period_end = $3::date) ORDER BY 2, 1`, customerID, start, end)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v int
		var s, e string
		if err := rows.Scan(&v, &s, &e); err != nil {
			rows.Close()
			return nil, err
		}
		in.OverlappingBills = append(in.OverlappingBills, fmt.Sprintf("已出账单 v%d（%s ~ %s）与本账期重叠", v, s, e))
	}
	rows.Close()
	return in, nil
}

// mmLoadPeriodLines 读账期内全部导入明细（含其他客户、未绑定、账户级调账的行）。
func mmLoadPeriodLines(q mmQ, start, end string) ([]MMLine, error) {
	var out []MMLine
	rows, err := q.Query(`
		SELECT l.id, l.import_id, l.src_row, l.biz_date::text, COALESCE(l.key_id,''), l.key_name_raw, l.method, l.model,
		       l.in_qty::text, l.out_qty::text, l.total_qty::text, l.list_amount::text, l.disc_amount::text,
		       l.disc_rate::text, l.voucher::text, l.net_amount::text, l.q_cust::text, l.o_off::text, i.account, i.currency
		FROM mm_bill_line l JOIN mm_bill_import i ON i.id = l.import_id
		WHERE l.biz_date BETWEEN $1 AND $2
		ORDER BY i.account, l.biz_date, l.key_id NULLS LAST, l.src_row, l.id`, start, end)
	if err != nil {
		return nil, fmt.Errorf("读取账单明细失败: %w", err)
	}
	for rows.Next() {
		var l MMLine
		var inQ, outQ, totQ, list, disc, rate, vou, net string
		var qc, oo sql.NullString
		if err := rows.Scan(&l.ID, &l.ImportID, &l.SrcRow, &l.BizDate, &l.KeyID, &l.KeyNameRaw, &l.Method, &l.Model,
			&inQ, &outQ, &totQ, &list, &disc, &rate, &vou, &net, &qc, &oo, &l.Account, &l.Currency); err != nil {
			rows.Close()
			return nil, err
		}
		l.InQty, l.OutQty, l.TotalQty = MustMMDec(inQ), MustMMDec(outQ), MustMMDec(totQ)
		l.List, l.Disc, l.Rate, l.Voucher, l.Net = MustMMDec(list), MustMMDec(disc), MustMMDec(rate), MustMMDec(vou), MustMMDec(net)
		if qc.Valid {
			d := MustMMDec(qc.String)
			l.ManualCust = &d
		}
		if oo.Valid {
			d := MustMMDec(oo.String)
			l.ManualOff = &d
		}
		l.Flag = mmLineFlagOf(l.KeyID, l.List)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

// mmLoadKeyMeta 读 Key 的归属（key → 客户 ID）、客户名称、Key 展示名（现名 / 曾用名）。
func mmLoadKeyMeta(q mmQ) (owner map[string]int64, ownerNames map[int64]string, keyNames map[string]string, err error) {
	owner, ownerNames, keyNames = map[string]int64{}, map[int64]string{}, map[string]string{}
	rows, err := q.Query(`SELECT key_id, customer_id FROM mm_customer_key`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var k string
		var c int64
		if err := rows.Scan(&k, &c); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		owner[k] = c
	}
	rows.Close()
	rows, err = q.Query(`SELECT id, name FROM mm_customer`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var id int64
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		ownerNames[id] = n
	}
	rows.Close()

	latest := map[string]string{}
	aliases := map[string][]string{}
	rows, err = q.Query(`SELECT key_id, latest_name FROM mm_key`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		latest[k] = n
	}
	rows.Close()
	rows, err = q.Query(`SELECT key_id, name FROM mm_key_alias ORDER BY period DESC, name`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		aliases[k] = append(aliases[k], n)
	}
	rows.Close()
	for k, n := range latest {
		keyNames[k] = MMKeyDisplayName(n, aliases[k])
	}
	return owner, ownerNames, keyNames, nil
}

func mmLoadModelSeriesQ(q mmQ) (map[string]string, error) {
	rows, err := q.Query(`SELECT model_name, series_code FROM mm_model`)
	if err != nil {
		return nil, fmt.Errorf("读取模型系列失败: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var m, s string
		if err := rows.Scan(&m, &s); err != nil {
			return nil, err
		}
		out[m] = s
	}
	return out, rows.Err()
}

// PreviewMMBill 出账预览。
func PreviewMMBill(cfg PGConfig, customerID int64, start, end string, includeZero bool) (*MMBillPreview, error) {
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
	in, err := loadMMBillInput(tx, customerID, start, end, includeZero)
	if err != nil {
		return nil, err
	}
	return MMComputeBill(*in)
}

// MMBlockedError 出账被阻断（有不可放行的校验失败），或需要二次确认但没带确认。
type MMBlockedError struct {
	Preview     *MMBillPreview
	NeedConfirm []string
	Blocked     bool
}

func (e *MMBlockedError) Error() string {
	var titles []string
	for _, c := range e.Preview.Checks {
		if c.Passed {
			continue
		}
		if (e.Blocked && c.Level == "block") || (!e.Blocked && c.Level == "confirm") {
			titles = append(titles, c.Title)
		}
	}
	if e.Blocked {
		return "出账前校验未通过：" + strings.Join(titles, "；")
	}
	return "出账前校验有需要确认的项目：" + strings.Join(titles, "；") + "。确认无误后勾选「已确认」再出账"
}

// MMIssueResult 出账结果。
type MMIssueResult struct {
	BatchID     int64          `json:"batchId"`
	Version     int            `json:"version"`
	BillIDs     []int64        `json:"billIds"`
	Voided      []int64        `json:"voidedBatches"`
	Preview     *MMBillPreview `json:"preview"`
	PeriodLabel string         `json:"periodLabel"`
}

// IssueMMBill 出账：服务端重新计算（不信任前端预览）→ 校验 → 写快照。
// 同客户同账期已有有效账单时生成新版本（重出），旧版本置为作废但快照保留，可做差异对比。
func IssueMMBill(cfg PGConfig, customerID int64, start, end string, includeZero bool, confirm []string, actor string) (*MMIssueResult, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 同一客户的出账串行化：版本号是「读最大值再 +1」，并发会撞号。
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, int64(0x4d4d0000)+customerID); err != nil {
		return nil, fmt.Errorf("获取出账锁失败: %w", err)
	}
	in, err := loadMMBillInput(tx, customerID, start, end, includeZero)
	if err != nil {
		return nil, err
	}
	pv, err := MMComputeBill(*in)
	if err != nil {
		return nil, err
	}
	if !pv.CanIssue {
		return nil, &MMBlockedError{Preview: pv, Blocked: true}
	}
	confirmed := map[string]bool{}
	for _, c := range confirm {
		confirmed[c] = true
	}
	var missing []string
	for _, code := range pv.NeedConfirm {
		if !confirmed[code] {
			missing = append(missing, code)
		}
	}
	if len(missing) > 0 {
		return nil, &MMBlockedError{Preview: pv, NeedConfirm: missing}
	}

	var batchID int64
	if err := tx.QueryRow(`SELECT nextval('mm_bill_batch_seq')`).Scan(&batchID); err != nil {
		return nil, err
	}
	version := in.PriorVersion + 1
	res := &MMIssueResult{BatchID: batchID, Version: version, Preview: pv, PeriodLabel: MMPeriodLabel(start, end), Voided: []int64{}}

	voidRows, err := tx.Query(`SELECT DISTINCT batch_id FROM mm_bill WHERE customer_id=$1 AND period_start=$2 AND period_end=$3 AND status='issued'`,
		customerID, start, end)
	if err != nil {
		return nil, err
	}
	for voidRows.Next() {
		var b int64
		if err := voidRows.Scan(&b); err != nil {
			voidRows.Close()
			return nil, err
		}
		res.Voided = append(res.Voided, b)
	}
	voidRows.Close()
	if _, err := tx.Exec(`UPDATE mm_bill SET status='void' WHERE customer_id=$1 AND period_start=$2 AND period_end=$3 AND status='issued'`,
		customerID, start, end); err != nil {
		return nil, fmt.Errorf("作废旧版本失败: %w", err)
	}

	var fx *MMDec
	if in.Customer.FxRate != "" && in.Customer.Currency != "" {
		d := MustMMDec(in.Customer.FxRate)
		fx = &d
	}
	confirmedList := strings.Join(confirm, ",")
	lineNo := 0
	for _, acc := range pv.Accounts {
		var accLines []MMBillLine
		for _, l := range pv.Lines {
			if l.Account == acc.Account {
				accLines = append(accLines, l)
			}
		}
		// 汇率每个账户行都存（同一客户同一批次一致），读取时不依赖哪一行恰好需要折算。
		var fxArg interface{}
		if fx != nil {
			fxArg = fx.Fixed(6)
		}
		var billID int64
		if err := tx.QueryRow(`INSERT INTO mm_bill (batch_id, customer_id, account, period_start, period_end, currency, settle_currency, fx_rate,
				version, status, line_count, zero_excluded, total_list, total_settle, adjust_list, adjust_settle, include_zero, confirmed, issued_at, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'issued',$10,$11,$12,$13,$14,$15,$16,$17,now(),$18) RETURNING id`,
			batchID, customerID, acc.Account, start, end, acc.Currency, in.Customer.Currency, fxArg, version,
			len(accLines), acc.ZeroExcluded, acc.ListTotal, acc.SettleTotal, acc.AdjustList, acc.AdjustSettle, includeZero, confirmedList, actor).Scan(&billID); err != nil {
			return nil, fmt.Errorf("写入账单失败: %w", err)
		}
		res.BillIDs = append(res.BillIDs, billID)
		if err := insertMMSnapshot(tx, billID, accLines, &lineNo); err != nil {
			return nil, err
		}
	}

	if err := mmAudit(tx, actor, "bill.issue", fmt.Sprintf("batch#%d", batchID), nil, map[string]interface{}{
		"customerId": customerID, "customer": in.Customer.Name, "period": start + "~" + end, "version": version,
		"lines": len(pv.Lines), "confirmed": confirm, "voided": res.Voided,
	}); err != nil {
		return nil, err
	}
	for _, v := range res.Voided {
		if err := mmAudit(tx, actor, "bill.void", fmt.Sprintf("batch#%d", v), nil, map[string]interface{}{"reason": fmt.Sprintf("被 v%d 取代", version)}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交出账失败: %w", err)
	}
	return res, nil
}

func insertMMSnapshot(tx *sql.Tx, billID int64, lines []MMBillLine, lineNo *int) error {
	const cols = 28
	const batch = 400
	for i := 0; i < len(lines); i += batch {
		end := i + batch
		if end > len(lines) {
			end = len(lines)
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO mm_bill_line_snap (bill_id, line_no, src_line_id, import_id, biz_date, key_id, key_name_raw, key_name_display,
			account, method, model, series_code, in_qty, out_qty, total_qty, list_amount, disc_amount, disc_rate, voucher, net_amount,
			q_cust, r_cust, o_off, p_off, rule_id_cust, rule_id_off, cust_unmatched, off_unmatched, flag, cust_note) VALUES `)
		args := make([]interface{}, 0, (end-i)*(cols+2))
		const n = cols + 2
		for j, l := range lines[i:end] {
			*lineNo++
			if j > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(")
			for c := 0; c < n; c++ {
				if c > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, "$%d", j*n+c+1)
			}
			sb.WriteString(")")
			stored := l.R.Round(6)
			if err := MMAssertSettle(*lineNo, l, stored); err != nil {
				return err
			}
			args = append(args, billID, *lineNo, l.ID, l.ImportID, l.BizDate, l.KeyID, l.KeyNameRaw, l.KeyDisplay,
				l.Account, l.Method, l.Model, l.SeriesCode, l.InQty, l.OutQty, l.TotalQty, l.List, l.Disc, l.Rate, l.Voucher, l.Net,
				l.Q, stored, l.O, l.P.Round(6), nullInt(l.RuleCust), nullInt(l.RuleOff), l.CustUnmatched, l.OffUnmatched, l.Flag, l.CustNote)
		}
		if _, err := tx.Exec(sb.String(), args...); err != nil {
			return fmt.Errorf("写入账单快照失败: %w", err)
		}
	}
	return nil
}

func nullInt(n int64) interface{} {
	if n == 0 {
		return nil
	}
	return n
}

// ---------- 读取已出账单 ----------

// MMBillRow 批次里的一个账户账单。
type MMBillRow struct {
	BillID       int64  `json:"billId"`
	Account      string `json:"account"`
	AccountLabel string `json:"accountLabel"`
	Currency     string `json:"currency"`
	LineCount    int    `json:"lineCount"`
	ZeroExcluded int    `json:"zeroExcluded"`
	TotalList    string `json:"totalList"`
	TotalSettle  string `json:"totalSettle"`
	AdjustList   string `json:"adjustList"`
	AdjustSettle string `json:"adjustSettle"`
}

// MMBatchInfo 出账批次（一次出账：同客户同账期的各账户账单共用一个批次与版本号）。
type MMBatchInfo struct {
	BatchID        int64       `json:"batchId"`
	CustomerID     int64       `json:"customerId"`
	CustomerName   string      `json:"customerName"`
	PeriodStart    string      `json:"periodStart"`
	PeriodEnd      string      `json:"periodEnd"`
	PeriodLabel    string      `json:"periodLabel"`
	Version        int         `json:"version"`
	Status         string      `json:"status"`
	SettleCurrency string      `json:"settleCurrency"`
	FxRate         string      `json:"fxRate"`
	IncludeZero    bool        `json:"includeZero"`
	Confirmed      string      `json:"confirmed"`
	IssuedAt       string      `json:"issuedAt"`
	CreatedBy      string      `json:"createdBy"`
	Bills          []MMBillRow `json:"bills"`
}

// ListMMBatches 出账批次列表（可按客户过滤），新的在前。
func ListMMBatches(cfg PGConfig, customerID int64) ([]MMBatchInfo, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	where, args := "", []interface{}{}
	if customerID > 0 {
		where, args = "WHERE b.customer_id = $1", append(args, customerID)
	}
	rows, err := db.Query(`
		SELECT b.id, b.batch_id, b.customer_id, c.name, b.account, b.period_start::text, b.period_end::text, b.currency, b.settle_currency,
		       COALESCE(b.fx_rate::text,''), b.version, b.status, b.line_count, b.zero_excluded,
		       b.total_list::text, b.total_settle::text, b.adjust_list::text, b.adjust_settle::text, b.include_zero, b.confirmed,
		       COALESCE(to_char(b.issued_at,'YYYY-MM-DD HH24:MI:SS'),''), b.created_by
		FROM mm_bill b JOIN mm_customer c ON c.id = b.customer_id `+where+` ORDER BY b.batch_id DESC, b.account`, args...)
	if err != nil {
		return nil, fmt.Errorf("查询账单失败: %w", err)
	}
	defer rows.Close()
	out := []MMBatchInfo{}
	idx := map[int64]int{}
	for rows.Next() {
		var info MMBatchInfo
		var br MMBillRow
		var fx, tl, ts, al, as string
		if err := rows.Scan(&br.BillID, &info.BatchID, &info.CustomerID, &info.CustomerName, &br.Account, &info.PeriodStart, &info.PeriodEnd,
			&br.Currency, &info.SettleCurrency, &fx, &info.Version, &info.Status, &br.LineCount, &br.ZeroExcluded, &tl, &ts, &al, &as,
			&info.IncludeZero, &info.Confirmed, &info.IssuedAt, &info.CreatedBy); err != nil {
			return nil, err
		}
		br.AccountLabel = MMAccountLabel(br.Account)
		br.TotalList, br.TotalSettle = MustMMDec(tl).Fixed(4), MustMMDec(ts).Fixed(4)
		br.AdjustList, br.AdjustSettle = MustMMDec(al).Fixed(4), MustMMDec(as).Fixed(4)
		if fx != "" {
			info.FxRate = MustMMDec(fx).Trim(6)
		}
		i, ok := idx[info.BatchID]
		if !ok {
			info.PeriodLabel = MMPeriodLabel(info.PeriodStart, info.PeriodEnd)
			info.Bills = []MMBillRow{}
			idx[info.BatchID] = len(out)
			out = append(out, info)
			i = len(out) - 1
		}
		out[i].Bills = append(out[i].Bills, br)
	}
	return out, rows.Err()
}

// MMIssuedBatch 一个批次的完整内容（来自快照）。
type MMIssuedBatch struct {
	Info     MMBatchInfo
	Lines    []MMBillLine
	Accounts []MMAccountSummary
}

// LoadMMBatch 读取批次快照。
func LoadMMBatch(cfg PGConfig, batchID int64) (*MMIssuedBatch, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return loadMMBatch(db, batchID)
}

func loadMMBatch(q mmQ, batchID int64) (*MMIssuedBatch, error) {
	rows, err := q.Query(`
		SELECT b.id, b.customer_id, c.name, b.account, b.period_start::text, b.period_end::text, b.currency, b.settle_currency,
		       COALESCE(b.fx_rate::text,''), b.version, b.status, b.line_count, b.zero_excluded,
		       b.total_list::text, b.total_settle::text, b.adjust_list::text, b.adjust_settle::text, b.include_zero, b.confirmed,
		       COALESCE(to_char(b.issued_at,'YYYY-MM-DD HH24:MI:SS'),''), b.created_by
		FROM mm_bill b JOIN mm_customer c ON c.id = b.customer_id WHERE b.batch_id = $1 ORDER BY b.account`, batchID)
	if err != nil {
		return nil, fmt.Errorf("读取账单失败: %w", err)
	}
	out := &MMIssuedBatch{Info: MMBatchInfo{BatchID: batchID, Bills: []MMBillRow{}}}
	curByAcc := map[string]string{}
	billAcc := map[int64]string{}
	zeroEx := map[string]int{}
	var fxStr string
	for rows.Next() {
		var br MMBillRow
		var tl, ts, al, as, rowFx string
		info := &out.Info
		if err := rows.Scan(&br.BillID, &info.CustomerID, &info.CustomerName, &br.Account, &info.PeriodStart, &info.PeriodEnd,
			&br.Currency, &info.SettleCurrency, &rowFx, &info.Version, &info.Status, &br.LineCount, &br.ZeroExcluded, &tl, &ts, &al, &as,
			&info.IncludeZero, &info.Confirmed, &info.IssuedAt, &info.CreatedBy); err != nil {
			rows.Close()
			return nil, err
		}
		if rowFx != "" {
			fxStr = rowFx // 老数据里汇率只存在需要折算的那一行，取非空的
		}
		br.AccountLabel = MMAccountLabel(br.Account)
		br.TotalList, br.TotalSettle = MustMMDec(tl).Fixed(4), MustMMDec(ts).Fixed(4)
		br.AdjustList, br.AdjustSettle = MustMMDec(al).Fixed(4), MustMMDec(as).Fixed(4)
		info.Bills = append(info.Bills, br)
		curByAcc[br.Account] = br.Currency
		billAcc[br.BillID] = br.Account
		zeroEx[br.Account] = br.ZeroExcluded
	}
	rows.Close()
	if len(out.Info.Bills) == 0 {
		return nil, fmt.Errorf("账单批次不存在")
	}
	info := &out.Info
	info.PeriodLabel = MMPeriodLabel(info.PeriodStart, info.PeriodEnd)
	var fx *MMDec
	if fxStr != "" {
		d := MustMMDec(fxStr)
		fx = &d
		info.FxRate = d.Trim(6)
	}

	lrows, err := q.Query(`
		SELECT s.bill_id, s.src_line_id, s.import_id, s.biz_date::text, s.key_id, s.key_name_raw, s.key_name_display, s.account, s.method, s.model,
		       s.series_code, s.in_qty::text, s.out_qty::text, s.total_qty::text, s.list_amount::text, s.disc_amount::text, s.disc_rate::text,
		       s.voucher::text, s.net_amount::text, s.q_cust::text, s.r_cust::text, s.o_off::text, s.p_off::text,
		       COALESCE(s.rule_id_cust,0), COALESCE(s.rule_id_off,0), s.cust_unmatched, s.off_unmatched, s.flag, s.cust_note
		FROM mm_bill_line_snap s JOIN mm_bill b ON b.id = s.bill_id WHERE b.batch_id = $1 ORDER BY s.account, s.line_no`, batchID)
	if err != nil {
		return nil, fmt.Errorf("读取账单快照失败: %w", err)
	}
	defer lrows.Close()
	for lrows.Next() {
		var l MMBillLine
		var billID int64
		var srcID, impID sql.NullInt64
		var inQ, outQ, totQ, list, disc, rate, vou, net, q, r, o, p string
		if err := lrows.Scan(&billID, &srcID, &impID, &l.BizDate, &l.KeyID, &l.KeyNameRaw, &l.KeyDisplay, &l.Account, &l.Method, &l.Model,
			&l.SeriesCode, &inQ, &outQ, &totQ, &list, &disc, &rate, &vou, &net, &q, &r, &o, &p,
			&l.RuleCust, &l.RuleOff, &l.CustUnmatched, &l.OffUnmatched, &l.Flag, &l.CustNote); err != nil {
			return nil, err
		}
		l.ID, l.ImportID = srcID.Int64, impID.Int64
		l.Currency = curByAcc[l.Account]
		l.InQty, l.OutQty, l.TotalQty = MustMMDec(inQ), MustMMDec(outQ), MustMMDec(totQ)
		l.List, l.Disc, l.Rate, l.Voucher, l.Net = MustMMDec(list), MustMMDec(disc), MustMMDec(rate), MustMMDec(vou), MustMMDec(net)
		l.Q, l.O = MustMMDec(q), MustMMDec(o)
		// 金额一律由「结算原价 × 折扣」重算，与出账时的断言口径一致（库里的 6 位值只是它的舍入）。
		l.R = l.List.Mul(l.Q)
		l.P = l.List.Mul(l.O)
		l.N = l.Disc.Sub(l.Voucher)
		_, _ = r, p
		out.Lines = append(out.Lines, l)
	}
	if err := lrows.Err(); err != nil {
		return nil, err
	}
	out.Accounts = MMSummarizeAccounts(out.Lines, info.SettleCurrency, fx, zeroEx)
	return out, nil
}

// VoidMMBatch 作废一个批次（快照保留）。
func VoidMMBatch(cfg PGConfig, batchID int64, reason, actor string) error {
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.Exec(`UPDATE mm_bill SET status='void' WHERE batch_id=$1 AND status='issued'`, batchID)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("没有可作废的有效账单（可能已作废）")
	}
	if err := mmAudit(tx, actor, "bill.void", fmt.Sprintf("batch#%d", batchID), nil, map[string]string{"reason": reason}); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- 版本差异 ----------

// MMDiffRow 行级差异。
type MMDiffRow struct {
	Kind    string `json:"kind"` // added / removed / changed
	BizDate string `json:"bizDate"`
	KeyID   string `json:"keyId"`
	KeyName string `json:"keyName"`
	Account string `json:"account"`
	Method  string `json:"method"`
	Model   string `json:"model"`
	ListA   string `json:"listA"`
	ListB   string `json:"listB"`
	QA      string `json:"qA"`
	QB      string `json:"qB"`
	RA      string `json:"rA"`
	RB      string `json:"rB"`
}

// MMDiffTotals 各账户的合计对比（正常消耗口径）。
type MMDiffTotals struct {
	Account      string `json:"account"`
	Currency     string `json:"currency"`
	ListA        string `json:"listA"`
	ListB        string `json:"listB"`
	SettleA      string `json:"settleA"`
	SettleB      string `json:"settleB"`
	SettleDelta  string `json:"settleDelta"`
	AccountLabel string `json:"accountLabel"`
}

// MMDiff 两个版本的差异。
type MMDiff struct {
	A         MMBatchInfo    `json:"a"`
	B         MMBatchInfo    `json:"b"`
	Added     int            `json:"added"`
	Removed   int            `json:"removed"`
	Changed   int            `json:"changed"`
	Unchanged int            `json:"unchanged"`
	Totals    []MMDiffTotals `json:"totals"`
	Rows      []MMDiffRow    `json:"rows"`
}

// mmDiffKeys 给每行一个稳定的键：同一天同 Key 同账户同接口同模型出现多次时，按（原价, 折扣）排序后加序号。
func mmDiffKeys(lines []MMBillLine) map[string]MMBillLine {
	groups := map[string][]MMBillLine{}
	for _, l := range lines {
		k := strings.Join([]string{l.BizDate, l.KeyID, l.Account, l.Method, l.Model}, "|")
		groups[k] = append(groups[k], l)
	}
	out := map[string]MMBillLine{}
	for k, g := range groups {
		sort.SliceStable(g, func(i, j int) bool {
			if c := g[i].List.Cmp(g[j].List); c != 0 {
				return c < 0
			}
			return g[i].Q.Cmp(g[j].Q) < 0
		})
		for n, l := range g {
			out[fmt.Sprintf("%s|%d", k, n)] = l
		}
	}
	return out
}

// DiffMMBatches 对比两个批次（通常是同客户同账期的 v1 / v2）。
func DiffMMBatches(cfg PGConfig, a, b int64) (*MMDiff, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ba, err := loadMMBatch(db, a)
	if err != nil {
		return nil, err
	}
	bb, err := loadMMBatch(db, b)
	if err != nil {
		return nil, err
	}
	return MMDiffBatches(ba, bb), nil
}

// MMDiffBatches 纯函数版差异计算。
func MMDiffBatches(ba, bb *MMIssuedBatch) *MMDiff {
	d := &MMDiff{A: ba.Info, B: bb.Info, Rows: []MMDiffRow{}, Totals: []MMDiffTotals{}}
	ma, mb := mmDiffKeys(ba.Lines), mmDiffKeys(bb.Lines)
	keys := map[string]bool{}
	for k := range ma {
		keys[k] = true
	}
	for k := range mb {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	row := func(kind string, la, lb *MMBillLine) MMDiffRow {
		base := la
		if base == nil {
			base = lb
		}
		r := MMDiffRow{Kind: kind, BizDate: base.BizDate, KeyID: base.KeyID, KeyName: base.KeyDisplay, Account: base.Account, Method: base.Method, Model: base.Model}
		if la != nil {
			r.ListA, r.QA, r.RA = la.List.Fixed(4), la.Q.Trim(4), la.R.Fixed(4)
		}
		if lb != nil {
			r.ListB, r.QB, r.RB = lb.List.Fixed(4), lb.Q.Trim(4), lb.R.Fixed(4)
		}
		return r
	}
	for _, k := range sorted {
		la, oka := ma[k]
		lb, okb := mb[k]
		switch {
		case oka && !okb:
			d.Removed++
			d.Rows = append(d.Rows, row("removed", &la, nil))
		case !oka && okb:
			d.Added++
			d.Rows = append(d.Rows, row("added", nil, &lb))
		case !la.List.Equal(lb.List) || !la.Q.Equal(lb.Q) || !la.R.Round(6).Equal(lb.R.Round(6)):
			d.Changed++
			d.Rows = append(d.Rows, row("changed", &la, &lb))
		default:
			d.Unchanged++
		}
	}
	sa, sb := map[string]MMAccountSummary{}, map[string]MMAccountSummary{}
	accs := map[string]bool{}
	for _, s := range ba.Accounts {
		sa[s.Account], accs[s.Account] = s, true
	}
	for _, s := range bb.Accounts {
		sb[s.Account], accs[s.Account] = s, true
	}
	names := make([]string, 0, len(accs))
	for a := range accs {
		names = append(names, a)
	}
	sort.Strings(names)
	for _, a := range names {
		x, y := sa[a], sb[a]
		cur := x.Currency
		if cur == "" {
			cur = y.Currency
		}
		d.Totals = append(d.Totals, MMDiffTotals{Account: a, AccountLabel: MMAccountLabel(a), Currency: cur,
			ListA: x.ListTotal.Fixed(4), ListB: y.ListTotal.Fixed(4), SettleA: x.SettleTotal.Fixed(4), SettleB: y.SettleTotal.Fixed(4),
			SettleDelta: y.SettleTotal.Sub(x.SettleTotal).Fixed(4)})
	}
	return d
}
