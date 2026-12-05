package billing

import (
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// MiniMax 客户与 Key 绑定。

// MMCustomer 客户。
type MMCustomer struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Currency  string  `json:"currency"` // 结算币种 CNY / USD；空 = 不指定，国内 CNY、海外 USD 各按原币种结算
	FxRate    string  `json:"fxRate"`   // 账单币种≠结算币种时的汇率：1 单位外币 = FxRate 单位结算币种
	Status    string  `json:"status"`
	Note      string  `json:"note"`
	KeyCount  int     `json:"keyCount"`
	UpdatedAt string  `json:"updatedAt"`
	Keys      []MMKey `json:"keys,omitempty"`
}

// MMCustomerInput 新增/编辑客户的入参。ID 为 0 表示新增。
type MMCustomerInput struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
	FxRate   string `json:"fxRate"`
	Status   string `json:"status"`
	Note     string `json:"note"`
}

// ListMMCustomers 客户列表（含绑定 Key 数）。
func ListMMCustomers(cfg PGConfig, withKeys bool) ([]MMCustomer, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT c.id, c.name, c.currency, COALESCE(c.fx_rate::text,''), c.status, c.note,
		       to_char(c.updated_at,'YYYY-MM-DD HH24:MI:SS'),
		       (SELECT COUNT(*) FROM mm_customer_key ck WHERE ck.customer_id = c.id)
		FROM mm_customer c ORDER BY c.status, c.name`)
	if err != nil {
		return nil, fmt.Errorf("查询客户失败: %w", err)
	}
	out := []MMCustomer{}
	for rows.Next() {
		var c MMCustomer
		if err := rows.Scan(&c.ID, &c.Name, &c.Currency, &c.FxRate, &c.Status, &c.Note, &c.UpdatedAt, &c.KeyCount); err != nil {
			rows.Close()
			return nil, err
		}
		if c.FxRate != "" {
			c.FxRate = MustMMDec(c.FxRate).Trim(6)
		}
		out = append(out, c)
	}
	rows.Close()
	if withKeys {
		for i := range out {
			keys, err := listMMKeys(db, MMKeyFilter{CustomerID: out[i].ID})
			if err != nil {
				return nil, err
			}
			out[i].Keys = keys
		}
	}
	return out, nil
}

func getMMCustomer(q interface {
	QueryRow(string, ...interface{}) *sql.Row
}, id int64) (*MMCustomer, error) {
	var c MMCustomer
	err := q.QueryRow(`SELECT id, name, currency, COALESCE(fx_rate::text,''), status, note FROM mm_customer WHERE id=$1`, id).
		Scan(&c.ID, &c.Name, &c.Currency, &c.FxRate, &c.Status, &c.Note)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("客户不存在")
	}
	if err != nil {
		return nil, err
	}
	if c.FxRate != "" {
		c.FxRate = MustMMDec(c.FxRate).Trim(6)
	}
	return &c, nil
}

// GetMMCustomer 读取单个客户。
func GetMMCustomer(cfg PGConfig, id int64) (*MMCustomer, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return getMMCustomer(db, id)
}

// UpsertMMCustomer 新增或编辑客户（停用也走这里：status=disabled）。
func UpsertMMCustomer(cfg PGConfig, in MMCustomerInput, actor string) (*MMCustomer, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.Note = strings.TrimSpace(in.Note)
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Status == "" {
		in.Status = "active"
	}
	if in.Name == "" {
		return nil, fmt.Errorf("客户名称不能为空")
	}
	if in.Currency != "" && in.Currency != "CNY" && in.Currency != "USD" {
		return nil, fmt.Errorf("结算币种只能是 CNY 或 USD，或留空（国内、海外各按原币种结算）")
	}
	if in.Status != "active" && in.Status != "disabled" {
		return nil, fmt.Errorf("客户状态不合法")
	}
	var fx *MMDec
	if s := strings.TrimSpace(in.FxRate); s != "" && in.Currency != "" {
		d, err := ParseMMDec(s)
		if err != nil || d.Sign() <= 0 {
			return nil, fmt.Errorf("汇率必须是大于 0 的数字")
		}
		fx = &d
	}
	if in.Currency == "" {
		in.FxRate = "" // 不指定结算币种就没有折算，汇率不留
	}

	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 汇率：指定了结算币种时，名下 Key 若有币种≠结算币种的消费，就必须配汇率，否则出账时无法折算。
	if in.ID > 0 && fx == nil && in.Currency != "" {
		var foreign int
		if err := tx.QueryRow(`
			SELECT COUNT(*) FROM mm_customer_key ck
			JOIN mm_bill_line l ON l.key_id = ck.key_id
			JOIN mm_bill_import i ON i.id = l.import_id
			WHERE ck.customer_id = $1 AND i.currency <> $2`, in.ID, in.Currency).Scan(&foreign); err != nil {
			return nil, err
		}
		if foreign > 0 {
			return nil, fmt.Errorf("该客户名下有币种与结算币种（%s）不同的消费，必须填写汇率（1 单位外币 = ? %s）", in.Currency, in.Currency)
		}
	}

	var fxArg interface{}
	if fx != nil {
		fxArg = fx.Fixed(6)
	}
	var id int64
	if in.ID == 0 {
		err = tx.QueryRow(`INSERT INTO mm_customer (name, currency, fx_rate, status, note) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
			in.Name, in.Currency, fxArg, in.Status, in.Note).Scan(&id)
		if err != nil {
			if mmIsUnique(err) {
				return nil, fmt.Errorf("客户名称「%s」已存在", in.Name)
			}
			return nil, fmt.Errorf("保存客户失败: %w", err)
		}
		if err := mmAudit(tx, actor, "customer.create", fmt.Sprintf("customer#%d", id), nil, in); err != nil {
			return nil, err
		}
	} else {
		old, err := getMMCustomer(tx, in.ID)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE mm_customer SET name=$2, currency=$3, fx_rate=$4, status=$5, note=$6, updated_at=now() WHERE id=$1`,
			in.ID, in.Name, in.Currency, fxArg, in.Status, in.Note); err != nil {
			if mmIsUnique(err) {
				return nil, fmt.Errorf("客户名称「%s」已存在", in.Name)
			}
			return nil, fmt.Errorf("保存客户失败: %w", err)
		}
		id = in.ID
		action := "customer.update"
		if old.Status != in.Status {
			action = "customer." + in.Status
		}
		if err := mmAudit(tx, actor, action, fmt.Sprintf("customer#%d", id), old, in); err != nil {
			return nil, err
		}
	}
	saved, err := getMMCustomer(tx, id)
	if err != nil {
		return nil, err
	}
	return saved, tx.Commit()
}

// MMKeyConflict 一个 Key 已被别的客户绑定。
type MMKeyConflict struct {
	KeyID        string `json:"keyId"`
	CustomerID   int64  `json:"customerId"`
	CustomerName string `json:"customerName"`
}

// MMBindResult 绑定结果。
type MMBindResult struct {
	Bound     []string        `json:"bound"`
	Already   []string        `json:"already"`   // 本来就绑在该客户名下
	Conflicts []MMKeyConflict `json:"conflicts"` // 已归属其他客户，被拒绝
	NotFound  []string        `json:"notFound"`  // Key 主数据里没有
	Message   string          `json:"message"`
}

var mmKeyTokenRe = regexp.MustCompile(`[\s,;，；、]+`)

// ParseMMKeyList 把粘贴进来的一段文字拆成 Key ID 列表（去掉 ID: 前缀、去重保序）。
func ParseMMKeyList(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, tok := range mmKeyTokenRe.Split(raw, -1) {
		tok = strings.TrimSpace(mmKeyPrefixRe.ReplaceAllString(strings.TrimSpace(tok), ""))
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

// BindMMKeys 把一批 Key 绑到客户名下。一个 Key 只能归属一个客户：已被别人绑定的拒绝并说明归属。
func BindMMKeys(cfg PGConfig, customerID int64, keyIDs []string, actor string) (*MMBindResult, error) {
	if len(keyIDs) == 0 {
		return nil, fmt.Errorf("没有要绑定的 Key")
	}
	db, err := mmOpen(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	cust, err := getMMCustomer(tx, customerID)
	if err != nil {
		return nil, err
	}
	if cust.Status != "active" {
		return nil, fmt.Errorf("客户「%s」已停用，不能绑定 Key", cust.Name)
	}

	res := &MMBindResult{Bound: []string{}, Already: []string{}, Conflicts: []MMKeyConflict{}, NotFound: []string{}}
	for _, raw := range keyIDs {
		kid, err := NormalizeMMKeyID(raw)
		if err != nil {
			res.NotFound = append(res.NotFound, raw)
			continue
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM mm_key WHERE key_id=$1)`, kid).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			res.NotFound = append(res.NotFound, kid)
			continue
		}
		var ownerID int64
		var ownerName string
		err = tx.QueryRow(`SELECT ck.customer_id, c.name FROM mm_customer_key ck JOIN mm_customer c ON c.id=ck.customer_id
			WHERE ck.key_id=$1 FOR UPDATE OF ck`, kid).Scan(&ownerID, &ownerName)
		switch {
		case err == nil && ownerID == customerID:
			res.Already = append(res.Already, kid)
			continue
		case err == nil:
			res.Conflicts = append(res.Conflicts, MMKeyConflict{KeyID: kid, CustomerID: ownerID, CustomerName: ownerName})
			continue
		case err != sql.ErrNoRows:
			return nil, err
		}
		// ON CONFLICT：并发下被别人抢先绑定时不能让整个事务报错中止，按冲突处理。
		ins, err := tx.Exec(`INSERT INTO mm_customer_key (customer_id, key_id) VALUES ($1,$2) ON CONFLICT (key_id) DO NOTHING`, customerID, kid)
		if err != nil {
			return nil, fmt.Errorf("绑定 Key 失败: %w", err)
		}
		if n, _ := ins.RowsAffected(); n == 0 {
			res.Conflicts = append(res.Conflicts, MMKeyConflict{KeyID: kid})
			continue
		}
		if _, err := tx.Exec(`UPDATE mm_key SET customer_id=$2, updated_at=now() WHERE key_id=$1`, kid, customerID); err != nil {
			return nil, err
		}
		if err := mmAudit(tx, actor, "key.bind", "key:"+kid, nil, map[string]interface{}{"customerId": customerID, "customer": cust.Name}); err != nil {
			return nil, err
		}
		res.Bound = append(res.Bound, kid)
	}

	var msgs []string
	for _, c := range res.Conflicts {
		if c.CustomerName != "" {
			msgs = append(msgs, fmt.Sprintf("Key %s 已归属客户「%s」，一个 Key 只能绑定一个客户，请先到该客户处解绑", c.KeyID, c.CustomerName))
		} else {
			msgs = append(msgs, fmt.Sprintf("Key %s 已被其他客户绑定", c.KeyID))
		}
	}
	if len(res.NotFound) > 0 {
		msgs = append(msgs, fmt.Sprintf("以下 Key 不在 Key 主数据里（先导入账单）: %s", strings.Join(res.NotFound, "、")))
	}
	res.Message = strings.Join(msgs, "；")
	if len(res.Bound) == 0 && res.Message != "" {
		return res, fmt.Errorf("%s", res.Message)
	}
	return res, tx.Commit()
}

// UnbindMMKeys 解绑。只解除归属关系，历史导入明细与已出账快照都不动。
func UnbindMMKeys(cfg PGConfig, customerID int64, keyIDs []string, actor string) (int, error) {
	db, err := mmOpen(cfg)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	sort.Strings(keyIDs)
	for _, raw := range keyIDs {
		kid, err := NormalizeMMKeyID(raw)
		if err != nil {
			continue
		}
		r, err := tx.Exec(`DELETE FROM mm_customer_key WHERE customer_id=$1 AND key_id=$2`, customerID, kid)
		if err != nil {
			return 0, fmt.Errorf("解绑失败: %w", err)
		}
		if c, _ := r.RowsAffected(); c == 0 {
			continue
		}
		if _, err := tx.Exec(`UPDATE mm_key SET customer_id=NULL, updated_at=now() WHERE key_id=$1`, kid); err != nil {
			return 0, err
		}
		if err := mmAudit(tx, actor, "key.unbind", "key:"+kid, map[string]interface{}{"customerId": customerID}, nil); err != nil {
			return 0, err
		}
		n++
	}
	return n, tx.Commit()
}
