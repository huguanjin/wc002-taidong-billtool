package billing

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
)

// MMDec 定点数：MiniMax 账单里的金额、折扣、用量一律用它，禁止 float 参与累加。
//
// 底层是 big.Rat（精确有理数）：账单里的乘法（结算原价×折扣）与加法都不会损失精度，
// 只有「落库 / 展示」时才按位数舍入（四舍五入，远离零）。零值即 0，可直接使用。
type MMDec struct{ r *big.Rat }

var mmZero = MMDec{}

func (d MMDec) rat() *big.Rat {
	if d.r == nil {
		return new(big.Rat)
	}
	return d.r
}

// MMDecFromInt 整数转定点数。
func MMDecFromInt(n int64) MMDec { return MMDec{r: new(big.Rat).SetInt64(n)} }

// ParseMMDec 解析十进制文本（允许科学计数法）。拒绝分数写法、NaN、Inf。
func ParseMMDec(s string) (MMDec, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	if s == "" {
		return MMDec{}, fmt.Errorf("数值为空")
	}
	if strings.ContainsAny(s, "/ ") {
		return MMDec{}, fmt.Errorf("无法解析数值「%s」", s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return MMDec{}, fmt.Errorf("无法解析数值「%s」", s)
	}
	return MMDec{r: r}, nil
}

// MustMMDec 测试与常量用，解析失败直接 panic。
func MustMMDec(s string) MMDec {
	d, err := ParseMMDec(s)
	if err != nil {
		panic(err)
	}
	return d
}

func (d MMDec) Add(o MMDec) MMDec { return MMDec{r: new(big.Rat).Add(d.rat(), o.rat())} }
func (d MMDec) Sub(o MMDec) MMDec { return MMDec{r: new(big.Rat).Sub(d.rat(), o.rat())} }
func (d MMDec) Mul(o MMDec) MMDec { return MMDec{r: new(big.Rat).Mul(d.rat(), o.rat())} }
func (d MMDec) Neg() MMDec        { return MMDec{r: new(big.Rat).Neg(d.rat())} }
func (d MMDec) Abs() MMDec        { return MMDec{r: new(big.Rat).Abs(d.rat())} }
func (d MMDec) Sign() int         { return d.rat().Sign() }
func (d MMDec) IsZero() bool      { return d.rat().Sign() == 0 }
func (d MMDec) Cmp(o MMDec) int   { return d.rat().Cmp(o.rat()) }
func (d MMDec) Equal(o MMDec) bool {
	return d.Cmp(o) == 0
}

// Quo 除法；除数为 0 时返回 false。
func (d MMDec) Quo(o MMDec) (MMDec, bool) {
	if o.IsZero() {
		return MMDec{}, false
	}
	return MMDec{r: new(big.Rat).Quo(d.rat(), o.rat())}, true
}

// scaledInt 返回 round(|d| × 10^places) 与符号（四舍五入，远离零）。
func (d MMDec) scaledInt(places int) (*big.Int, int) {
	r := d.rat()
	sign := r.Sign()
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	num := new(big.Int).Mul(new(big.Int).Abs(r.Num()), scale)
	q, rem := new(big.Int).QuoRem(num, r.Denom(), new(big.Int))
	if new(big.Int).Mul(rem, big.NewInt(2)).Cmp(r.Denom()) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	return q, sign
}

// Round 舍入到 places 位小数（四舍五入，远离零）。
func (d MMDec) Round(places int) MMDec {
	q, sign := d.scaledInt(places)
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	out := new(big.Rat).SetFrac(q, scale)
	if sign < 0 {
		out.Neg(out)
	}
	return MMDec{r: out}
}

// Fixed 按固定小数位输出（先舍入再补零），例如 Fixed(4) → "156006.8647"。
func (d MMDec) Fixed(places int) string {
	q, sign := d.scaledInt(places)
	s := q.String()
	if places > 0 {
		if len(s) <= places {
			s = strings.Repeat("0", places-len(s)+1) + s
		}
		s = s[:len(s)-places] + "." + s[len(s)-places:]
	}
	if sign < 0 && strings.Trim(s, "0.") != "" {
		s = "-" + s
	}
	return s
}

// Trim 最多保留 maxPlaces 位小数并去掉末尾多余的 0（用量、折扣展示用）。
func (d MMDec) Trim(maxPlaces int) string {
	s := d.Fixed(maxPlaces)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimSuffix(s, ".")
	}
	return s
}

func (d MMDec) String() string { return d.Trim(6) }

// Float64 仅用于写 xlsx 数值单元格这类「序列化」场景，禁止拿它做累加。
func (d MMDec) Float64() float64 {
	f, _ := d.rat().Float64()
	return f
}

// MarshalJSON 输出字符串（避免前端 JS 把金额当 float 处理），展示口径 4 位小数。
// 落库走 Value()（6 位），不经过 JSON。
func (d MMDec) MarshalJSON() ([]byte, error) { return json.Marshal(d.Trim4()) }

// Trim4 展示用：至少 4 位小数（金额口径），不去尾零。
func (d MMDec) Trim4() string { return d.Fixed(4) }

// UnmarshalJSON 同时接受字符串与数字写法。
func (d *MMDec) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		*d = MMDec{}
		return nil
	}
	s = strings.Trim(s, `"`)
	v, err := ParseMMDec(s)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// Scan 实现 sql.Scanner：NUMERIC 列按文本读入，不经过 float。
func (d *MMDec) Scan(src interface{}) error {
	switch v := src.(type) {
	case nil:
		*d = MMDec{}
		return nil
	case string:
		x, err := ParseMMDec(v)
		if err != nil {
			return err
		}
		*d = x
		return nil
	case []byte:
		x, err := ParseMMDec(string(v))
		if err != nil {
			return err
		}
		*d = x
		return nil
	case int64:
		*d = MMDecFromInt(v)
		return nil
	default:
		return fmt.Errorf("无法把 %T 读成定点数", src)
	}
}

// Value 实现 driver.Valuer：落库统一按 6 位小数的文本（DECIMAL(20,6)）。
func (d MMDec) Value() (driver.Value, error) { return d.Fixed(6), nil }

// mmSum 按「未舍入值累加」求和。
func mmSum(items ...MMDec) MMDec {
	total := MMDec{}
	for _, it := range items {
		total = total.Add(it)
	}
	return total
}
