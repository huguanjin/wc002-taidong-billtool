package billing

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// 官方账单导入：写入导入批次与明细，并顺带提取 Key / 模型主数据。

// MMAlreadyImportedError 同一份文件（hash）+ 账户 + 账期已经导入过。
type MMAlreadyImportedError struct {
	ImportID   int64
	ImportedAt string
}

func (e *MMAlreadyImportedError) Error() string {
	return fmt.Sprintf("该文件已导入过（批次 #%d，%s），请选择覆盖或取消", e.ImportID, e.ImportedAt)
}

// MMImportOptions 单个 sheet 的导入参数。
type MMImportOptions struct {
	Account     string
	PeriodStart string // 解析不到账期时由用户确认后传入；传了就以传入为准
	PeriodEnd   string
	Overwrite   bool
	Actor       string
}

// MMKeyChange 名称变更的 Key。
type MMKeyChange struct {
	KeyID   string `json:"keyId"`
	OldName string `json:"oldName"`
	NewName string `json:"newName"`
}

// MMKeyStats 提取 Key 的三类统计：新增 / 名称变更 / 无变化。
type MMKeyStats struct {
	New         int           `json:"new"`
	Changed     int           `json:"changed"`
	Unchanged   int           `json:"unchanged"`
	NewKeys     []string      `json:"newKeys"`
	ChangedKeys []MMKeyChange `json:"changedKeys"`
}

// MMImportResult 导入结果页展示的内容。
type MMImportResult struct {
	ImportID    int64      `json:"importId"`
	Account     string     `json:"account"`
	Currency    string     `json:"currency"`
	Period      string     `json:"period"`
	PeriodStart string     `json:"periodStart"`
	PeriodEnd   string     `json:"periodEnd"`
	RowCount    int        `json:"rowCount"`
	ListTotal   string     `json:"listTotal"`
	KeyCount    int        `json:"keyCount"`
	ModelCount  int        `json:"modelCount"`
	Overwritten bool       `json:"overwritten"`
	Keys        MMKeyStats `json:"keys"`
	NewModels   []string   `json:"newModels"`
	Warnings    []string   `json:"warnings"`
	// 账户级调账（官方补偿行）：行数与券后金额，已含在 RowCount / ListTotal 里，不属于任何 Key。
	AcctAdjustRows int    `json:"acctAdjustRows"`
	AcctAdjustNet  string `json:"acctAdjustNet"`
	ExcludedRows   int    `json:"excludedRows"`
	// 被本次导入覆盖掉的同账户同账期批次（来自别的文件）。
	Replaced []MMImportBrief `json:"replaced"`
}

// MMImportBrief 导入批次列表项。
type MMImportBrief struct {
	ID            int64  `json:"id"`
	FileHash      string `json:"fileHash"`
	FileName      string `json:"fileName"`
	Account       string `json:"account"`
	Currency      string `json:"currency"`
	Period        string `json:"period"`
	PeriodStart   string `json:"periodStart"`
	PeriodEnd     string `json:"periodEnd"`
	RowCount      int    `json:"rowCount"`
	ListTotal     string `json:"listTotal"`
	OverviewTotal string `json:"overviewTotal"`
	KeyCount      int    `json:"keyCount"`
	ModelCount    int    `json:"modelCount"`
	ImportedAt    string `json:"importedAt"`
	ImportedBy    string `json:"importedBy"`
	Status        string `json:"status"`
}

func mmPeriodText(start, end string) string { return start + "~" + end }

func mmValidDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// MMCheckImport 预检：这份文件是否已导入、会覆盖哪些批次、与哪些批次账期重叠。不写库。
type MMImportCheck struct {
	Existing *MMImportBrief  `json:"existing"` // 同 hash+账户+账期
	Replaces []MMImportBrief `json:"replaces"` // 同账户同账期、来自别的文件：导入即覆盖
	Overlaps []MMImportBrief `json:"overlaps"` // 同账户、账期重叠但不相同的其他批次
}

func MMCheckImport(cfg PGConfig, fileHash, account, start, end string) (*MMImportCheck, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	out := &MMImportCheck{Replaces: []MMImportBrief{}, Overlaps: []MMImportBrief{}}
	if start == "" || end == "" {
		return out, nil
	}
	all, err := listMMImports(db, "WHERE account = $1 AND period_start <= $3::date AND period_end >= $2::date", account, start, end)
	if err != nil {
		return nil, err
	}
	for i := range all {
		switch {
		case all[i].Period != mmPeriodText(start, end):
			out.Overlaps = append(out.Overlaps, all[i])
		case all[i].FileHash == fileHash:
			b := all[i]
			out.Existing = &b
		default:
			out.Replaces = append(out.Replaces, all[i])
		}
	}
	return out, nil
}

// ListMMImports 导入批次列表，新的在前。
func ListMMImports(cfg PGConfig) ([]MMImportBrief, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return listMMImports(db, "")
}

func listMMImports(db *sql.DB, where string, args ...interface{}) ([]MMImportBrief, error) {
	return listMMImportsQ(db, where, args...)
}

func listMMImportsQ(db mmQ, where string, args ...interface{}) ([]MMImportBrief, error) {
	rows, err := db.Query(`
		SELECT id, file_hash, file_name, account, currency, period, period_start::text, period_end::text,
		       row_count, list_total::text, COALESCE(overview_total::text,''), key_count, model_count,
		       to_char(imported_at,'YYYY-MM-DD HH24:MI:SS'), imported_by, status
		FROM mm_bill_import `+where+` ORDER BY id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("查询导入批次失败: %w", err)
	}
	defer rows.Close()
	out := []MMImportBrief{}
	for rows.Next() {
		var b MMImportBrief
		var lt, ot string
		if err := rows.Scan(&b.ID, &b.FileHash, &b.FileName, &b.Account, &b.Currency, &b.Period, &b.PeriodStart, &b.PeriodEnd,
			&b.RowCount, &lt, &ot, &b.KeyCount, &b.ModelCount, &b.ImportedAt, &b.ImportedBy, &b.Status); err != nil {
			return nil, err
		}
		b.ListTotal = MustMMDec(lt).Fixed(4)
		if ot != "" {
			b.OverviewTotal = MustMMDec(ot).Fixed(4)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// mmInferUnitType 按接口 method / 模型名推断计量单位，新模型入库时的默认值（可在界面改）。
func mmInferUnitType(method, model string) string {
	m := strings.ToLower(method)
	n := strings.ToLower(model)
	switch {
	case strings.Contains(m, "video") || strings.Contains(n, "hailuo") || strings.Contains(n, "-h3"):
		return "video"
	case strings.Contains(m, "t2a") || strings.Contains(n, "speech"):
		return "char"
	case strings.Contains(m, "chatcompletion") || strings.Contains(m, "cache") || strings.Contains(m, "embedding"):
		return "token"
	}
	return "call"
}

// MMImportSheet 把一个解析好的 sheet 落库：批次 + 明细 + Key/模型主数据，同一事务内完成。
func MMImportSheet(cfg PGConfig, file *MMParsedFile, opt MMImportOptions) (*MMImportResult, error) {
	var sh *MMParsedSheet
	for i := range file.Sheets {
		if file.Sheets[i].Account == opt.Account {
			sh = &file.Sheets[i]
		}
	}
	if sh == nil {
		return nil, fmt.Errorf("文件里没有账户「%s」的明细 sheet", MMAccountLabel(opt.Account))
	}
	start, end := sh.PeriodStart, sh.PeriodEnd
	if opt.PeriodStart != "" || opt.PeriodEnd != "" {
		start, end = opt.PeriodStart, opt.PeriodEnd
	}
	if start == "" || end == "" {
		return nil, fmt.Errorf("没有解析到账期，请手动确认账期后再导入")
	}
	if !mmValidDate(start) || !mmValidDate(end) || start > end {
		return nil, fmt.Errorf("账期不合法：%s ~ %s", start, end)
	}
	period := mmPeriodText(start, end)

	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	res := &MMImportResult{
		Account: sh.Account, Currency: sh.Currency, Period: period, PeriodStart: start, PeriodEnd: end,
		RowCount: len(sh.Rows), ListTotal: sh.ListTotal.Fixed(4), KeyCount: sh.KeyCount, ModelCount: sh.ModelCount,
		NewModels: []string{}, Warnings: append([]string{}, sh.Warnings...),
		AcctAdjustRows: sh.AcctAdjustRows, AcctAdjustNet: sh.AcctAdjustNet.Fixed(4), ExcludedRows: sh.ExcludedRows,
		Replaced: []MMImportBrief{},
	}
	res.Keys.NewKeys, res.Keys.ChangedKeys = []string{}, []MMKeyChange{}

	// 先读出提取前的 Key 状态：「新增 / 名称变更」要和导入前比。
	keyIDs := make([]string, 0, sh.KeyCount)
	seen := map[string]bool{}
	for _, r := range sh.Rows {
		if r.AcctAdjust {
			continue // 账户级调账不属于任何 Key
		}
		if !seen[r.KeyID] {
			seen[r.KeyID] = true
			keyIDs = append(keyIDs, r.KeyID)
		}
	}
	type oldKey struct {
		latest string
		last   sql.NullString
	}
	oldKeys := map[string]oldKey{}
	rows, err := tx.Query(`SELECT key_id, latest_name, last_period::text FROM mm_key WHERE key_id = ANY($1)`, keyIDs)
	if err != nil {
		return nil, fmt.Errorf("读取 Key 主数据失败: %w", err)
	}
	for rows.Next() {
		var id string
		var k oldKey
		if err := rows.Scan(&id, &k.latest, &k.last); err != nil {
			rows.Close()
			return nil, err
		}
		oldKeys[id] = k
	}
	rows.Close()
	oldAlias := map[string]map[string]bool{}
	rows, err = tx.Query(`SELECT key_id, name FROM mm_key_alias WHERE key_id = ANY($1)`, keyIDs)
	if err != nil {
		return nil, fmt.Errorf("读取 Key 曾用名失败: %w", err)
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		if oldAlias[id] == nil {
			oldAlias[id] = map[string]bool{}
		}
		oldAlias[id][name] = true
	}
	rows.Close()

	// 批次：同 hash+账户+账期已存在 → 必须显式覆盖。
	var importID int64
	var existingAt string
	err = tx.QueryRow(`SELECT id, to_char(imported_at,'YYYY-MM-DD HH24:MI:SS') FROM mm_bill_import
		WHERE file_hash=$1 AND account=$2 AND period=$3 FOR UPDATE`, file.FileHash, sh.Account, period).Scan(&importID, &existingAt)
	switch {
	case err == sql.ErrNoRows:
		importID = 0
	case err != nil:
		return nil, fmt.Errorf("检查重复导入失败: %w", err)
	}
	if importID != 0 {
		if !opt.Overwrite {
			return nil, &MMAlreadyImportedError{ImportID: importID, ImportedAt: existingAt}
		}
		var before []MMImportBrief
		before, err = listMMImports(db, "WHERE id = $1", importID)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM mm_bill_line WHERE import_id=$1`, importID); err != nil {
			return nil, fmt.Errorf("清理旧明细失败: %w", err)
		}
		if _, err := tx.Exec(`UPDATE mm_bill_import SET file_name=$2, currency=$3, period_start=$4, period_end=$5,
			row_count=$6, list_total=$7, overview_total=$8, key_count=$9, model_count=$10,
			imported_at=now(), imported_by=$11 WHERE id=$1`,
			importID, file.FileName, sh.Currency, start, end, len(sh.Rows), sh.ListTotal, nullDec(sh.OverviewTotal),
			sh.KeyCount, sh.ModelCount, opt.Actor); err != nil {
			return nil, fmt.Errorf("更新导入批次失败: %w", err)
		}
		var b interface{}
		if len(before) > 0 {
			b = before[0]
		}
		if err := mmAudit(tx, opt.Actor, "import.overwrite", fmt.Sprintf("import#%d", importID), b, res); err != nil {
			return nil, err
		}
		res.Overwritten = true
	} else {
		err = tx.QueryRow(`INSERT INTO mm_bill_import (file_hash, file_name, account, currency, period, period_start, period_end,
			row_count, list_total, overview_total, key_count, model_count, imported_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
			file.FileHash, file.FileName, sh.Account, sh.Currency, period, start, end,
			len(sh.Rows), sh.ListTotal, nullDec(sh.OverviewTotal), sh.KeyCount, sh.ModelCount, opt.Actor).Scan(&importID)
		if err != nil {
			return nil, fmt.Errorf("写入导入批次失败: %w", err)
		}
	}
	res.ImportID = importID

	// 按月覆盖、不累加：同账户同账期、来自别的文件的批次，由这次导入取代。
	// （官方每月给一份账单，重新给的版本文件内容不同、hash 不同，但说的是同一个月。）
	replaced, err := listMMImportsQ(tx, "WHERE account = $1 AND period = $2 AND id <> $3", sh.Account, period, importID)
	if err != nil {
		return nil, err
	}
	refreshKeys := append([]string{}, keyIDs...)
	for _, old := range replaced {
		krows, err := tx.Query(`SELECT DISTINCT key_id FROM mm_bill_line WHERE import_id=$1 AND key_id IS NOT NULL`, old.ID)
		if err != nil {
			return nil, fmt.Errorf("读取被覆盖批次失败: %w", err)
		}
		for krows.Next() {
			var k string
			if err := krows.Scan(&k); err != nil {
				krows.Close()
				return nil, err
			}
			if !seen[k] {
				seen[k] = true
				refreshKeys = append(refreshKeys, k)
			}
		}
		krows.Close()
		if _, err := tx.Exec(`DELETE FROM mm_bill_import WHERE id=$1`, old.ID); err != nil {
			return nil, fmt.Errorf("覆盖旧批次失败: %w", err)
		}
		if err := mmAudit(tx, opt.Actor, "import.replace", fmt.Sprintf("import#%d", old.ID), old,
			map[string]interface{}{"replacedBy": importID, "fileName": file.FileName, "fileHash": file.FileHash}); err != nil {
			return nil, err
		}
		res.Replaced = append(res.Replaced, old)
	}

	// Key 主数据：名称取该 Key 在本文件里日期最晚的那条；比库里更旧的账单不覆盖现名。
	type keyInfo struct {
		latestName string
		latestDate string
		maxDate    string
		names      map[string]string // name → 该名称在本文件里最早出现的日期
	}
	infos := map[string]*keyInfo{}
	for _, r := range sh.Rows {
		if r.AcctAdjust {
			continue
		}
		ki := infos[r.KeyID]
		if ki == nil {
			ki = &keyInfo{names: map[string]string{}}
			infos[r.KeyID] = ki
		}
		if r.BizDate >= ki.latestDate {
			ki.latestDate, ki.latestName = r.BizDate, r.KeyName
		}
		if r.BizDate > ki.maxDate {
			ki.maxDate = r.BizDate
		}
		if first, ok := ki.names[r.KeyName]; !ok || r.BizDate < first {
			ki.names[r.KeyName] = r.BizDate
		}
	}
	sort.Strings(keyIDs)
	for _, id := range keyIDs {
		ki := infos[id]
		old, exists := oldKeys[id]
		switch {
		case !exists:
			res.Keys.New++
			res.Keys.NewKeys = append(res.Keys.NewKeys, id)
			if _, err := tx.Exec(`INSERT INTO mm_key (key_id, latest_name) VALUES ($1,$2)`, id, ki.latestName); err != nil {
				return nil, fmt.Errorf("写入 Key 失败: %w", err)
			}
		default:
			newer := !old.last.Valid || ki.maxDate >= old.last.String
			changed := false
			for n := range ki.names {
				if !oldAlias[id][n] && n != old.latest {
					changed = true
				}
			}
			if newer && ki.latestName != old.latest {
				changed = true
				if _, err := tx.Exec(`UPDATE mm_key SET latest_name=$2, updated_at=now() WHERE key_id=$1`, id, ki.latestName); err != nil {
					return nil, fmt.Errorf("更新 Key 现名失败: %w", err)
				}
			}
			if changed {
				res.Keys.Changed++
				res.Keys.ChangedKeys = append(res.Keys.ChangedKeys, MMKeyChange{KeyID: id, OldName: old.latest, NewName: ki.latestName})
			} else {
				res.Keys.Unchanged++
			}
		}
		// 历史名称只追加，不覆盖。
		for n, first := range ki.names {
			if n == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO mm_key_alias (key_id, name, period) VALUES ($1,$2,$3) ON CONFLICT (key_id, name) DO NOTHING`,
				id, n, first[:7]); err != nil {
				return nil, fmt.Errorf("写入 Key 曾用名失败: %w", err)
			}
		}
	}

	// 模型主数据：新模型默认「未分类」。
	methodCount := map[string]map[string]int{}
	for _, r := range sh.Rows {
		if r.AcctAdjust {
			continue // 「账单调整 / manual_refund」不是模型
		}
		if methodCount[r.Model] == nil {
			methodCount[r.Model] = map[string]int{}
		}
		methodCount[r.Model][r.Method]++
	}
	modelNames := make([]string, 0, len(methodCount))
	for m := range methodCount {
		modelNames = append(modelNames, m)
	}
	sort.Strings(modelNames)
	for _, m := range modelNames {
		bestMethod, best := "", -1
		for me, c := range methodCount[m] {
			if c > best || (c == best && me < bestMethod) {
				bestMethod, best = me, c
			}
		}
		r, err := tx.Exec(`INSERT INTO mm_model (model_name, series_code, unit_type) VALUES ($1,$2,$3) ON CONFLICT (model_name) DO NOTHING`,
			m, MMSeriesUnclassified, mmInferUnitType(bestMethod, m))
		if err != nil {
			return nil, fmt.Errorf("写入模型失败: %w", err)
		}
		if n, _ := r.RowsAffected(); n > 0 {
			res.NewModels = append(res.NewModels, m)
		}
	}

	if err := mmInsertLines(tx, importID, sh.Rows); err != nil {
		return nil, err
	}
	if err := mmRefreshKeyPeriods(tx, refreshKeys); err != nil {
		return nil, err
	}
	if !res.Overwritten {
		if err := mmAudit(tx, opt.Actor, "import.create", fmt.Sprintf("import#%d", importID), nil, res); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交导入失败: %w", err)
	}
	return res, nil
}

func nullDec(d *MMDec) interface{} {
	if d == nil {
		return nil
	}
	return d.Fixed(6)
}

func nullDecVal(d *MMDec) interface{} { return nullDec(d) }

// mmInsertLines 分批多行插入明细。
func mmInsertLines(tx *sql.Tx, importID int64, rows []MMRawLine) error {
	const cols = 18
	const batch = 500
	for i := 0; i < len(rows); i += batch {
		end := i + batch
		if end > len(rows) {
			end = len(rows)
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO mm_bill_line (import_id, src_row, biz_date, key_id, key_name_raw, method, model,
			in_qty, out_qty, total_qty, list_amount, disc_amount, disc_rate, voucher, net_amount, q_cust, o_off, flag) VALUES `)
		args := make([]interface{}, 0, (end-i)*cols)
		for j, r := range rows[i:end] {
			if j > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(")
			for c := 0; c < cols; c++ {
				if c > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, "$%d", j*cols+c+1)
			}
			sb.WriteString(")")
			var keyID interface{}
			if !r.AcctAdjust {
				keyID = r.KeyID
			}
			args = append(args, importID, r.SrcRow, r.BizDate, keyID, r.KeyName, r.Method, r.Model,
				r.InQty.Fixed(6), r.OutQty.Fixed(6), r.Total.Fixed(6), r.List.Fixed(6), r.Disc.Fixed(6), r.Rate.Fixed(6),
				r.Voucher.Fixed(6), r.Net.Fixed(6), nullDecVal(r.ManualCust), nullDecVal(r.ManualOff), mmLineFlagOf(r.KeyID, r.List))
		}
		if _, err := tx.Exec(sb.String(), args...); err != nil {
			return fmt.Errorf("写入账单明细失败: %w", err)
		}
	}
	return nil
}

// mmRefreshKeyPeriods 按明细重算 Key 的首末消费日期（导入 / 覆盖 / 删除批次后调用）。
func mmRefreshKeyPeriods(tx *sql.Tx, keyIDs []string) error {
	if len(keyIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE mm_key SET first_period = NULL, last_period = NULL, updated_at = now() WHERE key_id = ANY($1)`, keyIDs); err != nil {
		return fmt.Errorf("重算 Key 账期失败: %w", err)
	}
	if _, err := tx.Exec(`UPDATE mm_key k SET first_period = s.mn, last_period = s.mx
		FROM (SELECT key_id, min(biz_date) mn, max(biz_date) mx FROM mm_bill_line WHERE key_id = ANY($1) GROUP BY key_id) s
		WHERE k.key_id = s.key_id`, keyIDs); err != nil {
		return fmt.Errorf("重算 Key 账期失败: %w", err)
	}
	return nil
}

// DeleteMMImport 删除一个导入批次（明细随之级联删除）。已出账的快照不受影响。
func DeleteMMImport(cfg PGConfig, id int64, actor string) error {
	db, err := mmOpen(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	before, err := listMMImports(db, "WHERE id = $1", id)
	if err != nil {
		return err
	}
	if len(before) == 0 {
		return fmt.Errorf("导入批次不存在（可能已被删除）")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var keyIDs []string
	rows, err := tx.Query(`SELECT DISTINCT key_id FROM mm_bill_line WHERE import_id=$1 AND key_id IS NOT NULL`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		keyIDs = append(keyIDs, k)
	}
	rows.Close()

	if _, err := tx.Exec(`DELETE FROM mm_bill_import WHERE id=$1`, id); err != nil {
		return fmt.Errorf("删除导入批次失败: %w", err)
	}
	if err := mmRefreshKeyPeriods(tx, keyIDs); err != nil {
		return err
	}
	if err := mmAudit(tx, actor, "import.delete", fmt.Sprintf("import#%d", id), before[0], nil); err != nil {
		return err
	}
	return tx.Commit()
}

// RepairMMOverviewTotals 修正导入批次里存错的「总览结算原价」。
//
// 旧版解析器会把总览页下方另一张表（返券归属：首列也是账户，也有国内 / 海外两行）里的金额读成结算原价，
// 存进 overview_total，出账时就报「金额不守恒」。这里只看总览值与明细合计对不上的批次：
// 用现在的解析器重读上传的原件，读到的值不同就更正并记审计；原件不在或读不出来的不动。幂等。
func RepairMMOverviewTotals(cfg PGConfig, uploadDir string) (int, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, file_hash, account, overview_total::text FROM mm_bill_import
		WHERE overview_total IS NOT NULL AND abs(overview_total - list_total) > 0.01 ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("检查导入批次的总览金额失败: %w", err)
	}
	type item struct {
		id            int64
		hash, account string
		old           MMDec
	}
	var items []item
	for rows.Next() {
		var it item
		var old string
		if err := rows.Scan(&it.id, &it.hash, &it.account, &old); err != nil {
			rows.Close()
			return 0, err
		}
		it.old = MustMMDec(old)
		items = append(items, it)
	}
	rows.Close()

	fixed := 0
	overviews := map[string]map[string]mmOverviewInfo{}
	for _, it := range items {
		ov, ok := overviews[it.hash]
		if !ok {
			f, err := excelize.OpenFile(filepath.Join(uploadDir, it.hash+".xlsx"))
			if err != nil {
				overviews[it.hash] = nil
				continue
			}
			ov = mmReadOverview(f, excelize.Options{RawCellValue: true})
			f.Close()
			overviews[it.hash] = ov
		}
		if ov == nil {
			continue
		}
		var now interface{}
		if t := ov[it.account].total; t != nil {
			if t.Round(6).Equal(it.old.Round(6)) {
				continue // 文件里的总览确实就是这个数：是官方文件自己对不上，不是读错
			}
			now = t.Fixed(6)
		}
		tx, err := db.Begin()
		if err != nil {
			return fixed, err
		}
		if _, err := tx.Exec(`UPDATE mm_bill_import SET overview_total = $2 WHERE id = $1`, it.id, now); err != nil {
			tx.Rollback()
			return fixed, fmt.Errorf("更正总览金额失败: %w", err)
		}
		if err := mmAudit(tx, "system", "import.repair_overview", fmt.Sprintf("import#%d", it.id),
			map[string]interface{}{"overviewTotal": it.old.Fixed(6)}, map[string]interface{}{"overviewTotal": now}); err != nil {
			tx.Rollback()
			return fixed, err
		}
		if err := tx.Commit(); err != nil {
			return fixed, err
		}
		fixed++
	}
	return fixed, nil
}
