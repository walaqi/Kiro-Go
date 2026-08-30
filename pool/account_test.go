package pool

import (
	"errors"
	"kiro-go/config"
	"path/filepath"
	"testing"
	"time"
)

func TestOverLimitAccountsAreSkippedByDefault(t *testing.T) {
	p := &AccountPool{}
	normal := config.Account{ID: "normal"}
	overLimit := config.Account{ID: "over", UsageCurrent: 10, UsageLimit: 10}

	p.accounts = []config.Account{normal, overLimit}

	for i := 0; i < 5; i++ {
		acc := p.GetNext()
		if acc == nil {
			t.Fatalf("expected an account")
		}
		if acc.ID == "over" {
			t.Fatalf("expected over-limit account to be skipped when upstream OverageStatus is empty")
		}
	}
}

func TestOverLimitAccountsCanBeSelectedWhenUpstreamOverageEnabled(t *testing.T) {
	p := &AccountPool{}
	overLimit := config.Account{
		ID:            "over",
		UsageCurrent:  10,
		UsageLimit:    10,
		OverageStatus: "ENABLED",
	}

	p.accounts = []config.Account{overLimit}

	acc := p.GetNext()
	if acc == nil {
		t.Fatalf("expected upstream-enabled overage account to be selectable")
	}
	if acc.ID != "over" {
		t.Fatalf("expected overage account, got %q", acc.ID)
	}
}

func TestOverLimitAccountsRemainSkippedWhenUpstreamOverageDisabled(t *testing.T) {
	p := &AccountPool{}
	overLimit := config.Account{
		ID:            "over",
		UsageCurrent:  10,
		UsageLimit:    10,
		OverageStatus: "DISABLED",
	}

	p.accounts = []config.Account{overLimit}

	if acc := p.GetNext(); acc != nil {
		t.Fatalf("expected nil when upstream OverageStatus=DISABLED, got %q", acc.ID)
	}
}

func TestGetNextKeepsFiveMinuteTokenAvailable(t *testing.T) {
	p := &AccountPool{}
	account := config.Account{
		ID:          "acct-1",
		AccessToken: "access-token",
		ExpiresAt:   time.Now().Unix() + 300,
	}

	p.accounts = []config.Account{account}

	got := p.GetNext()
	if got == nil {
		t.Fatalf("expected five-minute token to be available")
	}
	if got.ID != account.ID {
		t.Fatalf("expected account %q, got %q", account.ID, got.ID)
	}
}

// ---------------------------------------------------------------------------
// IsAuthFailure
// ---------------------------------------------------------------------------

func TestIsAuthFailureRecognizes401And403(t *testing.T) {
	positives := []string{
		"HTTP 401 from server",
		"received 403 Forbidden",
		"bad credentials",
		"invalid_grant",
		"invalid_token",
		"token expired",
		"token has expired",
		"unauthorized",
	}
	for _, msg := range positives {
		if !IsAuthFailure(errors.New(msg)) {
			t.Errorf("IsAuthFailure(%q) = false, want true", msg)
		}
	}
}

func TestIsAuthFailureIgnoresFalsePositives(t *testing.T) {
	// hasStatusToken only excludes digit boundaries; e.g. "4011" contains "401"
	// but the trailing '1' is a digit so it does NOT match.
	negatives := []string{
		"status code 4011 found", // digit immediately after 401 → not a standalone token
		"error 14013 exceeded",   // digit before and after 401
		"some random error",
		"status 200 OK",
	}
	for _, msg := range negatives {
		if IsAuthFailure(errors.New(msg)) {
			t.Errorf("IsAuthFailure(%q) = true, want false", msg)
		}
	}
}

func TestIsAuthFailureNilError(t *testing.T) {
	if IsAuthFailure(nil) {
		t.Fatal("IsAuthFailure(nil) = true, want false")
	}
}

// ---------------------------------------------------------------------------
// IsSuspensionError
// ---------------------------------------------------------------------------

func TestIsSuspensionErrorDetectsKnownMessages(t *testing.T) {
	positives := []string{
		"account temporarily_suspended",
		"account temporarily suspended",
		"no available kiro profile",
		"No Available Kiro Profile", // case-insensitive
	}
	for _, msg := range positives {
		if !IsSuspensionError(errors.New(msg)) {
			t.Errorf("IsSuspensionError(%q) = false, want true", msg)
		}
	}
}

func TestIsSuspensionErrorIgnoresUnrelatedErrors(t *testing.T) {
	negatives := []string{
		"some other error",
		"unauthorized",
		"429 too many requests",
	}
	for _, msg := range negatives {
		if IsSuspensionError(errors.New(msg)) {
			t.Errorf("IsSuspensionError(%q) = true, want false", msg)
		}
	}
}

func TestIsSuspensionErrorNilError(t *testing.T) {
	if IsSuspensionError(nil) {
		t.Fatal("IsSuspensionError(nil) = true, want false")
	}
}

// ---------------------------------------------------------------------------
// GetNextForModelExcluding
// ---------------------------------------------------------------------------

func newTestPool(accounts ...config.Account) *AccountPool {
	p := &AccountPool{
		cooldowns:   make(map[string]time.Time),
		errorCounts: make(map[string]int),
		modelLists:  make(map[string]map[string]bool),
	}
	p.accounts = accounts
	return p
}

func TestGetNextForModelExcludingSkipsExcludedAccounts(t *testing.T) {
	p := newTestPool(
		config.Account{ID: "a"},
		config.Account{ID: "b"},
	)
	excluded := map[string]bool{"a": true}
	for i := 0; i < 5; i++ {
		acc := p.GetNextForModelExcluding("model", excluded)
		if acc == nil {
			t.Fatal("expected account b, got nil")
		}
		if acc.ID == "a" {
			t.Fatalf("excluded account a was returned on iteration %d", i)
		}
	}
}

func TestGetNextForModelExcludingReturnsNilWhenAllExcluded(t *testing.T) {
	p := newTestPool(config.Account{ID: "only"})
	acc := p.GetNextForModelExcluding("model", map[string]bool{"only": true})
	if acc != nil {
		t.Fatalf("expected nil when only account is excluded, got %q", acc.ID)
	}
}

func TestGetNextForModelExcludingReturnsNilOnEmptyPool(t *testing.T) {
	p := newTestPool()
	acc := p.GetNextForModelExcluding("model", map[string]bool{})
	if acc != nil {
		t.Fatalf("expected nil for empty pool, got %q", acc.ID)
	}
}

// ---------------------------------------------------------------------------
// DisableAccount
// ---------------------------------------------------------------------------

func TestDisableAccountSetsCooldown(t *testing.T) {
	// Initialize a temporary config so SetAccountBanStatus can persist safely.
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	if err := config.Init(cfgFile); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	p := newTestPool()
	p.DisableAccount("test-id", "test reason")

	p.mu.RLock()
	cooldown, ok := p.cooldowns["test-id"]
	p.mu.RUnlock()

	if !ok {
		t.Fatal("expected cooldown to be set after DisableAccount")
	}
	// Safety-net cooldown must be at least 23 hours from now.
	minExpected := time.Now().Add(23 * time.Hour)
	if cooldown.Before(minExpected) {
		t.Fatalf("expected cooldown >= 23h in future, got %v", cooldown)
	}
}

func TestGetNextExcludingSkipsExcludedAccount(t *testing.T) {
	p := &AccountPool{
		accounts: []config.Account{
			{ID: "a", Enabled: true},
			{ID: "b", Enabled: true},
		},
		cooldowns:   make(map[string]time.Time),
		errorCounts: make(map[string]int),
		modelLists:  make(map[string]map[string]bool),
	}

	acc := p.GetNextExcluding(map[string]bool{"a": true})
	if acc == nil || acc.ID != "b" {
		t.Fatalf("expected account b, got %#v", acc)
	}
}

func TestGetNextForModelExcludingSkipsExcludedAccount(t *testing.T) {
	p := &AccountPool{
		accounts: []config.Account{
			{ID: "a", Enabled: true},
			{ID: "b", Enabled: true},
		},
		cooldowns:   make(map[string]time.Time),
		errorCounts: make(map[string]int),
		modelLists:  make(map[string]map[string]bool),
	}
	p.SetModelList("a", []string{"claude-sonnet-4.5"})
	p.SetModelList("b", []string{"claude-sonnet-4.5"})

	acc := p.GetNextForModelExcluding("claude-sonnet-4.5", map[string]bool{"a": true})
	if acc == nil || acc.ID != "b" {
		t.Fatalf("expected account b, got %#v", acc)
	}
}

// ---------------------------------------------------------------------------
// Reload over-usage filtering
// ---------------------------------------------------------------------------

func TestReloadKeepsOverQuotaAccountWhenAllowOverUsage(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	if err := config.Init(cfgFile); err != nil {
		t.Fatalf("config.Init: %v", err)
	}
	if err := config.AddAccount(config.Account{
		ID:           "over",
		Enabled:      true,
		UsageCurrent: 10,
		UsageLimit:   10,
	}); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if err := config.UpdateAllowOverUsage(true); err != nil {
		t.Fatalf("UpdateAllowOverUsage: %v", err)
	}

	p := newTestPool()
	p.Reload()

	if got := p.GetNext(); got == nil || got.ID != "over" {
		t.Fatalf("expected over-quota account to remain routable when allowOverUsage=true, got %#v", got)
	}
}

func TestReloadDropsOverQuotaAccountWhenAllowOverUsageDisabled(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	if err := config.Init(cfgFile); err != nil {
		t.Fatalf("config.Init: %v", err)
	}
	if err := config.AddAccount(config.Account{
		ID:           "over",
		Enabled:      true,
		UsageCurrent: 10,
		UsageLimit:   10,
	}); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}

	p := newTestPool()
	p.Reload()

	if got := p.GetNext(); got != nil {
		t.Fatalf("expected over-quota account to be dropped, got %q", got.ID)
	}
}

// ---------------------------------------------------------------------------
// Usage-balanced selection within same-weight tier
// ---------------------------------------------------------------------------

func TestSelectByUsageFavorsLowerConsumption(t *testing.T) {
	// Account "low" has much lower usage than "high".
	// Over many iterations, "low" should be selected significantly more often.
	low := &config.Account{ID: "low", UsageCurrent: 1000}
	high := &config.Account{ID: "high", UsageCurrent: 9000}
	candidates := []*config.Account{low, high}

	counts := map[string]int{}
	const iterations = 10000
	for i := 0; i < iterations; i++ {
		acc := selectByUsage(candidates)
		counts[acc.ID]++
	}

	// "low" should get the vast majority (expect >70%)
	lowPct := float64(counts["low"]) / float64(iterations)
	if lowPct < 0.65 {
		t.Errorf("expected low-usage account to be selected >65%% of the time, got %.1f%%", lowPct*100)
	}
	// "high" should still get some hits (not zero — randomness)
	if counts["high"] == 0 {
		t.Error("expected high-usage account to be selected at least sometimes")
	}
}

func TestSelectByUsageConvergesToUniform(t *testing.T) {
	// When usage is equal, selection should be roughly uniform.
	a := &config.Account{ID: "a", UsageCurrent: 5000}
	b := &config.Account{ID: "b", UsageCurrent: 5000}
	c := &config.Account{ID: "c", UsageCurrent: 5000}
	candidates := []*config.Account{a, b, c}

	counts := map[string]int{}
	const iterations = 10000
	for i := 0; i < iterations; i++ {
		acc := selectByUsage(candidates)
		counts[acc.ID]++
	}

	// Each should get roughly 33%, allow 20%-46% range
	for _, id := range []string{"a", "b", "c"} {
		pct := float64(counts[id]) / float64(iterations)
		if pct < 0.20 || pct > 0.46 {
			t.Errorf("account %q got %.1f%%, expected roughly 33%%", id, pct*100)
		}
	}
}

func TestSelectByUsageSingleCandidate(t *testing.T) {
	only := &config.Account{ID: "only", UsageCurrent: 500}
	acc := selectByUsage([]*config.Account{only})
	if acc.ID != "only" {
		t.Fatalf("expected 'only', got %q", acc.ID)
	}
}

func TestGetNextSelectsFromSameWeightTier(t *testing.T) {
	// Two accounts with weight=5, one with weight=1.
	// The weight=1 account should never be selected when weight=5 accounts are available.
	p := newTestPool(
		config.Account{ID: "high-a", Weight: 5, UsageCurrent: 100},
		config.Account{ID: "high-b", Weight: 5, UsageCurrent: 200},
		config.Account{ID: "low", Weight: 1, UsageCurrent: 0},
	)

	counts := map[string]int{}
	for i := 0; i < 100; i++ {
		acc := p.GetNext()
		if acc == nil {
			t.Fatal("expected account, got nil")
		}
		counts[acc.ID]++
	}

	if counts["low"] > 0 {
		t.Errorf("lower-weight account should not be selected when higher-weight accounts are available, got %d hits", counts["low"])
	}
	if counts["high-a"] == 0 || counts["high-b"] == 0 {
		t.Errorf("both same-weight accounts should be selected: high-a=%d, high-b=%d", counts["high-a"], counts["high-b"])
	}
}

func TestGetNextFallsBackToLowerTier(t *testing.T) {
	// High-weight account is in cooldown; should fallback to low-weight.
	p := newTestPool(
		config.Account{ID: "high", Weight: 5},
		config.Account{ID: "low", Weight: 1},
	)
	p.cooldowns["high"] = time.Now().Add(time.Hour)

	acc := p.GetNext()
	if acc == nil || acc.ID != "low" {
		t.Fatalf("expected fallback to low-weight account, got %#v", acc)
	}
}

// TestReloadSplitsPassthroughFromKiro verifies the seventh account type
// (base-url + api-key) is kept OUT of the weighted Kiro selection and lives in
// the separate passthrough fallback list instead.
func TestReloadSplitsPassthroughFromKiro(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	if err := config.Init(cfgFile); err != nil {
		t.Fatalf("config.Init: %v", err)
	}
	if err := config.AddAccount(config.Account{ID: "kiro", Enabled: true}); err != nil {
		t.Fatalf("AddAccount kiro: %v", err)
	}
	if err := config.AddAccount(config.Account{
		ID:         "pt",
		Enabled:    true,
		AuthMethod: config.AuthMethodPassthrough,
		BaseURL:    "https://api.example.com",
	}); err != nil {
		t.Fatalf("AddAccount passthrough: %v", err)
	}

	p := newTestPool()
	p.Reload()

	// Kiro selection must never return the passthrough account.
	for i := 0; i < 10; i++ {
		if got := p.GetNext(); got == nil || got.ID != "kiro" {
			t.Fatalf("GetNext should only return the kiro account, got %#v", got)
		}
	}
	// The passthrough account is reachable via the dedicated getter.
	if got := p.GetPassthrough(nil); got == nil || got.ID != "pt" {
		t.Fatalf("GetPassthrough should return the passthrough account, got %#v", got)
	}
}

// TestHasKiroForModelIgnoresPassthrough confirms a deployment whose only enabled
// account is a passthrough reports no Kiro capacity, so the fallback tier
// engages.
func TestHasKiroForModelIgnoresPassthrough(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	if err := config.Init(cfgFile); err != nil {
		t.Fatalf("config.Init: %v", err)
	}
	if err := config.AddAccount(config.Account{
		ID:         "pt",
		Enabled:    true,
		AuthMethod: config.AuthMethodPassthrough,
		BaseURL:    "https://api.example.com",
	}); err != nil {
		t.Fatalf("AddAccount passthrough: %v", err)
	}

	p := newTestPool()
	p.Reload()

	if p.HasKiroForModel("claude-sonnet-4.5") {
		t.Fatal("HasKiroForModel should be false when only a passthrough account exists")
	}
	if got := p.GetPassthrough(nil); got == nil || got.ID != "pt" {
		t.Fatalf("expected passthrough account, got %#v", got)
	}
}

// TestGetPassthroughRespectsCooldownAndExclusion verifies the fallback selector
// skips excluded and cooling-down accounts, then falls back to the
// shortest-cooldown one when all are cooling.
func TestGetPassthroughRespectsCooldownAndExclusion(t *testing.T) {
	p := newTestPool()
	p.passthrough = []config.Account{
		{ID: "a", Weight: 1, AuthMethod: config.AuthMethodPassthrough},
		{ID: "b", Weight: 1, AuthMethod: config.AuthMethodPassthrough},
	}

	// Exclude a → must pick b.
	if got := p.GetPassthrough(map[string]bool{"a": true}); got == nil || got.ID != "b" {
		t.Fatalf("expected b when a excluded, got %#v", got)
	}

	// Both cooling down → shortest cooldown wins (a sooner than b).
	p.cooldowns["a"] = time.Now().Add(time.Minute)
	p.cooldowns["b"] = time.Now().Add(time.Hour)
	if got := p.GetPassthrough(nil); got == nil || got.ID != "a" {
		t.Fatalf("expected shortest-cooldown account a, got %#v", got)
	}
}
