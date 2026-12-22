package shadowbook

import (
	"sort"
	"time"

	"github.com/trade-eval/telemetry-ingester/model"
)

const (
	qtyEpsilon   = 1e-6
	priceEpsilon = 0.01 // one cent
	idleBookTTL  = 30 * time.Minute
	sweepEvery   = 5 * time.Minute
)

// BookKey uniquely scopes a shadow order book and pipeline sequence cursor to
// a single (contestant, test) run so trailing events from an older test never
// reset a newer test's state.
type BookKey struct {
	ContestantID string
	TestID       string
}

// CorrectnessValidator replays events through the authoritative book in
// sequence order and judges correctness in two distinct ways:
//
//   - In the serialized correctness phase the platform drives the contestant
//     with a single in-order stream, so the true processing order is known and
//     the comparison against the reference is exact: status must match, filled
//     price must be within one cent, filled quantity must match.
//   - In the concurrent load phase the true processing order is not observable,
//     so correctness is judged only by ordering-independent hard-violation
//     checks. Full order-book matching is skipped during PhaseLoad so memory
//     stays bounded to price-level facts.
type CorrectnessValidator struct {
	books     map[BookKey]*OrderBook
	lastSweep time.Time
}

// NewCorrectnessValidator constructs the validator.
func NewCorrectnessValidator() *CorrectnessValidator {
	return &CorrectnessValidator{
		books:     make(map[BookKey]*OrderBook),
		lastSweep: time.Now(),
	}
}

// GetBook returns an existing OrderBook for key, or nil if absent.
func (v *CorrectnessValidator) GetBook(key BookKey) *OrderBook {
	return v.books[key]
}

// GetOrCreateBook returns the OrderBook for key, creating one if absent.
func (v *CorrectnessValidator) GetOrCreateBook(key BookKey) *OrderBook {
	b := v.books[key]
	if b == nil {
		b = NewOrderBook()
		v.books[key] = b
	}
	return b
}

// RestoreBook replaces the stored OrderBook for key (used to roll back a
// correctness-phase batch when TimescaleDB persistence fails).
func (v *CorrectnessValidator) RestoreBook(key BookKey, b *OrderBook) {
	if b == nil {
		delete(v.books, key)
		return
	}
	v.books[key] = b
}

// SweepIdle evicts order books that have not received events for maxAge.
func (v *CorrectnessValidator) SweepIdle(now time.Time, maxAge time.Duration) {
	for k, b := range v.books {
		b.mu.RLock()
		idle := now.Sub(b.lastSeen) > maxAge
		b.mu.RUnlock()
		if idle {
			delete(v.books, k)
		}
	}
	v.lastSweep = now
}

// ValidateBatch processes events in send-time sequence order and returns one
// verdict per input event, aligned with the caller's original slice indices.
func (v *CorrectnessValidator) ValidateBatch(events []model.TelemetryEvent) []model.ValidationResult {
	now := time.Now()
	if now.Sub(v.lastSweep) > sweepEvery {
		v.SweepIdle(now, idleBookTTL)
	}

	type indexedEvent struct {
		idx   int
		event model.TelemetryEvent
	}
	ordered := make([]indexedEvent, len(events))
	for i, e := range events {
		ordered[i] = indexedEvent{idx: i, event: e}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].event.SequenceNumber < ordered[j].event.SequenceNumber
	})

	loadSeeded := make(map[BookKey]bool)
	results := make([]model.ValidationResult, len(events))
	for i, item := range ordered {
		e := item.event
		key := BookKey{ContestantID: e.ContestantID, TestID: e.TestID}
		book := v.GetOrCreateBook(key)

		if e.Phase == model.PhaseLoad {
			// Once entering the concurrent load phase for this test, pre-seed
			// all load-phase limit quotes present in this batch for this
			// (contestant, test) so valid microsecond TCP reordering between
			// maker & taker never flags PriceEverQuoted false.
			if !loadSeeded[key] {
				loadSeeded[key] = true
				for _, future := range ordered[i:] {
					fe := future.event
					if fe.ContestantID != e.ContestantID || fe.TestID != e.TestID || fe.Phase != model.PhaseLoad {
						continue
					}
					if fe.OrderType == "LIMIT_BUY" || fe.OrderType == "LIMIT_SELL" {
						book.RecordLoadQuote(fe.Price, fe.OrderType == "LIMIT_BUY")
					}
				}
			}
			if e.OrderType == "LIMIT_BUY" || e.OrderType == "LIMIT_SELL" {
				book.RecordLoadQuote(e.Price, e.OrderType == "LIMIT_BUY")
			} else {
				book.Touch()
			}
			results[item.idx] = validate(book, e, ExpectedFill{})
			continue
		}

		// Serialized correctness phase: run exact price-time matching.
		expected := book.ProcessOrder(Order{
			ID:           e.OrderID,
			ContestantID: e.ContestantID,
			Type:         e.OrderType,
			Price:        e.Price,
			Quantity:     e.Quantity,
			SubmittedAt:  e.SequenceNumber,
		})
		results[item.idx] = validate(book, e, expected)
	}
	return results
}

// validate applies the hard-violation checks (all phases) and, in the
// correctness phase, the exact comparison.
func validate(book *OrderBook, e model.TelemetryEvent, expected ExpectedFill) model.ValidationResult {
	if reason := hardViolation(book, e); reason != "" {
		return model.ValidationResult{Correct: false, HardViolation: true, Reason: reason}
	}
	if e.Phase == model.PhaseCorrectness {
		return exactCompare(expected, e.ActualFill)
	}
	// Load phase, no hard violation: ordering-sensitive disagreements are
	// tolerated and do not count against correctness.
	return model.ValidationResult{Correct: true}
}

// hardViolation returns a non-empty reason if the contestant's reported fill is
// impossible regardless of how a concurrent server interleaved its processing.
// It uses facts accumulated over the whole test (the lowest ask and highest bid
// ever quoted, every price ever quoted), so it does not depend on the exact
// interleaving the validator happened to replay. The order has already been
// processed through the book, so its own quote is reflected in the facts.
func hardViolation(book *OrderBook, e model.TelemetryEvent) string {
	a := e.ActualFill
	if a.Quantity < -qtyEpsilon {
		return "negative quantity"
	}
	isCancel := e.OrderType == "CANCEL"
	// You can never fill more than you submitted. Ordering-independent.
	if !isCancel && e.Quantity > 0 && a.Quantity > e.Quantity+qtyEpsilon {
		return "overfill: filled more than submitted"
	}
	// The remaining checks apply only to a claimed fill.
	if a.Status != StatusFilled && a.Status != StatusPartial {
		return ""
	}
	facts := book.Facts()
	switch e.OrderType {
	case "MARKET_BUY", "LIMIT_BUY":
		if !facts.AnyAsk {
			return "impossible fill: no ask liquidity ever existed"
		}
		if e.OrderType == "LIMIT_BUY" && e.Price > 0 && facts.MinAskEver > e.Price+priceEpsilon {
			return "impossible cross: buy price below the lowest ask ever quoted"
		}
	case "MARKET_SELL", "LIMIT_SELL":
		if !facts.AnyBid {
			return "impossible fill: no bid liquidity ever existed"
		}
		if e.OrderType == "LIMIT_SELL" && e.Price > 0 && facts.MaxBidEver < e.Price-priceEpsilon {
			return "impossible cross: sell price above the highest bid ever quoted"
		}
	}
	// A fill can only occur at a resting limit price. A fill at a price that was
	// never quoted as a limit order is fabricated.
	if a.Price > 0 && !book.PriceEverQuoted(a.Price) {
		return "impossible price: fill at a price never quoted in the book"
	}
	return ""
}

// exactCompare is the strict comparison used in the serialized correctness
// phase. Status must match exactly; for fills, quantity must match and price
// must be within one cent. There are no status tolerations here: that is what
// makes an always-FILLED submission score near zero.
func exactCompare(expected ExpectedFill, actual model.Fill) model.ValidationResult {
	if actual.Status == "" {
		return model.ValidationResult{Correct: false, Reason: "missing actual fill"}
	}
	if expected.Status != actual.Status {
		return model.ValidationResult{Correct: false, Reason: "status mismatch: expected " + expected.Status + " got " + actual.Status}
	}
	if expected.Status == StatusFilled || expected.Status == StatusPartial {
		if d := expected.FilledQty - actual.Quantity; d > qtyEpsilon || d < -qtyEpsilon {
			return model.ValidationResult{Correct: false, Reason: "filled quantity mismatch"}
		}
		// A fill must report its real execution price. Reporting 0 (or a price
		// off by more than a cent) is a mismatch.
		if expected.FilledPrice > 0 {
			if d := expected.FilledPrice - actual.Price; d > priceEpsilon || d < -priceEpsilon {
				return model.ValidationResult{Correct: false, Reason: "filled price mismatch"}
			}
		}
	}
	return model.ValidationResult{Correct: true}
}
