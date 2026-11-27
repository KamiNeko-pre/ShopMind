package solver

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ReplanAfterInsufficientStock excludes (or optionally reduces quantity for) the conflicting
// product from a 409 INSUFFICIENT_STOCK response, pulls real-time in-stock candidates from the
// same CategoryID matching rating/avoid-keyword constraints, and reruns SolveOptimalBundle to
// recompute the optimal coupon and verify FinalPrice <= Budget.
func (s *Solver) ReplanAfterInsufficientStock(ctx context.Context, input ReplanInput) (*BundleSolution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.Budget <= 0 {
		return nil, fmt.Errorf("%w: budget must be positive, got %.2f", ErrInvalidInput, input.Budget)
	}
	if len(input.OriginalLines) == 0 {
		return nil, fmt.Errorf("%w: original_lines is required", ErrInvalidInput)
	}
	if len(input.OriginalLines) > s.cfg.MaxBundleLines {
		return nil, fmt.Errorf("%w: %d original lines exceed limit %d", ErrMaxBundleLinesExceeded, len(input.OriginalLines), s.cfg.MaxBundleLines)
	}
	conflictID := strings.TrimSpace(input.ConflictProductID)
	if conflictID == "" {
		return nil, fmt.Errorf("%w: conflict_product_id is required", ErrInvalidInput)
	}

	excluded := make([]string, 0, len(input.ExcludedProductIDs)+1)
	excludedSet := make(map[string]struct{}, len(input.ExcludedProductIDs)+1)
	for _, id := range input.ExcludedProductIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, ok := excludedSet[trimmed]; !ok {
			excludedSet[trimmed] = struct{}{}
			excluded = append(excluded, trimmed)
		}
	}

	slots := make([]BundleSlot, 0, len(input.OriginalLines))
	foundConflict := false

	for idx, line := range input.OriginalLines {
		pid := strings.TrimSpace(line.ProductID)
		if pid == "" {
			return nil, fmt.Errorf("%w: original_lines[%d].product_id is empty", ErrInvalidInput, idx)
		}
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}

		prod, err := s.catalog.GetProductByID(ctx, pid)
		if err != nil && !isNotFoundCatalogErr(ctx, err) {
			return nil, fmt.Errorf("lookup product %s: %w", pid, err)
		}

		if pid == conflictID {
			foundConflict = true
			categoryID := strings.TrimSpace(line.CategoryID)
			targetPrice := line.UnitPrice
			if prod != nil {
				if categoryID == "" {
					categoryID = prod.CategoryID
				}
				if targetPrice <= 0 {
					targetPrice = prod.Price
				}
			}

			// If partial stock remains and AllowQtyReduction is explicitly enabled, try reduced qty first;
			// otherwise exclude the conflicting SKU and switch to a same-category substitute.
			if input.AllowQtyReduction && prod != nil && prod.Active && prod.AvailableStock() > 0 && prod.AvailableStock() < qty {
				reducedProd := *prod
				slots = append(slots, BundleSlot{
					SlotName:   fmt.Sprintf("replan-%s", pid),
					CategoryID: categoryID,
					Candidates: []CatalogProduct{reducedProd},
					Quantity:   prod.AvailableStock(),
				})
				continue
			}

			if _, ok := excludedSet[conflictID]; !ok {
				excludedSet[conflictID] = struct{}{}
				excluded = append(excluded, conflictID)
			}
			if categoryID == "" {
				return nil, fmt.Errorf("%w: missing category_id for conflict product %s", ErrNoSubstituteWithinConstraints, conflictID)
			}

			slots = append(slots, BundleSlot{
				SlotName:        fmt.Sprintf("substitute-%s", categoryID),
				CategoryID:      categoryID,
				Quantity:        qty,
				TargetUnitPrice: targetPrice,
			})
			continue
		}

		if prod == nil {
			return nil, fmt.Errorf("%w: original product %s not found", ErrNoSubstituteWithinConstraints, pid)
		}
		slots = append(slots, BundleSlot{
			SlotName:   fmt.Sprintf("keep-%s", pid),
			CategoryID: prod.CategoryID,
			Candidates: []CatalogProduct{*prod},
			Quantity:   qty,
		})
	}

	if !foundConflict {
		return nil, fmt.Errorf("%w: conflict_product_id %q not present in original_lines", ErrInvalidInput, conflictID)
	}

	sol, err := s.SolveOptimalBundle(ctx, BundleInput{
		UserID:             input.UserID,
		Slots:              slots,
		Budget:             input.Budget,
		MinRating:          input.MinRating,
		AvoidKeywords:      input.AvoidKeywords,
		ExcludedProductIDs: excluded,
		OptimizeMode:       input.OptimizeMode,
	})
	if err != nil {
		if errors.Is(err, ErrNoFeasibleBundle) {
			return nil, fmt.Errorf("%w: %v", ErrNoSubstituteWithinConstraints, err)
		}
		return nil, err
	}

	sol.SubstitutedFromProductID = conflictID
	for _, l := range sol.Lines {
		if strings.HasPrefix(l.SlotName, "substitute-") {
			sol.SubstitutedToProductID = l.ProductID
			sol.SavingsReason = fmt.Sprintf("原商品 %s 库存不足已自动平替为 %s（%s）；%s", conflictID, l.ProductID, l.Name, sol.SavingsReason)
			break
		}
	}

	return sol, nil
}
