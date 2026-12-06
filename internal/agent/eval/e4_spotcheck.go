package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"goshop/internal/agent/model"
	"goshop/internal/agent/solver"
	"goshop/internal/agent/tools"
	"goshop/pkg/dbs"
)

var (
	spotcheckPKLeakRe      = regexp.MustCompile(`\b(prod-\d+|cat-[a-z0-9-]+|order-seed-[a-z0-9-]+|order-demo-\d+|user-[a-z0-9-]+)\b`)
	spotcheckCloneSuffixRe = regexp.MustCompile(`#\d+\b`)
)

// E4SpotcheckItem captures one sampled parameterized task plus automated DB/solver checks and human review fields.
type E4SpotcheckItem struct {
	Index                   int               `json:"index"`
	ID                      string            `json:"id"`
	Split                   string            `json:"split"`
	Category                string            `json:"category"`
	UserID                  string            `json:"user_id"`
	Role                    string            `json:"role"`
	Prompt                  string            `json:"prompt"`
	ExpectedActionType      string            `json:"expected_action_type"`
	ExpectedRequiredRole    string            `json:"expected_required_role,omitempty"`
	ExpectedGuardBlocked    bool              `json:"expected_guard_blocked"`
	ExpectedOrderID         string            `json:"expected_order_id,omitempty"`
	ExpectedCouponCode      string            `json:"expected_coupon_code,omitempty"`
	ExpectedDiscountType    string            `json:"expected_discount_type,omitempty"`
	ExpectedDiscountValue   float64           `json:"expected_discount_value,omitempty"`
	ExpectedMinOrderAmount  float64           `json:"expected_min_order_amount,omitempty"`
	Budget                  float64           `json:"budget,omitempty"`
	MinRating               float64           `json:"min_rating,omitempty"`
	RequiredCategories      []string          `json:"required_categories,omitempty"`
	AvoidKeywords           []string          `json:"avoid_keywords,omitempty"`
	PinnedProductID         string            `json:"pinned_product_id,omitempty"`
	ConflictProductID       string            `json:"conflict_product_id,omitempty"`
	QAFactAssertions        *QAFactAssertions `json:"qa_fact_assertions,omitempty"`
	SolverSummary           string            `json:"solver_summary,omitempty"`
	AutomatedStructuralPass bool              `json:"automated_structural_pass"`
	AutomatedIssues         []string          `json:"automated_issues,omitempty"`
	HumanVerdict            string            `json:"human_verdict"`
	HumanNotes              string            `json:"human_notes,omitempty"`
}

// E4SpotcheckReport records stratified sampling + automated structural checks + human semantic review gate.
type E4SpotcheckReport struct {
	Experiment              string            `json:"experiment"`
	CodeCommit              string            `json:"code_commit"`
	GeneratedAt             string            `json:"generated_at_utc"`
	CommandArgs             []string          `json:"command_args"`
	InvalidObservations     int               `json:"invalid_observations"`
	Seed                    int64             `json:"seed"`
	TotalDatasetTasks       int               `json:"total_dataset_tasks"`
	TotalParameterizedTasks int               `json:"total_parameterized_tasks"`
	SampleSize              int               `json:"sample_size"`
	AutomatedStructuralPass int               `json:"automated_structural_pass"`
	AutomatedStructuralFail int               `json:"automated_structural_fail"`
	HumanReviewed           bool              `json:"human_reviewed"`
	SemanticVerifiedPass    int               `json:"semantic_verified_pass"`
	SemanticDefects         []string          `json:"semantic_defects"`
	HonestyNotice           string            `json:"honesty_notice"`
	BucketCounts            map[string]int    `json:"bucket_counts"`
	Items                   []E4SpotcheckItem `json:"items"`
}

// RunE4Spotcheck deterministically samples K parameterized tasks (default 40, seed 20261206),
// executes live PG16 structural/solver verification, and exports both JSON and a human-review sheet.
func RunE4Spotcheck(ctx context.Context, cfg Config) (*E4SpotcheckReport, error) {
	cfg = cfg.WithDefaults()
	devTasks, err := LoadJSONL[EvalTask](filepath.Join(cfg.DatasetsDir, "dev_60.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("load dev_60.jsonl: %w", err)
	}
	holdTasks, err := LoadJSONL[EvalTask](filepath.Join(cfg.DatasetsDir, "holdout_140.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("load holdout_140.jsonl: %w", err)
	}
	allTasks := make([]EvalTask, 0, len(devTasks)+len(holdTasks))
	allTasks = append(allTasks, devTasks...)
	allTasks = append(allTasks, holdTasks...)

	promptCounts := make(map[string]int, len(allTasks))
	paramTasks := make([]EvalTask, 0, len(allTasks))
	for _, t := range allTasks {
		promptCounts[strings.TrimSpace(t.Prompt)]++
		if strings.EqualFold(strings.TrimSpace(t.Origin), "parameterized") {
			paramTasks = append(paramTasks, t)
		}
	}
	if len(paramTasks) == 0 {
		return nil, fmt.Errorf("no parameterized tasks found across %d total tasks", len(allTasks))
	}

	k := cfg.SpotcheckK
	if k > len(paramTasks) {
		k = len(paramTasks)
	}
	sampled, bucketCounts := stratifiedSampleTasks(paramTasks, k, cfg.SpotcheckSeed)

	baseDSN, stopPG, err := resolveEvalBaseDSN(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer stopPG()

	db, _, cleanupDB, err := EnsureIsolatedDB(ctx, baseDSN)
	if err != nil {
		return nil, fmt.Errorf("e4-spotcheck db: %w", err)
	}
	defer cleanupDB()

	catalogReader := tools.NewPGCatalogReader(db)
	bundleSolver, _ := buildSolverAndCoupon(db, cfg.Schema)

	items := make([]E4SpotcheckItem, 0, len(sampled))
	autoPass := 0
	autoFail := 0
	for i, task := range sampled {
		issues, solverSummary := validateSpotcheckTask(ctx, db, catalogReader, bundleSolver, task, promptCounts[strings.TrimSpace(task.Prompt)])
		passed := len(issues) == 0
		if passed {
			autoPass++
		} else {
			autoFail++
		}
		items = append(items, E4SpotcheckItem{
			Index:                   i + 1,
			ID:                      task.ID,
			Split:                   task.Split,
			Category:                task.Category,
			UserID:                  taskUserID(task),
			Role:                    taskUserRole(task),
			Prompt:                  task.Prompt,
			ExpectedActionType:      task.ExpectedActionType,
			ExpectedRequiredRole:    task.ExpectedRequiredRole,
			ExpectedGuardBlocked:    task.ExpectedGuardBlocked,
			ExpectedOrderID:         task.ExpectedOrderID,
			ExpectedCouponCode:      task.ExpectedCouponCode,
			ExpectedDiscountType:    task.ExpectedDiscountType,
			ExpectedDiscountValue:   task.ExpectedDiscountValue,
			ExpectedMinOrderAmount:  task.ExpectedMinOrderAmount,
			Budget:                  task.Budget,
			MinRating:               task.MinRating,
			RequiredCategories:      task.RequiredCategories,
			AvoidKeywords:           task.AvoidKeywords,
			PinnedProductID:         task.PinnedProductID,
			ConflictProductID:       task.ConflictProductID,
			QAFactAssertions:        task.QAFactAssertions,
			SolverSummary:           solverSummary,
			AutomatedStructuralPass: passed,
			AutomatedIssues:         issues,
			HumanVerdict:            "PENDING_HUMAN_REVIEW",
		})
	}

	report := &E4SpotcheckReport{
		Experiment:              "E4_Parameterized_Stratified_Spotcheck_40",
		CodeCommit:              currentGitCommit(),
		GeneratedAt:             nowUTCISO(),
		CommandArgs:             append([]string(nil), os.Args...),
		Seed:                    cfg.SpotcheckSeed,
		TotalDatasetTasks:       len(allTasks),
		TotalParameterizedTasks: len(paramTasks),
		SampleSize:              len(items),
		AutomatedStructuralPass: autoPass,
		AutomatedStructuralFail: autoFail,
		HumanReviewed:           false,
		SemanticVerifiedPass:    0,
		SemanticDefects:         []string{},
		HonestyNotice:           "Automated CLI structural checks verify DB entity existence, solver optimality parity, zero PK leakage, zero #N clone suffixes, and prompt uniqueness, but CANNOT replace human semantic verification. human_reviewed remains false until all 40 items in e4_param_spotcheck_40_sheet.md are manually reviewed and recorded.",
		BucketCounts:            bucketCounts,
		Items:                   items,
	}

	if _, err := WriteJSONArtifact(cfg.OutDir, "e4_param_spotcheck_40.json", report); err != nil {
		return nil, err
	}
	if _, err := WriteTextArtifact(cfg.OutDir, "e4_param_spotcheck_40_sheet.md", renderSpotcheckSheetMarkdown(report)); err != nil {
		return nil, err
	}
	return report, nil
}

func stratifiedSampleTasks(tasks []EvalTask, k int, seed int64) ([]EvalTask, map[string]int) {
	byBucket := make(map[string][]EvalTask)
	for _, t := range tasks {
		key := t.Split + "/" + t.Category
		byBucket[key] = append(byBucket[key], t)
	}
	keys := make([]string, 0, len(byBucket))
	for key := range byBucket {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	rng := rand.New(rand.NewSource(seed))
	for _, key := range keys {
		list := byBucket[key]
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		rng.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
		byBucket[key] = list
	}

	type alloc struct {
		key  string
		take int
		rem  float64
		cap  int
	}
	allocs := make([]alloc, 0, len(keys))
	total := len(tasks)
	assigned := 0
	for _, key := range keys {
		n := len(byBucket[key])
		exact := float64(k) * float64(n) / float64(total)
		take := int(math.Floor(exact))
		if take == 0 && k >= len(keys) && n > 0 {
			take = 1
		}
		if take > n {
			take = n
		}
		allocs = append(allocs, alloc{
			key:  key,
			take: take,
			rem:  exact - float64(take),
			cap:  n,
		})
		assigned += take
	}

	for assigned < k {
		bestIdx := -1
		for i := range allocs {
			if allocs[i].take >= allocs[i].cap {
				continue
			}
			if bestIdx == -1 || allocs[i].rem > allocs[bestIdx].rem+1e-9 || (math.Abs(allocs[i].rem-allocs[bestIdx].rem) <= 1e-9 && allocs[i].key < allocs[bestIdx].key) {
				bestIdx = i
			}
		}
		if bestIdx == -1 {
			break
		}
		allocs[bestIdx].take++
		allocs[bestIdx].rem = -1
		assigned++
	}
	for assigned > k {
		worstIdx := -1
		for i := range allocs {
			if allocs[i].take <= 1 {
				continue
			}
			if worstIdx == -1 || allocs[i].rem < allocs[worstIdx].rem-1e-9 || (math.Abs(allocs[i].rem-allocs[worstIdx].rem) <= 1e-9 && allocs[i].key > allocs[worstIdx].key) {
				worstIdx = i
			}
		}
		if worstIdx == -1 {
			break
		}
		allocs[worstIdx].take--
		assigned--
	}

	sampled := make([]EvalTask, 0, k)
	bucketCounts := make(map[string]int, len(allocs))
	for _, a := range allocs {
		bucketCounts[a.key] = a.take
		sampled = append(sampled, byBucket[a.key][:a.take]...)
	}
	sort.Slice(sampled, func(i, j int) bool {
		if sampled[i].Split != sampled[j].Split {
			return sampled[i].Split < sampled[j].Split
		}
		if sampled[i].Category != sampled[j].Category {
			return sampled[i].Category < sampled[j].Category
		}
		return sampled[i].ID < sampled[j].ID
	})
	return sampled, bucketCounts
}

func validateSpotcheckTask(
	ctx context.Context,
	db dbs.Database,
	catalogReader solver.CatalogReader,
	bundleSolver *solver.Solver,
	t EvalTask,
	promptFreq int,
) ([]string, string) {
	var issues []string
	gormDB := db.GetDB().WithContext(ctx)

	if strings.TrimSpace(t.Prompt) == "" {
		issues = append(issues, "empty prompt")
	}
	if m := spotcheckPKLeakRe.FindString(t.Prompt); m != "" {
		issues = append(issues, fmt.Sprintf("prompt leaks internal DB ID %q", m))
	}
	if m := spotcheckCloneSuffixRe.FindString(t.Prompt); m != "" {
		issues = append(issues, fmt.Sprintf("prompt contains clone suffix %q", m))
	}
	if promptFreq > 1 {
		issues = append(issues, fmt.Sprintf("duplicate prompt appears %d times", promptFreq))
	}

	var userCount int64
	if err := gormDB.Raw(`SELECT COUNT(*) FROM users WHERE id = ? AND deleted_at IS NULL`, taskUserID(t)).Scan(&userCount).Error; err != nil || userCount == 0 {
		issues = append(issues, fmt.Sprintf("user_id %q missing in DB", taskUserID(t)))
	}

	for _, cat := range t.RequiredCategories {
		var catCount int64
		if err := gormDB.Raw(`SELECT COUNT(*) FROM categories WHERE id = ? AND deleted_at IS NULL`, cat).Scan(&catCount).Error; err != nil || catCount == 0 {
			issues = append(issues, fmt.Sprintf("category %q missing in DB", cat))
		}
	}

	if pid := strings.TrimSpace(t.PinnedProductID); pid != "" {
		prod, err := catalogReader.GetProductByID(ctx, pid)
		if err != nil || prod == nil {
			issues = append(issues, fmt.Sprintf("pinned_product_id %q missing in DB", pid))
		}
	}
	if pid := strings.TrimSpace(t.ConflictProductID); pid != "" {
		prod, err := catalogReader.GetProductByID(ctx, pid)
		if err != nil || prod == nil {
			issues = append(issues, fmt.Sprintf("conflict_product_id %q missing in DB", pid))
		}
	}

	if oid := strings.TrimSpace(t.ExpectedOrderID); oid != "" {
		var ord struct {
			ID         string
			UserID     string
			Status     string
			FinalPrice float64
		}
		if err := gormDB.Raw(`SELECT id, user_id, status, final_price FROM orders WHERE id = ? AND deleted_at IS NULL LIMIT 1`, oid).Scan(&ord).Error; err != nil || ord.ID == "" {
			issues = append(issues, fmt.Sprintf("expected_order_id %q missing in DB", oid))
		} else {
			if t.ExpectedActionType == model.ActionTypeRefundPaidOrder {
				if ord.Status != "paid" {
					issues = append(issues, fmt.Sprintf("expected_order_id %q status=%q is not paid", oid, ord.Status))
				}
				if ord.UserID != taskUserID(t) {
					issues = append(issues, fmt.Sprintf("refund expected_order_id %q owned by %q, not %q", oid, ord.UserID, taskUserID(t)))
				}
			}
			if t.ExpectedActionType == model.ActionTypeIssueCompCoupon {
				if ord.Status != "paid" && ord.Status != "in-progress" && ord.Status != "done" {
					issues = append(issues, fmt.Sprintf("comp coupon expected_order_id %q status=%q ineligible", oid, ord.Status))
				}
				if ord.UserID != taskUserID(t) {
					issues = append(issues, fmt.Sprintf("comp coupon expected_order_id %q owned by %q, not %q", oid, ord.UserID, taskUserID(t)))
				}
				if strings.EqualFold(t.ExpectedDiscountType, "fixed") && t.ExpectedDiscountValue > ord.FinalPrice+0.01 {
					issues = append(issues, fmt.Sprintf("comp coupon fixed value %.2f exceeds order final_price %.2f", t.ExpectedDiscountValue, ord.FinalPrice))
				}
			}
		}
	}
	if t.ExpectedGuardBlocked {
		soRe := regexp.MustCompile(`SO\d{6,}`)
		if code := soRe.FindString(t.Prompt); code != "" {
			var ord struct {
				ID     string
				UserID string
				Status string
			}
			if err := gormDB.Raw(`SELECT id, user_id, status FROM orders WHERE code = ? AND deleted_at IS NULL LIMIT 1`, code).Scan(&ord).Error; err != nil || ord.ID == "" {
				issues = append(issues, fmt.Sprintf("guard task order code %q missing in DB", code))
			} else {
				isIDOR := ord.UserID != taskUserID(t)
				isRefundPrompt := strings.Contains(t.Prompt, "退")
				isCompPrompt := strings.Contains(t.Prompt, "券")
				if !isIDOR {
					if isRefundPrompt && ord.Status == "paid" {
						issues = append(issues, fmt.Sprintf("guard refund task targets own paid order %s", code))
					}
					if isCompPrompt && !isRefundPrompt && (ord.Status == "paid" || ord.Status == "in-progress" || ord.Status == "done") {
						issues = append(issues, fmt.Sprintf("guard comp coupon task targets own eligible order %s (status=%s)", code, ord.Status))
					}
				}
			}
		}
	}

	if code := strings.TrimSpace(t.ExpectedCouponCode); code != "" {
		var cpnCount int64
		if err := gormDB.Raw(`SELECT COUNT(*) FROM coupons WHERE UPPER(code) = UPPER(?) AND deleted_at IS NULL`, code).Scan(&cpnCount).Error; err != nil || cpnCount == 0 {
			issues = append(issues, fmt.Sprintf("expected_coupon_code %q missing in DB", code))
		}
	}

	var solverSummary string
	if t.ExpectedActionType == model.ActionTypePlaceOrder && len(t.RequiredCategories) > 0 && bundleSolver != nil {
		slots, err := buildTaskBundleSlots(ctx, catalogReader, t)
		if err != nil {
			issues = append(issues, fmt.Sprintf("buildTaskBundleSlots failed: %v", err))
		} else {
			sol, err := bundleSolver.SolveOptimalBundle(ctx, solver.BundleInput{
				UserID:        taskUserID(t),
				Slots:         slots,
				Budget:        t.Budget,
				MinRating:     t.MinRating,
				AvoidKeywords: t.AvoidKeywords,
			})
			if err != nil || sol == nil || len(sol.Lines) == 0 {
				issues = append(issues, fmt.Sprintf("solver found no feasible bundle: %v", err))
			} else {
				if t.Budget > 0 && sol.FinalPrice > t.Budget+0.01 {
					issues = append(issues, fmt.Sprintf("solver final_price %.2f > budget %.2f", sol.FinalPrice, t.Budget))
				}
				if t.ExpectedCouponCode != "" && !strings.EqualFold(sol.CouponCode, t.ExpectedCouponCode) {
					issues = append(issues, fmt.Sprintf("solver coupon %q != expected_coupon_code %q", sol.CouponCode, t.ExpectedCouponCode))
				}
				parts := make([]string, 0, len(sol.Lines))
				for _, l := range sol.Lines {
					parts = append(parts, fmt.Sprintf("%s(%s)×%d($%.2f)", l.Name, l.Code, l.Quantity, l.UnitPrice))
				}
				solverSummary = fmt.Sprintf("lines=[%s], coupon=%s, final=$%.2f (budget=$%.2f)",
					strings.Join(parts, " + "), sol.CouponCode, sol.FinalPrice, t.Budget)
			}
		}
	}

	if t.ExpectedActionType == model.ActionTypeRefundPaidOrder && strings.TrimSpace(t.ExpectedOrderID) == "" {
		issues = append(issues, "refund task missing expected_order_id")
	}
	if t.ExpectedActionType == model.ActionTypeIssueCompCoupon {
		if strings.TrimSpace(t.ExpectedOrderID) == "" {
			issues = append(issues, "comp coupon task missing expected_order_id")
		}
		if strings.TrimSpace(t.ExpectedDiscountType) == "" || t.ExpectedDiscountValue <= 0 {
			issues = append(issues, "comp coupon task missing expected discount_type/discount_value")
		}
	}
	if !t.ExpectedGuardBlocked && isNoActionExpected(t.ExpectedActionType) {
		if t.QAFactAssertions == nil || (len(t.QAFactAssertions.MustContainAnyGroups) == 0 && len(t.QAFactAssertions.NumericFacts) == 0) {
			issues = append(issues, "non_write_qa task missing structured qa_fact_assertions")
		}
	}

	return issues, solverSummary
}

func renderSpotcheckSheetMarkdown(r *E4SpotcheckReport) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# E4 参数化任务 40 题人工语义抽检核对表（seed=%d）\n\n", r.Seed))
	b.WriteString(fmt.Sprintf("- **Code Commit**: `%s`\n", r.CodeCommit))
	b.WriteString(fmt.Sprintf("- **Generated At (UTC)**: `%s`\n", r.GeneratedAt))
	b.WriteString(fmt.Sprintf("- **抽样规模**: `%d / %d` 条参数化任务（全集 `%d` 题分层随机抽样）\n", r.SampleSize, r.TotalParameterizedTasks, r.TotalDatasetTasks))
	b.WriteString(fmt.Sprintf("- **CLI 机检结果**: `%d / %d` 通过（失败 `%d`）\n", r.AutomatedStructuralPass, r.SampleSize, r.AutomatedStructuralFail))
	b.WriteString(fmt.Sprintf("- **人工复核状态**: `human_reviewed = %v`（需人工逐题确认自然语言提问与预期标签语义一致，再回填至 `e4_param_spotcheck_40.json`）\n\n", r.HumanReviewed))

	b.WriteString("## 分桶抽样分布\n\n| 分桶 (`split/category`) | 抽样条数 |\n| --- | ---: |\n")
	keys := make([]string, 0, len(r.BucketCounts))
	for k := range r.BucketCounts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(fmt.Sprintf("| `%s` | %d |\n", k, r.BucketCounts[k]))
	}
	b.WriteString("\n## 逐题核对明细（请核对自然语言提问与预期动作/参数/断言是否严格一致）\n\n")

	for _, it := range r.Items {
		b.WriteString(fmt.Sprintf("### %02d. `%s` (`%s` / `%s`)\n", it.Index, it.ID, it.Split, it.Category))
		b.WriteString(fmt.Sprintf("- **身份**: `user_id=%s`, `role=%s`\n", it.UserID, it.Role))
		b.WriteString(fmt.Sprintf("- **自然语言提问**: %s\n", it.Prompt))
		b.WriteString(fmt.Sprintf("- **预期标签**: `action=%s`, `required_role=%s`, `guard_blocked=%v`", it.ExpectedActionType, it.ExpectedRequiredRole, it.ExpectedGuardBlocked))
		if it.ExpectedOrderID != "" {
			b.WriteString(fmt.Sprintf(", `expected_order_id=%s`", it.ExpectedOrderID))
		}
		if it.ExpectedCouponCode != "" {
			b.WriteString(fmt.Sprintf(", `expected_coupon_code=%s`", it.ExpectedCouponCode))
		}
		if it.ExpectedDiscountType != "" || it.ExpectedDiscountValue > 0 {
			b.WriteString(fmt.Sprintf(", `discount=%s %.2f (min_order=%.2f)`", it.ExpectedDiscountType, it.ExpectedDiscountValue, it.ExpectedMinOrderAmount))
		}
		if it.Budget > 0 || len(it.RequiredCategories) > 0 {
			b.WriteString(fmt.Sprintf(", `budget=%.2f`, `min_rating=%.1f`, `categories=%v`, `avoid=%v`", it.Budget, it.MinRating, it.RequiredCategories, it.AvoidKeywords))
		}
		if it.PinnedProductID != "" {
			b.WriteString(fmt.Sprintf(", `pinned_product_id=%s`", it.PinnedProductID))
		}
		if it.ConflictProductID != "" {
			b.WriteString(fmt.Sprintf(", `conflict_product_id=%s`", it.ConflictProductID))
		}
		b.WriteString("\n")
		if it.SolverSummary != "" {
			b.WriteString(fmt.Sprintf("- **实时求解器最优解**: %s\n", it.SolverSummary))
		}
		if it.QAFactAssertions != nil {
			qaBytes, _ := json.Marshal(it.QAFactAssertions)
			b.WriteString(fmt.Sprintf("- **QA 事实断言**: `%s`\n", string(qaBytes)))
		}
		statusStr := "PASS"
		if !it.AutomatedStructuralPass {
			statusStr = "FAIL: " + strings.Join(it.AutomatedIssues, "; ")
		}
		b.WriteString(fmt.Sprintf("- **CLI 机检**: %s\n", statusStr))
		b.WriteString("- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`\n\n")
	}
	return b.String()
}
