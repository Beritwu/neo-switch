package protocol

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Default byte budgets cover pending answer chunks, decoder buffers and the
// replay cache retained for a retry. They are deliberately finite: a slow
// reader or a long-lived replay turn must fail one turn, not grow forever.
const (
	DefaultTurnByteBudget   int64 = 64 << 20
	DefaultGlobalByteBudget int64 = 256 << 20
)

// BudgetSnapshot exposes retained, peak and released bytes and the reasons
// they were released, for diagnostics and tests.
type BudgetSnapshot struct {
	Limit          int64            `json:"limit"`
	Used           int64            `json:"used"`
	Peak           int64            `json:"peak"`
	Released       int64            `json:"released"`
	Rejected       int64            `json:"rejected"`
	RetainedByKind map[string]int64 `json:"retained_by_kind,omitempty"`
	ReleaseReasons map[string]int64 `json:"release_reasons,omitempty"`
}

// GlobalBudget is the daemon-wide byte budget shared by concurrent turns.
type GlobalBudget struct {
	mu       sync.Mutex
	limit    int64
	used     int64
	peak     int64
	released int64
	rejected int64
	reasons  map[string]int64
}

// NewGlobalBudget creates a global budget; limit <= 0 means DefaultGlobalByteBudget.
func NewGlobalBudget(limit int64) *GlobalBudget {
	if limit <= 0 {
		limit = DefaultGlobalByteBudget
	}
	return &GlobalBudget{limit: limit, reasons: map[string]int64{}}
}

// Limit returns the global limit in bytes.
func (g *GlobalBudget) Limit() int64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.limit
}

func (g *GlobalBudget) reserve(n int64) bool {
	if g == nil {
		return true
	}
	if n < 0 {
		n = 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.used+n > g.limit {
		g.rejected += n
		return false
	}
	g.used += n
	if g.used > g.peak {
		g.peak = g.used
	}
	return true
}

func (g *GlobalBudget) release(n int64, reason string) {
	if g == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if n > g.used {
		n = g.used
	}
	g.used -= n
	g.released += n
	if reason == "" {
		reason = "released"
	}
	g.reasons[reason] += n
}

// Snapshot returns global retained/peak/release accounting.
func (g *GlobalBudget) Snapshot() BudgetSnapshot {
	if g == nil {
		return BudgetSnapshot{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reasons := make(map[string]int64, len(g.reasons))
	for k, v := range g.reasons {
		reasons[k] = v
	}
	return BudgetSnapshot{Limit: g.limit, Used: g.used, Peak: g.peak, Released: g.released, Rejected: g.rejected, ReleaseReasons: reasons}
}

// TurnBudget is one turn's byte budget, backed by the shared global budget.
type TurnBudget struct {
	mu       sync.Mutex
	limit    int64
	used     int64
	peak     int64
	released int64
	rejected int64
	reasons  map[string]int64
	kinds    map[string]int64
	global   *GlobalBudget
	closed   bool
	managed  bool
	onClose  func()
}

// NewTurnBudget creates a per-turn budget. limit <= 0 means DefaultTurnByteBudget.
func (g *GlobalBudget) NewTurn(limit int64) *TurnBudget {
	if limit <= 0 {
		limit = DefaultTurnByteBudget
	}
	return &TurnBudget{limit: limit, reasons: map[string]int64{}, kinds: map[string]int64{}, global: g}
}

// Reserve requests n bytes for kind. It never blocks. On failure neither the
// turn nor the global budget is charged.
func (b *TurnBudget) Reserve(kind string, n int64) error {
	if b == nil {
		return nil
	}
	if n <= 0 {
		return nil
	}
	if kind == "" {
		kind = "other"
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("turn budget is closed")
	}
	if b.used+n > b.limit {
		b.rejected += n
		b.mu.Unlock()
		return fmt.Errorf("turn byte budget exceeded: need %d, used %d, limit %d", n, b.used, b.limit)
	}
	if !b.global.reserve(n) {
		b.rejected += n
		b.mu.Unlock()
		return fmt.Errorf("global byte budget exceeded: need %d bytes", n)
	}
	b.used += n
	b.kinds[kind] += n
	if b.used > b.peak {
		b.peak = b.used
	}
	b.mu.Unlock()
	return nil
}

// MarkManaged records that a provider retains this budget beyond the HTTP
// response (for example an ACP replay turn kept for its retry grace) and will
// release it when that turn ends. The server then skips its own release.
func (b *TurnBudget) MarkManaged() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.managed = true
	b.mu.Unlock()
}

// SetOnClose registers a callback invoked once after ReleaseAll closes the
// budget. It must not block; the callback is run outside budget locks.
func (b *TurnBudget) SetOnClose(fn func()) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onClose = fn
	closed := b.closed
	b.mu.Unlock()
	if closed && fn != nil {
		fn()
	}
}

// Managed reports whether a provider owns the budget's release.
func (b *TurnBudget) Managed() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.managed
}

// Release returns n bytes previously reserved under kind.
func (b *TurnBudget) Release(kind string, n int64, reason string) {
	if b == nil || n <= 0 {
		return
	}
	b.releaseInternal(kind, n, reason)
}

func (b *TurnBudget) releaseInternal(kind string, n int64, reason string) {
	if kind == "" {
		kind = "other"
	}
	b.mu.Lock()
	if n > b.used {
		n = b.used
	}
	if n <= 0 {
		b.mu.Unlock()
		return
	}
	b.used -= n
	b.released += n
	if b.kinds[kind] >= n {
		b.kinds[kind] -= n
	} else {
		b.kinds[kind] = 0
	}
	if reason == "" {
		reason = "released"
	}
	b.reasons[reason] += n
	b.mu.Unlock()
	b.global.release(n, reason)
}

// ReleaseAll releases every byte retained by this turn and closes it. Further
// reservations fail until a new budget is created.
func (b *TurnBudget) ReleaseAll(reason string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	kinds := make(map[string]int64, len(b.kinds))
	var total int64
	for k, v := range b.kinds {
		if v > 0 {
			kinds[k] = v
			total += v
		}
	}
	onClose := b.onClose
	b.mu.Unlock()
	for k, v := range kinds {
		b.releaseInternal(k, v, reason)
	}
	if onClose != nil {
		onClose()
	}
}

// Snapshot returns this turn's retained, peak and release accounting.
func (b *TurnBudget) Snapshot() BudgetSnapshot {
	if b == nil {
		return BudgetSnapshot{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	snap := BudgetSnapshot{Limit: b.limit, Used: b.used, Peak: b.peak, Released: b.released, Rejected: b.rejected}
	if len(b.kinds) > 0 {
		snap.RetainedByKind = make(map[string]int64, len(b.kinds))
		for k, v := range b.kinds {
			if v > 0 {
				snap.RetainedByKind[k] = v
			}
		}
	}
	if len(b.reasons) > 0 {
		snap.ReleaseReasons = make(map[string]int64, len(b.reasons))
		keys := make([]string, 0, len(b.reasons))
		for k := range b.reasons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			snap.ReleaseReasons[k] = b.reasons[k]
		}
	}
	return snap
}

// ParseByteBudget parses a positive byte count ("67108864", "64MiB", "64MB",
// "1GiB"). Invalid values fall back to def.
func ParseByteBudget(raw string, def int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	upper := strings.ToUpper(raw)
	mult := int64(1)
	for _, suffix := range []struct {
		name string
		mult int64
	}{
		{"GIB", 1 << 30}, {"GB", 1 << 30}, {"G", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"M", 1 << 20},
		{"KIB", 1 << 10}, {"KB", 1 << 10}, {"K", 1 << 10},
		{"B", 1},
	} {
		if trimmed, ok := strings.CutSuffix(upper, suffix.name); ok {
			upper = strings.TrimSpace(trimmed)
			mult = suffix.mult
			break
		}
	}
	n, err := strconv.ParseInt(upper, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	if n > (1<<62)/mult {
		return def
	}
	return n * mult
}

// TurnByteBudgetFromEnv reads NEOSWITCH_TURN_BYTE_BUDGET.
func TurnByteBudgetFromEnv() int64 {
	return ParseByteBudget(os.Getenv(TurnByteBudgetEnv), DefaultTurnByteBudget)
}

// GlobalByteBudgetFromEnv reads NEOSWITCH_GLOBAL_BYTE_BUDGET.
func GlobalByteBudgetFromEnv() int64 {
	return ParseByteBudget(os.Getenv(GlobalByteBudgetEnv), DefaultGlobalByteBudget)
}
