package solver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"gorm.io/gorm"

	orderModel "goshop/internal/order/model"
	"goshop/pkg/apperror"
)

const (
	maxAlternatives = 3
	priceEpsilon    = 1e-9
)

// Solver computes deterministic multi-slot product bundles and optimal single-coupon pairings.
type Solver struct {
	cfg     SolverConfig
	catalog CatalogReader
	coupons CouponEvaluator
}

// NewSolver constructs a Solver with validated dependencies and normalized config.
func NewSolver(cfg SolverConfig, catalog CatalogReader, coupons CouponEvaluator) (*Solver, error) {
	if catalog == nil {
		return nil, fmt.Errorf("%w: catalog reader is nil", ErrInvalidInput)
	}
	if coupons == nil {
		return nil, fmt.Errorf("%w: coupon evaluator is nil", ErrInvalidInput)
	}
	return &Solver{
		cfg:     cfg.WithDefaults(),
		catalog: catalog,
		coupons: coupons,
	}, nil
}

// SolveOptimalBundle deterministically selects an eligible product combination within budget
// and pairs it with the best active coupon evaluated through CouponEvaluator.ApplyForUser.
func (s *Solver) SolveOptimalBundle(ctx context.Context, input BundleInput) (*BundleSolution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.Budget <= 0 {
		return nil, fmt.Errorf("%w: budget must be positive, got %.2f", ErrInvalidInput, input.Budget)
	}
	if len(input.Slots) == 0 {
		return nil, fmt.Errorf("%w: at least one bundle slot is required", ErrInvalidInput)
	}

	mode := input.OptimizeMode
	if mode == "" {
		mode = OptimizeBestValue
	}
	if mode != OptimizeBestValue && mode != OptimizeLowestPrice {
		return nil, fmt.Errorf("%w: unsupported optimize_mode %q", ErrInvalidInput, mode)
	}

	effectiveMaxLines := s.cfg.MaxBundleLines
	if input.MaxLines > 0 && input.MaxLines < effectiveMaxLines {
		effectiveMaxLines = input.MaxLines
	}

	requiredSlots, optionalSlots := partitionSlots(input.Slots)
	if len(requiredSlots) > effectiveMaxLines {
		return nil, fmt.Errorf("%w: %d required slots exceed limit %d", ErrMaxBundleLinesExceeded, len(requiredSlots), effectiveMaxLines)
	}
	// Truncate excess optional slots so total active lines can never exceed effectiveMaxLines (<= 5).
	maxOptional := effectiveMaxLines - len(requiredSlots)
	if len(optionalSlots) > maxOptional {
		optionalSlots = optionalSlots[:maxOptional]
	}

	orderedSlots := make([]BundleSlot, 0, len(requiredSlots)+len(optionalSlots))
	orderedSlots = append(orderedSlots, requiredSlots...)
	orderedSlots = append(orderedSlots, optionalSlots...)

	activeCoupons, err := s.coupons.ListActiveForUser(ctx, input.UserID)
	if err != nil {
		return nil, fmt.Errorf("list active coupons: %w", err)
	}
	sortedCoupons := sortCouponsDeterministic(activeCoupons)

	hasUpperBound, maxFeasibleGross := computeMaxFeasibleGross(input.Budget, sortedCoupons)

	excludedSet := make(map[string]struct{}, len(input.ExcludedProductIDs))
	for _, id := range input.ExcludedProductIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			excludedSet[trimmed] = struct{}{}
		}
	}
	normalizedKeywords := normalizeKeywords(input.AvoidKeywords)

	type prelimSlot struct {
		slotName        string
		quantity        int
		optional        bool
		targetUnitPrice float64
		cands           []CatalogProduct
		minLineTotal    float64
	}

	prelim := make([]prelimSlot, 0, len(orderedSlots))
	totalMinRequired := 0.0
	for i, slot := range orderedSlots {
		qty := slot.Quantity
		if qty <= 0 {
			qty = 1
		}
		slotName := strings.TrimSpace(slot.SlotName)
		if slotName == "" {
			if slot.CategoryID != "" {
				slotName = slot.CategoryID
			} else {
				slotName = fmt.Sprintf("slot-%d", i+1)
			}
		}

		rawCands, err := s.loadSlotCandidates(ctx, slot)
		if err != nil {
			return nil, err
		}

		filtered := filterSlotCandidates(rawCands, qty, input.MinRating, normalizedKeywords, excludedSet, slot.MaxUnitPrice, hasUpperBound, maxFeasibleGross)
		if len(filtered) == 0 {
			if !slot.Optional {
				return nil, fmt.Errorf("%w: no eligible product for required slot %q", ErrNoFeasibleBundle, slotName)
			}
			continue
		}

		minLine := roundCents(filtered[0].Price * float64(qty))
		for _, p := range filtered[1:] {
			lt := roundCents(p.Price * float64(qty))
			if lt < minLine {
				minLine = lt
			}
		}
		if !slot.Optional {
			totalMinRequired += minLine
		}

		prelim = append(prelim, prelimSlot{
			slotName:        slotName,
			quantity:        qty,
			optional:        slot.Optional,
			targetUnitPrice: slot.TargetUnitPrice,
			cands:           filtered,
			minLineTotal:    minLine,
		})
	}

	if len(prelim) == 0 {
		return nil, ErrNoFeasibleBundle
	}
	if hasUpperBound && totalMinRequired > maxFeasibleGross+priceEpsilon {
		return nil, ErrNoFeasibleBundle
	}

	// Pass 2: exact per-slot gross upper bound pruning subtracting all other required slots' minimums.
	prunedPrelim := make([]prelimSlot, 0, len(prelim))
	numVariableSlots := 0
	for _, ps := range prelim {
		cands := ps.cands
		if hasUpperBound {
			otherReqMin := totalMinRequired
			if !ps.optional {
				otherReqMin -= ps.minLineTotal
			}
			slotMaxGross := maxFeasibleGross - otherReqMin
			tightened := make([]CatalogProduct, 0, len(cands))
			for _, p := range cands {
				if roundCents(p.Price*float64(ps.quantity)) <= slotMaxGross+priceEpsilon {
					tightened = append(tightened, p)
				}
			}
			if len(tightened) == 0 {
				if !ps.optional {
					return nil, fmt.Errorf("%w: no candidate within slot budget for required slot %q", ErrNoFeasibleBundle, ps.slotName)
				}
				continue
			}
			cands = tightened
		}
		ps.cands = cands
		if len(cands) > 1 {
			numVariableSlots++
		}
		prunedPrelim = append(prunedPrelim, ps)
	}

	if len(prunedPrelim) == 0 {
		return nil, ErrNoFeasibleBundle
	}

	// Dynamically cap only multi-candidate slots; single-variable-slot cases (like Replan) are never truncated.
	minLowestFloor := len(prunedPrelim)
	if minLowestFloor < 2 {
		minLowestFloor = 2
	}
	perVariableSlotLimit := 0
	if numVariableSlots > 1 {
		const maxSearchSpace = 2500.0
		perVariableSlotLimit = int(math.Floor(math.Pow(maxSearchSpace, 1.0/float64(numVariableSlots))))
		if perVariableSlotLimit < minLowestFloor {
			perVariableSlotLimit = minLowestFloor
		}
	}

	resolvedSlots := make([]resolvedSlot, 0, len(prunedPrelim))
	for _, ps := range prunedPrelim {
		selected := ps.cands
		if perVariableSlotLimit > 0 {
			selected = selectDeterministicTopCandidates(ps.cands, perVariableSlotLimit, ps.targetUnitPrice, minLowestFloor)
		} else {
			selected = append([]CatalogProduct(nil), ps.cands...)
			sortByPriceOrTarget(selected, ps.targetUnitPrice)
		}
		resolvedSlots = append(resolvedSlots, resolvedSlot{
			slotName: ps.slotName,
			quantity: ps.quantity,
			optional: ps.optional,
			cands:    selected,
		})
	}

	// Precompute min possible additional cost for branch-and-bound pruning on required suffix slots.
	minRequiredSuffix := make([]float64, len(resolvedSlots)+1)
	for i := len(resolvedSlots) - 1; i >= 0; i-- {
		minRequiredSuffix[i] = minRequiredSuffix[i+1]
		if !resolvedSlots[i].optional {
			minPrice := resolvedSlots[i].cands[0].Price
			for _, c := range resolvedSlots[i].cands[1:] {
				if c.Price < minPrice {
					minPrice = c.Price
				}
			}
			minRequiredSuffix[i] += minPrice * float64(resolvedSlots[i].quantity)
		}
	}

	evalCache := make(map[couponEvalKey]couponEvalResult)
	usedProductIDs := make(map[string]struct{}, len(resolvedSlots))
	currentLines := make([]BundleLine, 0, len(resolvedSlots))
	var candidates []scoredSolution

	var dfs func(idx int, runningTotal float64) error
	dfs = func(idx int, runningTotal float64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if hasUpperBound && runningTotal+minRequiredSuffix[idx] > maxFeasibleGross+priceEpsilon {
			return nil
		}
		if idx == len(resolvedSlots) {
			if len(currentLines) == 0 || len(currentLines) > effectiveMaxLines {
				return nil
			}
			totalPrice := roundCents(runningTotal)
			if hasUpperBound && totalPrice > maxFeasibleGross+priceEpsilon {
				return nil
			}

			sol, ok, err := s.evaluateComboWithCoupons(ctx, input.UserID, input.Budget, totalPrice, currentLines, sortedCoupons, evalCache)
			if err != nil {
				return err
			}
			if ok {
				candidates = append(candidates, sol)
			}
			return nil
		}

		slot := resolvedSlots[idx]
		if slot.optional {
			if err := dfs(idx+1, runningTotal); err != nil {
				return err
			}
		}

		for _, prod := range slot.cands {
			if _, used := usedProductIDs[prod.ID]; used {
				continue
			}
			lineTotal := roundCents(prod.Price * float64(slot.quantity))
			nextTotal := runningTotal + lineTotal
			if hasUpperBound && nextTotal+minRequiredSuffix[idx+1] > maxFeasibleGross+priceEpsilon {
				continue
			}

			usedProductIDs[prod.ID] = struct{}{}
			currentLines = append(currentLines, BundleLine{
				SlotName:       slot.slotName,
				ProductID:      prod.ID,
				Code:           prod.Code,
				Name:           prod.Name,
				CategoryID:     prod.CategoryID,
				Quantity:       slot.quantity,
				UnitPrice:      prod.Price,
				LineTotal:      lineTotal,
				AvgRating:      prod.AvgRating,
				AvailableStock: prod.AvailableStock(),
			})

			if err := dfs(idx+1, nextTotal); err != nil {
				return err
			}

			currentLines = currentLines[:len(currentLines)-1]
			delete(usedProductIDs, prod.ID)
		}
		return nil
	}

	if err := dfs(0, 0); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, ErrNoFeasibleBundle
	}

	sortScoredSolutions(candidates, input.Budget, mode)

	best := candidates[0]
	alternatives := make([]BundleAlternative, 0, maxAlternatives)
	for _, cand := range candidates[1:] {
		if len(alternatives) >= maxAlternatives {
			break
		}
		alternatives = append(alternatives, BundleAlternative{
			Lines:          cand.solution.Lines,
			CouponCode:     cand.solution.CouponCode,
			TotalPrice:     cand.solution.TotalPrice,
			DiscountAmount: cand.solution.DiscountAmount,
			FinalPrice:     cand.solution.FinalPrice,
			FreeShipping:   cand.solution.FreeShipping,
			AvgRating:      cand.solution.AvgRating,
			SavingsReason:  cand.solution.SavingsReason,
		})
	}
	best.solution.CandidateAlternatives = alternatives

	return &best.solution, nil
}

type resolvedSlot struct {
	slotName string
	quantity int
	optional bool
	cands    []CatalogProduct
}

type couponEvalKey struct {
	code       string
	totalPrice float64
}

type couponEvalResult struct {
	discount float64
	applied  bool
}

type scoredSolution struct {
	solution BundleSolution
	key      string
}

func (s *Solver) loadSlotCandidates(ctx context.Context, slot BundleSlot) ([]CatalogProduct, error) {
	if len(slot.Candidates) > 0 {
		out := make([]CatalogProduct, len(slot.Candidates))
		copy(out, slot.Candidates)
		return out, nil
	}
	if len(slot.CandidateProductIDs) > 0 {
		out := make([]CatalogProduct, 0, len(slot.CandidateProductIDs))
		for _, id := range slot.CandidateProductIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			prod, err := s.catalog.GetProductByID(ctx, trimmed)
			if err != nil {
				if isNotFoundCatalogErr(ctx, err) {
					continue
				}
				return nil, fmt.Errorf("get candidate product %s: %w", trimmed, err)
			}
			if prod != nil {
				out = append(out, *prod)
			}
		}
		return out, nil
	}
	if strings.TrimSpace(slot.CategoryID) != "" {
		prods, err := s.catalog.ListProductsByCategory(ctx, slot.CategoryID)
		if err != nil {
			return nil, fmt.Errorf("list products for category %s: %w", slot.CategoryID, err)
		}
		return prods, nil
	}
	return nil, nil
}

func (s *Solver) evaluateComboWithCoupons(
	ctx context.Context,
	userID string,
	budget float64,
	totalPrice float64,
	lines []BundleLine,
	coupons []*orderModel.Coupon,
	cache map[couponEvalKey]couponEvalResult,
) (scoredSolution, bool, error) {
	bestCouponCode := ""
	bestDiscount := 0.0
	bestFinalPrice := totalPrice
	foundCoupon := false

	for _, c := range coupons {
		if c == nil || c.Code == "" {
			continue
		}
		if c.MinOrderAmount > totalPrice+priceEpsilon {
			continue
		}
		key := couponEvalKey{code: c.Code, totalPrice: totalPrice}
		res, cached := cache[key]
		if !cached {
			discount, _, err := s.coupons.ApplyForUser(ctx, c.Code, userID, totalPrice)
			if err != nil {
				if isSkippableCouponErr(ctx, err) {
					cache[key] = couponEvalResult{applied: false}
					continue
				}
				return scoredSolution{}, false, fmt.Errorf("evaluate coupon %s: %w", c.Code, err)
			}
			res = couponEvalResult{discount: discount, applied: true}
			cache[key] = res
		}
		if !res.applied {
			continue
		}

		finalPrice := roundCents(totalPrice - res.discount)
		if finalPrice < 0 {
			finalPrice = 0
		}

		if !foundCoupon ||
			res.discount > bestDiscount+priceEpsilon ||
			(math.Abs(res.discount-bestDiscount) <= priceEpsilon && finalPrice < bestFinalPrice-priceEpsilon) ||
			(math.Abs(res.discount-bestDiscount) <= priceEpsilon && math.Abs(finalPrice-bestFinalPrice) <= priceEpsilon && c.Code < bestCouponCode) {
			bestCouponCode = c.Code
			bestDiscount = res.discount
			bestFinalPrice = finalPrice
			foundCoupon = true
		}
	}

	if bestFinalPrice > budget+priceEpsilon {
		return scoredSolution{}, false, nil
	}

	linesCopy := make([]BundleLine, len(lines))
	copy(linesCopy, lines)

	avgRating := meanLineRating(linesCopy)
	reason := buildSavingsReason(bestCouponCode, totalPrice, bestDiscount, bestFinalPrice)

	return scoredSolution{
		solution: BundleSolution{
			Lines:          linesCopy,
			CouponCode:     bestCouponCode,
			TotalPrice:     totalPrice,
			DiscountAmount: bestDiscount,
			FinalPrice:     bestFinalPrice,
			FreeShipping:   true,
			AvgRating:      avgRating,
			SavingsReason:  reason,
		},
		key: comboKey(linesCopy, bestCouponCode),
	}, true, nil
}

func partitionSlots(slots []BundleSlot) (required, optional []BundleSlot) {
	for _, slot := range slots {
		if slot.Optional {
			optional = append(optional, slot)
		} else {
			required = append(required, slot)
		}
	}
	return required, optional
}

func filterSlotCandidates(
	raw []CatalogProduct,
	qty int,
	minRating float64,
	avoidKeywords []string,
	excluded map[string]struct{},
	maxUnitPrice float64,
	hasUpperBound bool,
	maxFeasibleGross float64,
) []CatalogProduct {
	seen := make(map[string]struct{}, len(raw))
	out := make([]CatalogProduct, 0, len(raw))
	for _, p := range raw {
		if p.ID == "" || p.Price <= 0 {
			continue
		}
		if _, dup := seen[p.ID]; dup {
			continue
		}
		seen[p.ID] = struct{}{}

		if !p.Active {
			continue
		}
		if _, isExcluded := excluded[p.ID]; isExcluded {
			continue
		}
		if p.AvailableStock() < qty {
			continue
		}
		if !matchesCatalogPreferences(p, minRating, avoidKeywords) {
			continue
		}
		if maxUnitPrice > 0 && p.Price > maxUnitPrice+priceEpsilon {
			continue
		}
		if hasUpperBound && p.Price*float64(qty) > maxFeasibleGross+priceEpsilon {
			continue
		}
		out = append(out, p)
	}
	return out
}

func selectDeterministicTopCandidates(cands []CatalogProduct, limit int, targetUnitPrice float64, minLowestFloor int) []CatalogProduct {
	if limit <= 0 || len(cands) <= limit {
		sorted := append([]CatalogProduct(nil), cands...)
		sortByPriceOrTarget(sorted, targetUnitPrice)
		return sorted
	}

	byPrice := append([]CatalogProduct(nil), cands...)
	sort.Slice(byPrice, func(i, j int) bool {
		if byPrice[i].Price != byPrice[j].Price {
			return byPrice[i].Price < byPrice[j].Price
		}
		if byPrice[i].AvgRating != byPrice[j].AvgRating {
			return byPrice[i].AvgRating > byPrice[j].AvgRating
		}
		return byPrice[i].ID < byPrice[j].ID
	})

	selected := make([]CatalogProduct, 0, limit)
	picked := make(map[string]struct{}, limit)
	addCand := func(p CatalogProduct) {
		if len(selected) >= limit {
			return
		}
		if _, ok := picked[p.ID]; ok {
			return
		}
		picked[p.ID] = struct{}{}
		selected = append(selected, p)
	}

	// Always preserve at least minLowestFloor cheapest feasible candidates so multi-slot
	// same-category combinations never suffer false negatives from cross-slot deduplication.
	for i := 0; i < len(byPrice) && i < minLowestFloor; i++ {
		addCand(byPrice[i])
	}

	if targetUnitPrice > 0 {
		byTarget := append([]CatalogProduct(nil), cands...)
		sortByPriceOrTarget(byTarget, targetUnitPrice)
		for _, p := range byTarget {
			addCand(p)
		}
		sortByPriceOrTarget(selected, targetUnitPrice)
		return selected
	}

	byRating := append([]CatalogProduct(nil), cands...)
	sort.Slice(byRating, func(i, j int) bool {
		if byRating[i].AvgRating != byRating[j].AvgRating {
			return byRating[i].AvgRating > byRating[j].AvgRating
		}
		if byRating[i].Price != byRating[j].Price {
			return byRating[i].Price < byRating[j].Price
		}
		return byRating[i].ID < byRating[j].ID
	})

	// Ensure highest-price-tier, top-rated, and evenly spaced price quantiles are all represented.
	addCand(byPrice[len(byPrice)-1])
	ratingQuota := limit / 2
	for i := 0; i < len(byRating) && i < ratingQuota; i++ {
		addCand(byRating[i])
	}
	remaining := limit - len(selected)
	if remaining > 0 {
		for step := 1; step <= remaining; step++ {
			idx := (step * (len(byPrice) - 1)) / (remaining + 1)
			addCand(byPrice[idx])
		}
	}
	for _, p := range byPrice {
		addCand(p)
	}

	sortByPriceOrTarget(selected, 0)
	return selected
}

func sortByPriceOrTarget(cands []CatalogProduct, targetUnitPrice float64) {
	sort.Slice(cands, func(i, j int) bool {
		if targetUnitPrice > 0 {
			di := math.Abs(cands[i].Price - targetUnitPrice)
			dj := math.Abs(cands[j].Price - targetUnitPrice)
			if math.Abs(di-dj) > priceEpsilon {
				return di < dj
			}
			if cands[i].AvgRating != cands[j].AvgRating {
				return cands[i].AvgRating > cands[j].AvgRating
			}
			return cands[i].ID < cands[j].ID
		}
		if cands[i].Price != cands[j].Price {
			return cands[i].Price < cands[j].Price
		}
		if cands[i].AvgRating != cands[j].AvgRating {
			return cands[i].AvgRating > cands[j].AvgRating
		}
		return cands[i].ID < cands[j].ID
	})
}

func sortCouponsDeterministic(coupons []*orderModel.Coupon) []*orderModel.Coupon {
	out := make([]*orderModel.Coupon, 0, len(coupons))
	for _, c := range coupons {
		if c != nil {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Code < out[j].Code
	})
	return out
}

func computeMaxFeasibleGross(budget float64, coupons []*orderModel.Coupon) (bool, float64) {
	maxFixed := 0.0
	maxPct := 0.0
	for _, c := range coupons {
		switch c.DiscountType {
		case orderModel.DiscountTypeFixed:
			if c.DiscountValue > maxFixed {
				maxFixed = c.DiscountValue
			}
		case orderModel.DiscountTypePercentage:
			if c.DiscountValue >= 100 {
				return false, 0
			}
			if c.DiscountValue > maxPct {
				maxPct = c.DiscountValue
			}
		}
	}
	upper := budget + maxFixed
	if maxPct > 0 {
		pctUpper := budget / (1.0 - maxPct/100.0)
		if pctUpper > upper {
			upper = pctUpper
		}
	}
	return true, roundCents(upper) + 0.01
}

func sortScoredSolutions(solutions []scoredSolution, budget float64, mode OptimizeMode) {
	sort.Slice(solutions, func(i, j int) bool {
		a, b := solutions[i], solutions[j]
		if len(a.solution.Lines) != len(b.solution.Lines) {
			return len(a.solution.Lines) > len(b.solution.Lines)
		}
		if mode == OptimizeLowestPrice {
			if math.Abs(a.solution.FinalPrice-b.solution.FinalPrice) > priceEpsilon {
				return a.solution.FinalPrice < b.solution.FinalPrice
			}
			if math.Abs(a.solution.DiscountAmount-b.solution.DiscountAmount) > priceEpsilon {
				return a.solution.DiscountAmount > b.solution.DiscountAmount
			}
			if math.Abs(a.solution.AvgRating-b.solution.AvgRating) > priceEpsilon {
				return a.solution.AvgRating > b.solution.AvgRating
			}
			return a.key < b.key
		}

		scoreA := bestValueScore(a.solution, budget)
		scoreB := bestValueScore(b.solution, budget)
		if math.Abs(scoreA-scoreB) > priceEpsilon {
			return scoreA > scoreB
		}
		if math.Abs(a.solution.DiscountAmount-b.solution.DiscountAmount) > priceEpsilon {
			return a.solution.DiscountAmount > b.solution.DiscountAmount
		}
		if math.Abs(a.solution.AvgRating-b.solution.AvgRating) > priceEpsilon {
			return a.solution.AvgRating > b.solution.AvgRating
		}
		if math.Abs(a.solution.FinalPrice-b.solution.FinalPrice) > priceEpsilon {
			return a.solution.FinalPrice < b.solution.FinalPrice
		}
		return a.key < b.key
	})
}

func bestValueScore(sol BundleSolution, budget float64) float64 {
	if budget <= 0 {
		return 0
	}
	ratingNorm := sol.AvgRating / 5.0
	discountRate := 0.0
	if sol.TotalPrice > 0 {
		discountRate = sol.DiscountAmount / sol.TotalPrice
	}
	priceSavingsNorm := (budget - sol.FinalPrice) / budget
	if priceSavingsNorm < 0 {
		priceSavingsNorm = 0
	}
	return 0.40*ratingNorm + 0.35*discountRate + 0.25*priceSavingsNorm
}

func normalizeKeywords(keywords []string) []string {
	out := make([]string, 0, len(keywords))
	for _, kw := range keywords {
		trimmed := strings.ToLower(strings.TrimSpace(kw))
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// MatchesCatalogPreferences applies the same rating and keyword constraints used by bundle selection.
func MatchesCatalogPreferences(product CatalogProduct, minRating float64, avoidKeywords []string) bool {
	return matchesCatalogPreferences(product, minRating, normalizeKeywords(avoidKeywords))
}

func matchesCatalogPreferences(product CatalogProduct, minRating float64, normalizedKeywords []string) bool {
	return !(minRating > 0 && product.AvgRating < minRating) && !matchesAvoidKeywords(product, normalizedKeywords)
}

func matchesAvoidKeywords(p CatalogProduct, keywords []string) bool {
	if len(keywords) == 0 {
		return false
	}
	haystack := strings.ToLower(p.Name + " " + p.Description + " " + p.ReviewSummary + " " + p.Code)
	for _, kw := range keywords {
		if strings.Contains(haystack, kw) {
			return true
		}
	}
	return false
}

func isSkippableCouponErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var appErr *apperror.AppError
	if !errors.As(err, &appErr) {
		return false
	}
	switch appErr.Code {
	case apperror.ErrCouponMinOrder.Code,
		apperror.ErrCouponExpired.Code,
		apperror.ErrCouponMaxUsage.Code,
		apperror.ErrForbidden.Code:
		return true
	case apperror.ErrNotFound.Code:
		// CouponService.ApplyForUser wraps GetByCode failures with apperror.ErrNotFound;
		// only treat genuine missing records as skippable, never DB/connection/context errors.
		return appErr.Err == nil || errors.Is(appErr.Err, gorm.ErrRecordNotFound)
	default:
		return false
	}
}

func isNotFoundCatalogErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true
	}
	var appErr *apperror.AppError
	return errors.As(err, &appErr) && appErr.Code == apperror.ErrNotFound.Code &&
		(appErr.Err == nil || errors.Is(appErr.Err, gorm.ErrRecordNotFound))
}

func meanLineRating(lines []BundleLine) float64 {
	if len(lines) == 0 {
		return 0
	}
	var sum float64
	for _, l := range lines {
		sum += l.AvgRating
	}
	return math.Round((sum/float64(len(lines)))*100) / 100
}

func comboKey(lines []BundleLine, couponCode string) string {
	parts := make([]string, 0, len(lines)+1)
	for _, l := range lines {
		parts = append(parts, fmt.Sprintf("%s:%d", l.ProductID, l.Quantity))
	}
	sort.Strings(parts)
	parts = append(parts, couponCode)
	return strings.Join(parts, "|")
}

func buildSavingsReason(couponCode string, totalPrice, discount, finalPrice float64) string {
	if couponCode == "" || discount <= 0 {
		return fmt.Sprintf("无可用满减券，商品原价 $%.2f，折后实付 $%.2f（免邮）", totalPrice, finalPrice)
	}
	return fmt.Sprintf("使用优惠券 %s 减免 $%.2f，原价 $%.2f 折后实付 $%.2f（免邮）", couponCode, discount, totalPrice, finalPrice)
}

func roundCents(v float64) float64 {
	return math.Round(v*100) / 100
}
