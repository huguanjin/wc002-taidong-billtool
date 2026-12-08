package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"taidong-bill-backend/billing"
)

// MiniMax 账单模块的 HTTP 接口，统一前缀 /api/mm/。
// 与其他账单类型互不相干：只用 mm_ 表，不读写其他账单的任何数据。

const mmMaxUpload = 100 << 20

func mmUploadDir() string { return filepath.Join(dataDir, "mm_uploads") }

// mmHandler 把「检查 PG 已配置 + 方法」收口，业务函数只管业务。
func mmHandler(method string, h func(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if pgConfig == nil {
			httpError(w, http.StatusBadRequest, "未配置 PostgreSQL（BILL_PG_*），MiniMax 账单不可用")
			return
		}
		h(w, r, *pgConfig)
	}
}

// mmActor 操作人。本系统是单账号登录，操作人即登录账号。
func mmActor() string { return authUsername }

func mmFail(w http.ResponseWriter, err error) {
	var blocked *billing.MMBlockedError
	var dup *billing.MMAlreadyImportedError
	switch {
	case errors.As(err, &blocked):
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"error": err.Error(), "code": "blocked", "blocked": blocked.Blocked,
			"needConfirm": blocked.NeedConfirm, "preview": blocked.Preview,
		})
	case errors.As(err, &dup):
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"error": err.Error(), "code": "already_imported", "importId": dup.ImportID, "importedAt": dup.ImportedAt,
		})
	default:
		httpError(w, http.StatusBadRequest, err.Error())
	}
}

func mmQueryInt(r *http.Request, key string) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get(key), 10, 64)
	return n
}

// mmPeriodArgs 账期：支持 month=YYYY-MM，或 periodStart / periodEnd 显式区间（累计）。
func mmPeriodArgs(month, start, end string) (string, string, error) {
	if strings.TrimSpace(month) != "" {
		t, err := time.Parse("2006-01", strings.TrimSpace(month))
		if err != nil {
			return "", "", fmt.Errorf("月份格式应为 YYYY-MM")
		}
		s, e := billing.MMMonthRange(t.Year(), int(t.Month()))
		return s, e, nil
	}
	if start == "" || end == "" {
		return "", "", fmt.Errorf("请选择账期")
	}
	return start, end, nil
}

func registerMMRoutes(mux *http.ServeMux) {
	reg := func(path, method string, h func(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig)) {
		mux.HandleFunc(path, withCORS(requireAuth(mmHandler(method, h))))
	}
	// 账单信息提取
	reg("/api/mm/import/preview", http.MethodPost, mmImportPreview)
	reg("/api/mm/import/commit", http.MethodPost, mmImportCommit)
	reg("/api/mm/import/delete", http.MethodPost, mmImportDelete)
	reg("/api/mm/imports", http.MethodGet, mmImports)
	reg("/api/mm/keys", http.MethodGet, mmKeys)
	reg("/api/mm/models", http.MethodGet, mmModels)
	reg("/api/mm/models/classify", http.MethodPost, mmModelsClassify)
	reg("/api/mm/models/update", http.MethodPost, mmModelsUpdate)
	reg("/api/mm/series", http.MethodGet, mmSeriesList)
	reg("/api/mm/series/save", http.MethodPost, mmSeriesSave)
	reg("/api/mm/series/update", http.MethodPost, mmSeriesUpdate)
	reg("/api/mm/series/delete", http.MethodPost, mmSeriesDelete)
	// 客户管理
	reg("/api/mm/customers", http.MethodGet, mmCustomers)
	reg("/api/mm/customers/save", http.MethodPost, mmCustomerSave)
	reg("/api/mm/customer-keys/bind", http.MethodPost, mmKeysBind)
	reg("/api/mm/customer-keys/unbind", http.MethodPost, mmKeysUnbind)
	// 折扣
	reg("/api/mm/rules", http.MethodGet, mmRules)
	reg("/api/mm/rules/save", http.MethodPost, mmRuleSave)
	reg("/api/mm/rules/delete", http.MethodPost, mmRuleDelete)
	reg("/api/mm/rules/series-batch", http.MethodPost, mmRuleSeriesBatch)
	reg("/api/mm/rules/batch", http.MethodPost, mmRuleBatch)
	reg("/api/mm/rules/copy-month", http.MethodPost, mmRuleCopyMonth)
	reg("/api/mm/rules/copy-official", http.MethodPost, mmRuleCopyOfficial)
	reg("/api/mm/rules/copy-customer", http.MethodPost, mmRuleCopyCustomer)
	reg("/api/mm/coverage", http.MethodGet, mmCoverage)
	// 出账
	reg("/api/mm/bills/preview", http.MethodPost, mmBillPreview)
	reg("/api/mm/bills/issue", http.MethodPost, mmBillIssue)
	reg("/api/mm/bills", http.MethodGet, mmBills)
	reg("/api/mm/bills/detail", http.MethodGet, mmBillDetail)
	reg("/api/mm/bills/export", http.MethodPost, mmBillExport)
	reg("/api/mm/bills/void", http.MethodPost, mmBillVoid)
	reg("/api/mm/bills/diff", http.MethodGet, mmBillDiff)
	reg("/api/mm/writeback", http.MethodPost, mmWriteBack)
	// 盈亏核算（官方对账）
	reg("/api/mm/recon", http.MethodPost, mmRecon)
	reg("/api/mm/recon/export", http.MethodPost, mmReconExport)
	reg("/api/mm/recon/export-official", http.MethodPost, mmReconExportOfficial)
	reg("/api/mm/audit", http.MethodGet, mmAuditList)
}

// ---------- 账单信息提取 ----------

var mmHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

type mmSheetPreview struct {
	Account      string                 `json:"account"`
	AccountLabel string                 `json:"accountLabel"`
	Currency     string                 `json:"currency"`
	PeriodStart  string                 `json:"periodStart"`
	PeriodEnd    string                 `json:"periodEnd"`
	PeriodSource string                 `json:"periodSource"`
	NeedPeriod   bool                   `json:"needPeriod"`
	RowCount     int                    `json:"rowCount"`
	ListTotal    string                 `json:"listTotal"`
	KeyCount     int                    `json:"keyCount"`
	ModelCount   int                    `json:"modelCount"`
	Warnings     []string               `json:"warnings"`
	Check        *billing.MMImportCheck `json:"check"`
	// 账户级调账（官方补偿行）：已含在行数与结算原价合计里。
	AcctAdjustRows int    `json:"acctAdjustRows"`
	AcctAdjustNet  string `json:"acctAdjustNet"`
}

type mmFilePreview struct {
	FileName string           `json:"fileName"`
	FileHash string           `json:"fileHash"`
	Error    string           `json:"error,omitempty"`
	Sheets   []mmSheetPreview `json:"sheets"`
}

// mmImportPreview 上传并解析（不入库）：返回账户、币种、账期、行数、合计，以及是否已导入 / 与哪些批次重叠。
// 文件按内容 hash 存到 data/mm_uploads，提交导入与回写官方账单都靠它取回原件。
func mmImportPreview(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	if err := r.ParseMultipartForm(mmMaxUpload); err != nil {
		httpError(w, http.StatusBadRequest, "解析上传表单失败: "+err.Error())
		return
	}
	headers := r.MultipartForm.File["files"]
	if len(headers) == 0 {
		httpError(w, http.StatusBadRequest, "请选择官方账单 .xlsx 文件")
		return
	}
	if err := os.MkdirAll(mmUploadDir(), 0o755); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]mmFilePreview, 0, len(headers))
	for _, h := range headers {
		fp := mmFilePreview{FileName: filepath.Base(h.Filename), Sheets: []mmSheetPreview{}}
		out = append(out, fp)
		cur := &out[len(out)-1]
		if !strings.HasSuffix(strings.ToLower(h.Filename), ".xlsx") {
			cur.Error = "只支持 .xlsx 文件"
			continue
		}
		f, err := h.Open()
		if err != nil {
			cur.Error = err.Error()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, mmMaxUpload))
		f.Close()
		if err != nil {
			cur.Error = err.Error()
			continue
		}
		pf, err := billing.ParseMMBill(data, cur.FileName)
		if err != nil {
			cur.Error = err.Error()
			continue
		}
		cur.FileHash = pf.FileHash
		if err := os.WriteFile(filepath.Join(mmUploadDir(), pf.FileHash+".xlsx"), data, 0o644); err != nil {
			cur.Error = "保存上传文件失败: " + err.Error()
			continue
		}
		for _, sh := range pf.Sheets {
			sp := mmSheetPreview{
				Account: sh.Account, AccountLabel: billing.MMAccountLabel(sh.Account), Currency: sh.Currency,
				PeriodStart: sh.PeriodStart, PeriodEnd: sh.PeriodEnd, PeriodSource: sh.PeriodSource,
				NeedPeriod: sh.PeriodStart == "", RowCount: len(sh.Rows), ListTotal: sh.ListTotal.Fixed(4),
				KeyCount: sh.KeyCount, ModelCount: sh.ModelCount, Warnings: append([]string{}, sh.Warnings...),
				AcctAdjustRows: sh.AcctAdjustRows, AcctAdjustNet: sh.AcctAdjustNet.Fixed(4),
			}
			if !sp.NeedPeriod {
				if sp.Check, err = billing.MMCheckImport(cfg, pf.FileHash, sh.Account, sh.PeriodStart, sh.PeriodEnd); err != nil {
					cur.Error = err.Error()
					break
				}
			}
			cur.Sheets = append(cur.Sheets, sp)
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"files": out})
}

type mmCommitSheet struct {
	Account     string `json:"account"`
	PeriodStart string `json:"periodStart"`
	PeriodEnd   string `json:"periodEnd"`
	Overwrite   bool   `json:"overwrite"`
}

// mmImportCommit 提交导入：取回上传的原件重新解析后落库（批次 + 明细 + Key/模型主数据）。
func mmImportCommit(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		FileHash string          `json:"fileHash"`
		FileName string          `json:"fileName"`
		Sheets   []mmCommitSheet `json:"sheets"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if !mmHashRe.MatchString(in.FileHash) {
		httpError(w, http.StatusBadRequest, "文件标识不合法")
		return
	}
	data, err := os.ReadFile(filepath.Join(mmUploadDir(), in.FileHash+".xlsx"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "找不到上传的文件，请重新选择文件")
		return
	}
	pf, err := billing.ParseMMBill(data, filepath.Base(in.FileName))
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Sheets) == 0 {
		httpError(w, http.StatusBadRequest, "没有选择要导入的账户")
		return
	}
	results := []*billing.MMImportResult{}
	for _, s := range in.Sheets {
		res, err := billing.MMImportSheet(cfg, pf, billing.MMImportOptions{
			Account: s.Account, PeriodStart: s.PeriodStart, PeriodEnd: s.PeriodEnd, Overwrite: s.Overwrite, Actor: mmActor(),
		})
		if err != nil {
			mmFail(w, fmt.Errorf("%s账户：%w", billing.MMAccountLabel(s.Account), err))
			return
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"results": results})
}

func mmImportDelete(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		ID int64 `json:"id"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if err := billing.DeleteMMImport(cfg, in.ID, mmActor()); err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deleted": in.ID})
}

func mmImports(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	list, err := billing.ListMMImports(cfg)
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"imports": list})
}

func mmKeys(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	q := r.URL.Query()
	keys, err := billing.ListMMKeys(cfg, billing.MMKeyFilter{
		Query: q.Get("q"), CustomerID: mmQueryInt(r, "customerId"), Unbound: q.Get("unbound") == "1", Limit: int(mmQueryInt(r, "limit")),
	})
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"keys": keys})
}

func mmModels(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	models, err := billing.ListMMModels(cfg, r.URL.Query().Get("unclassified") == "1")
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	series, err := billing.ListMMSeries(cfg)
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	unclassified := 0
	for _, m := range models {
		if !m.Classified {
			unclassified++
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"models": models, "series": series, "unclassified": unclassified})
}

func mmModelsClassify(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		Models     []string `json:"models"`
		SeriesCode string   `json:"seriesCode"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	n, err := billing.ClassifyMMModels(cfg, in.Models, in.SeriesCode, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"changed": n})
}

func mmModelsUpdate(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		ModelName string `json:"modelName"`
		UnitType  string `json:"unitType"`
		Status    string `json:"status"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if err := billing.UpdateMMModel(cfg, in.ModelName, in.UnitType, in.Status, mmActor()); err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func mmSeriesList(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	series, err := billing.ListMMSeries(cfg)
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"series": series})
}

// mmSeriesSave 新增系列。名称已存在时报错。
func mmSeriesSave(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		Code string `json:"code"`
		Name string `json:"name"`
		Sort int    `json:"sort"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	name := in.Name
	if strings.TrimSpace(name) == "" {
		name = in.Code
	}
	if err := billing.CreateMMSeries(cfg, name, in.Sort, mmActor()); err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// mmSeriesUpdate 修改系列名称 / 排序。改名会连同该系列下的模型、按该系列设置的折扣规则一起改。
func mmSeriesUpdate(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		Code string `json:"code"` // 当前名称
		Name string `json:"name"` // 新名称
		Sort int    `json:"sort"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if err := billing.UpdateMMSeries(cfg, in.Code, in.Name, in.Sort, mmActor()); err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// mmSeriesDelete 删除系列。还有模型或折扣规则时返回 409 与数量，页面确认后带 force 重试。
func mmSeriesDelete(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		Code  string `json:"code"`
		Force bool   `json:"force"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if err := billing.DeleteMMSeries(cfg, in.Code, in.Force, mmActor()); err != nil {
		var inUse *billing.MMSeriesInUseError
		if errors.As(err, &inUse) {
			writeJSON(w, http.StatusConflict, map[string]interface{}{
				"error": err.Error(), "code": "in_use", "models": inUse.Models, "rules": inUse.Rules,
			})
			return
		}
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deleted": in.Code})
}

// ---------- 客户管理 ----------

func mmCustomers(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	list, err := billing.ListMMCustomers(cfg, r.URL.Query().Get("withKeys") == "1")
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"customers": list})
}

func mmCustomerSave(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in billing.MMCustomerInput
	if !decodeJSONBody(w, r, &in) {
		return
	}
	c, err := billing.UpsertMMCustomer(cfg, in, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"customer": c})
}

func mmKeysBind(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		CustomerID int64    `json:"customerId"`
		Keys       []string `json:"keys"`
		Text       string   `json:"text"` // 粘贴的 Key ID 列表
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	keys := in.Keys
	if strings.TrimSpace(in.Text) != "" {
		keys = append(keys, billing.ParseMMKeyList(in.Text)...)
	}
	res, err := billing.BindMMKeys(cfg, in.CustomerID, keys, mmActor())
	if err != nil {
		// 带上结果，页面才能显示「Key 已归属哪个客户」。
		writeJSON(w, http.StatusConflict, map[string]interface{}{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"result": res})
}

func mmKeysUnbind(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		CustomerID int64    `json:"customerId"`
		Keys       []string `json:"keys"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	n, err := billing.UnbindMMKeys(cfg, in.CustomerID, in.Keys, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"unbound": n})
}

// ---------- 折扣 ----------

func mmRules(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	q := r.URL.Query()
	list, err := billing.ListMMRules(cfg, billing.MMRuleFilter{
		OwnerType: q.Get("ownerType"), CustomerID: mmQueryInt(r, "customerId"), Scope: q.Get("scope"),
		Target: q.Get("target"), Query: q.Get("q"), AsOf: q.Get("asOf"),
	})
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"rules": list})
}

func mmRuleSave(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in billing.MMRuleInput
	if !decodeJSONBody(w, r, &in) {
		return
	}
	saved, err := billing.SaveMMRule(cfg, in, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"rule": saved})
}

func mmRuleDelete(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		ID      int64 `json:"id"`
		Cascade bool  `json:"cascade"` // 删最后一条总折扣时，连同它名下的子规则一起删
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	n, err := billing.DeleteMMRule(cfg, in.ID, in.Cascade, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deleted": in.ID, "count": n})
}

func mmRuleSeriesBatch(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		OwnerType  string `json:"ownerType"`
		CustomerID int64  `json:"customerId"`
		SeriesCode string `json:"seriesCode"`
		Kind       string `json:"kind"`
		Discount   string `json:"discount"`
		StartDate  string `json:"startDate"`
		EndDate    string `json:"endDate"`
		Note       string `json:"note"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	rules, err := billing.SaveMMSeriesRules(cfg, in.OwnerType, in.CustomerID, in.SeriesCode, in.Kind, in.Discount, in.StartDate, in.EndDate, in.Note, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"created": len(rules)})
}

// mmRuleBatch 批量建规则：给一批模型或系列各建一条规则（新增规则多选、覆盖率页「未配置清单」补配都用它），全部成功或全部失败。
func mmRuleBatch(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		OwnerType  string   `json:"ownerType"`
		CustomerID int64    `json:"customerId"`
		Scope      string   `json:"scope"` // model（默认）或 series
		Kind       string   `json:"kind"`  // base 总折扣（默认）/ override 子规则
		Models     []string `json:"models"`
		Targets    []string `json:"targets"`
		Discount   string   `json:"discount"`
		StartDate  string   `json:"startDate"`
		EndDate    string   `json:"endDate"`
		Note       string   `json:"note"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	scope := in.Scope
	if scope == "" {
		scope = billing.MMScopeModel
	}
	if scope != billing.MMScopeModel && scope != billing.MMScopeSeries {
		httpError(w, http.StatusBadRequest, "批量创建只支持按模型或按系列")
		return
	}
	targets := append(append([]string{}, in.Models...), in.Targets...)
	inputs := make([]billing.MMRuleInput, 0, len(targets))
	for _, m := range targets {
		inputs = append(inputs, billing.MMRuleInput{OwnerType: in.OwnerType, CustomerID: in.CustomerID, Scope: scope, Kind: in.Kind,
			Target: m, Discount: in.Discount, StartDate: in.StartDate, EndDate: in.EndDate, Note: in.Note})
	}
	rules, err := billing.SaveMMRulesBatch(cfg, inputs, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"created": len(rules)})
}

func mmCopyResponse(w http.ResponseWriter, res *billing.MMCopyResult, err error) {
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"created": res.Count, "skipped": res.Skipped})
}

func mmRuleCopyMonth(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		OwnerType  string `json:"ownerType"`
		CustomerID int64  `json:"customerId"`
		Month      string `json:"month"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	res, err := billing.CopyMMRulesToNextMonth(cfg, in.OwnerType, in.CustomerID, in.Month, mmActor())
	mmCopyResponse(w, res, err)
}

func mmRuleCopyOfficial(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		CustomerID int64  `json:"customerId"`
		Month      string `json:"month"`
		Ratio      string `json:"ratio"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	res, err := billing.CopyMMOfficialToCustomer(cfg, in.CustomerID, in.Month, in.Ratio, mmActor())
	mmCopyResponse(w, res, err)
}

func mmRuleCopyCustomer(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		FromCustomerID int64  `json:"fromCustomerId"`
		ToCustomerID   int64  `json:"toCustomerId"`
		Month          string `json:"month"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	res, err := billing.CopyMMCustomerRules(cfg, in.FromCustomerID, in.ToCustomerID, in.Month, mmActor())
	mmCopyResponse(w, res, err)
}

func mmCoverage(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	q := r.URL.Query()
	start, end, err := mmPeriodArgs(q.Get("month"), q.Get("periodStart"), q.Get("periodEnd"))
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	owner := q.Get("ownerType")
	if owner == "" {
		owner = billing.MMOwnerOfficial
	}
	cov, err := billing.ComputeMMCoverage(cfg, owner, mmQueryInt(r, "customerId"), start, end)
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"coverage": cov})
}

// ---------- 出账 ----------

type mmBillReq struct {
	CustomerID  int64    `json:"customerId"`
	Month       string   `json:"month"`
	PeriodStart string   `json:"periodStart"`
	PeriodEnd   string   `json:"periodEnd"`
	IncludeZero bool     `json:"includeZero"`
	Confirm     []string `json:"confirm"`
	LineLimit   int      `json:"lineLimit"`
}

type mmManualDiff struct {
	Compared int                  `json:"compared"`
	Diffs    int                  `json:"diffs"`
	Items    []billing.MMLineView `json:"items"`
	Note     string               `json:"note"`
}

// mmCompareManual 与「人工补全版」里已填的客户折扣逐行比对：客户结算金额差异应为 0。
func mmCompareManual(lines []billing.MMBillLine) mmManualDiff {
	d := mmManualDiff{Items: []billing.MMLineView{}}
	for i, l := range lines {
		if l.ManualCust == nil {
			continue
		}
		d.Compared++
		manual := l.List.Mul(*l.ManualCust)
		if manual.Round(6).Equal(l.R.Round(6)) {
			continue
		}
		d.Diffs++
		if len(d.Items) < 200 {
			v := l.View(i + 1)
			v.ManualCust = l.ManualCust.Trim(4)
			d.Items = append(d.Items, v)
		}
	}
	if d.Compared == 0 {
		d.Note = "导入的账单里没有人工填写的客户折扣，无法比对"
	}
	return d
}

func mmBillPreview(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in mmBillReq
	if !decodeJSONBody(w, r, &in) {
		return
	}
	start, end, err := mmPeriodArgs(in.Month, in.PeriodStart, in.PeriodEnd)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	pv, err := billing.PreviewMMBill(cfg, in.CustomerID, start, end, in.IncludeZero)
	if err != nil {
		mmFail(w, err)
		return
	}
	limit := in.LineLimit
	if limit <= 0 {
		limit = 300
	}
	views := make([]billing.MMLineView, 0, limit)
	for i, l := range pv.Lines {
		if len(views) >= limit {
			break
		}
		views = append(views, l.View(i+1))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"preview": pv, "lines": views, "linesTotal": len(pv.Lines), "manualCompare": mmCompareManual(pv.Lines),
		"periodLabel": billing.MMPeriodLabel(start, end),
	})
}

func mmBillIssue(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in mmBillReq
	if !decodeJSONBody(w, r, &in) {
		return
	}
	start, end, err := mmPeriodArgs(in.Month, in.PeriodStart, in.PeriodEnd)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := billing.IssueMMBill(cfg, in.CustomerID, start, end, in.IncludeZero, in.Confirm, mmActor())
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"batchId": res.BatchID, "version": res.Version, "voidedBatches": res.Voided, "periodLabel": res.PeriodLabel, "preview": res.Preview,
	})
}

func mmBills(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	list, err := billing.ListMMBatches(cfg, mmQueryInt(r, "customerId"))
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"batches": list})
}

func mmBillDetail(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	b, err := billing.LoadMMBatch(cfg, mmQueryInt(r, "batchId"))
	if err != nil {
		mmFail(w, err)
		return
	}
	limit := int(mmQueryInt(r, "lineLimit"))
	if limit <= 0 {
		limit = 300
	}
	views := make([]billing.MMLineView, 0, limit)
	for i, l := range b.Lines {
		if len(views) >= limit {
			break
		}
		views = append(views, l.View(i+1))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"info": b.Info, "accounts": b.Accounts, "lines": views, "linesTotal": len(b.Lines),
		"summaryText": billing.MMBillSummaryText(b), "exportName": billing.MMCustomerExportName(b.Info),
	})
}

// mmRegisterDownload 把生成的文件登记成下载任务（复用 /api/download/ 的 6 小时保留与清理）。
func mmRegisterDownload(srcData []byte, name string) (string, string, error) {
	jobID := newJobID()
	dir := filepath.Join(jobDir, jobID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, name)
	if srcData != nil {
		if err := os.WriteFile(path, srcData, 0o644); err != nil {
			return "", "", err
		}
	}
	jobsMu.Lock()
	jobs[jobID] = jobRecord{mmPath: path, createdAt: time.Now()}
	jobsMu.Unlock()
	return jobID, path, nil
}

func mmBillExport(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		BatchID int64 `json:"batchId"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	b, err := billing.LoadMMBatch(cfg, in.BatchID)
	if err != nil {
		mmFail(w, err)
		return
	}
	if b.Info.Status != "issued" {
		httpError(w, http.StatusBadRequest, "只有有效（已出账未作废）的账单才能导出客户版；作废版本请到差异对比里查看")
		return
	}
	data, err := billing.MMBuildCustomerWorkbook(b)
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	name := billing.MMCustomerExportName(b.Info)
	jobID, _, err := mmRegisterDownload(data, name)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"fileName": name, "downloadUrl": "/api/download/" + jobID + "/mm", "summaryText": billing.MMBillSummaryText(b),
	})
}

func mmBillVoid(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		BatchID int64  `json:"batchId"`
		Reason  string `json:"reason"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if err := billing.VoidMMBatch(cfg, in.BatchID, strings.TrimSpace(in.Reason), mmActor()); err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"voided": in.BatchID})
}

func mmBillDiff(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	d, err := billing.DiffMMBatches(cfg, mmQueryInt(r, "a"), mmQueryInt(r, "b"))
	if err != nil {
		mmFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"diff": d})
}

// mmWriteBack 把官方折扣 / 官方折扣金额 / 客户折扣 / 客户结算金额四列回写到原表，另存为「原名（价格维护版）.xlsx」，原文件不覆盖。
func mmWriteBack(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	var in struct {
		FileHash string `json:"fileHash"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if !mmHashRe.MatchString(in.FileHash) {
		httpError(w, http.StatusBadRequest, "文件标识不合法")
		return
	}
	orig := filepath.Join(mmUploadDir(), in.FileHash+".xlsx")
	if _, err := os.Stat(orig); err != nil {
		httpError(w, http.StatusBadRequest, "原始账单文件已不在服务器上，请重新上传该文件后再回写")
		return
	}
	imports, err := billing.ListMMImports(cfg)
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	origName := ""
	for _, im := range imports {
		if im.FileHash == in.FileHash {
			origName = im.FileName
			break
		}
	}
	if origName == "" {
		httpError(w, http.StatusBadRequest, "这份账单还没有导入，请先导入")
		return
	}
	vals, err := billing.MMComputeWriteBack(cfg, in.FileHash)
	if err != nil {
		mmFail(w, err)
		return
	}
	name := billing.MMWriteBackName(filepath.Base(origName))
	jobID, out, err := mmRegisterDownload(nil, name)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := billing.MMWriteBackOfficial(orig, out, vals); err != nil {
		httpError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"fileName": name, "downloadUrl": "/api/download/" + jobID + "/mm"})
}

type mmReconReq struct {
	Month       string `json:"month"`
	PeriodStart string `json:"periodStart"`
	PeriodEnd   string `json:"periodEnd"`
	// Account 只对「导出补偿明细」生效：cn 只导国内、os 只导海外，空为全部。
	Account string `json:"account"`
}

// mmReconCompute 解析请求并核算。失败时已经写过响应，返回 nil。
func mmReconCompute(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) (*billing.MMRecon, mmReconReq) {
	var in mmReconReq
	if !decodeJSONBody(w, r, &in) {
		return nil, in
	}
	start, end, err := mmPeriodArgs(in.Month, in.PeriodStart, in.PeriodEnd)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return nil, in
	}
	rec, err := billing.ComputeMMRecon(cfg, start, end)
	if err != nil {
		mmFail(w, err)
		return nil, in
	}
	return rec, in
}

// mmRecon 官方补偿与盈亏核算：整个账期按官方折扣应付多少、账单实际收了多少、官方还应补偿多少（只依赖官方账单与官方折扣），
// 附带客户结算与毛利。仅内部。
func mmRecon(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	rec, _ := mmReconCompute(w, r, cfg)
	if rec == nil {
		return
	}
	// 补偿说明给两份：默认每个账户最多列 15 项明细，另一份列全，页面上勾选切换。
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"recon": rec, "summaryText": billing.MMReconText(rec, false), "summaryTextFull": billing.MMReconText(rec, true),
	})
}

func mmReconExport(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	rec, _ := mmReconCompute(w, r, cfg)
	if rec == nil {
		return
	}
	data, err := billing.MMBuildReconWorkbook(rec)
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	name := billing.MMReconExportName(rec)
	jobID, _, err := mmRegisterDownload(data, name)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"fileName": name, "downloadUrl": "/api/download/" + jobID + "/mm"})
}

// mmReconExportOfficial 导出发给官方的补偿明细表：只有官方口径，不含客户、客户折扣与毛利。
// 请求里的 account 选导出范围：空 = 国内 + 海外，cn = 只导国内，os = 只导海外。
func mmReconExportOfficial(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	rec, in := mmReconCompute(w, r, cfg)
	if rec == nil {
		return
	}
	account := strings.TrimSpace(in.Account)
	rec, err := billing.MMReconOnlyAccount(rec, account)
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	data, err := billing.MMBuildCompensationWorkbook(rec)
	if err != nil {
		httpError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	name := billing.MMCompensationExportName(rec, account)
	jobID, _, err := mmRegisterDownload(data, name)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"fileName": name, "downloadUrl": "/api/download/" + jobID + "/mm"})
}

func mmAuditList(w http.ResponseWriter, r *http.Request, cfg billing.PGConfig) {
	q := r.URL.Query()
	list, err := billing.ListMMAudit(cfg, q.Get("action"), q.Get("target"), int(mmQueryInt(r, "limit")))
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"entries": list})
}
