// Package pool 账号池管理
// 实现优先级负载均衡、错误冷却、Token 刷新
package pool

import (
	"kiro-go/config"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"
)

const tokenRefreshSkewSeconds int64 = 120

// AccountPool 账号池
type AccountPool struct {
	mu       sync.RWMutex
	accounts []config.Account // Kiro/OAuth 账号，按权重降序排列（优先级高的在前）
	// passthrough holds the seventh account type (base-url + api-key). These are
	// kept OUT of the weighted Kiro selection above and are only consulted as a
	// fallback tier via GetPassthrough when no Kiro account can serve a request.
	// Sorted by weight descending, same as accounts.
	passthrough   []config.Account
	totalAccounts int
	cooldowns     map[string]time.Time       // 账号冷却时间
	errorCounts   map[string]int             // 连续错误计数
	modelLists    map[string]map[string]bool // accountID → set of modelIDs (from ListAvailableModels)
}

var (
	pool     *AccountPool
	poolOnce sync.Once
)

// GetPool 获取全局账号池单例
func GetPool() *AccountPool {
	poolOnce.Do(func() {
		pool = &AccountPool{
			cooldowns:   make(map[string]time.Time),
			errorCounts: make(map[string]int),
			modelLists:  make(map[string]map[string]bool),
		}
		pool.Reload()
	})
	return pool
}

// Reload rebuilds the account list from config, sorted by weight descending.
// Over-quota accounts are dropped unless either the per-account upstream
// Overages switch (OverageStatus=ENABLED) or the global AllowOverUsage
// setting permits over-quota routing.
func (p *AccountPool) Reload() {
	p.mu.Lock()
	defer p.mu.Unlock()
	enabled := config.GetEnabledAccounts()
	allowOverUsage := config.GetAllowOverUsage()
	var filtered []config.Account
	var passthrough []config.Account
	for _, a := range enabled {
		// Passthrough accounts are a separate fallback tier: they never join the
		// weighted Kiro selection and are not subject to Kiro quota gating.
		if a.IsPassthrough() {
			passthrough = append(passthrough, a)
			continue
		}
		if isQuotaBlocked(a, allowOverUsage) {
			continue
		}
		filtered = append(filtered, a)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return effectiveWeight(filtered[i].Weight) > effectiveWeight(filtered[j].Weight)
	})
	sort.SliceStable(passthrough, func(i, j int) bool {
		return effectiveWeight(passthrough[i].Weight) > effectiveWeight(passthrough[j].Weight)
	})
	p.accounts = filtered
	p.passthrough = passthrough
	p.totalAccounts = len(enabled)
}

// GetNext 获取下一个可用账号
func (p *AccountPool) GetNext() *config.Account {
	return p.GetNextExcluding(nil)
}

// GetNextExcluding 获取下一个可用账号，并跳过指定账号。
// 按权重分层：先尝试最高权重层，层内按消耗均衡的加权随机选择。
// 若整层无可用账号，降级到下一层。
func (p *AccountPool) GetNextExcluding(excluded map[string]bool) *config.Account {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if len(p.accounts) == 0 {
		return nil
	}

	allowOverUsage := config.GetAllowOverUsage()
	now := time.Now()

	// 收集最高可用权重层的所有候选账号
	var candidates []*config.Account
	var tierWeight int

	for i := range p.accounts {
		acc := &p.accounts[i]
		w := effectiveWeight(acc.Weight)

		// 已有候选且进入了更低权重层，停止
		if len(candidates) > 0 && w < tierWeight {
			break
		}

		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok && now.Before(cooldown) {
			continue
		}
		if acc.ExpiresAt > 0 && time.Now().Unix() > acc.ExpiresAt-tokenRefreshSkewSeconds {
			continue
		}
		if isQuotaBlocked(*acc, allowOverUsage) {
			continue
		}

		if len(candidates) == 0 {
			tierWeight = w
		}
		candidates = append(candidates, acc)
	}

	if len(candidates) > 0 {
		return selectByUsage(candidates)
	}

	// 无可用账号，返回冷却时间最短的（排除额度用尽的，除非允许超额）
	var best *config.Account
	var earliest time.Time
	for i := range p.accounts {
		acc := &p.accounts[i]
		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if isQuotaBlocked(*acc, allowOverUsage) {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok {
			if best == nil || cooldown.Before(earliest) {
				best = acc
				earliest = cooldown
			}
		} else {
			return acc
		}
	}
	return best
}

// SetModelList 缓存账号支持的模型集合（由 handler 在刷新后调用）
func (p *AccountPool) SetModelList(accountID string, modelIDs []string) {
	set := make(map[string]bool, len(modelIDs))
	for _, id := range modelIDs {
		set[strings.ToLower(strings.TrimSpace(id))] = true
	}
	p.mu.Lock()
	p.modelLists[accountID] = set
	p.mu.Unlock()
}

// GetModelList 返回该账号缓存的模型 ID 列表（供 admin API 使用）。
// 若尚无缓存则返回空切片。
func (p *AccountPool) GetModelList(accountID string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	set, ok := p.modelLists[accountID]
	if !ok || len(set) == 0 {
		return []string{}
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	return ids
}

// accountHasModel 检查账号是否支持指定模型。
// 若该账号尚无模型列表（冷启动），视为支持所有模型。
func (p *AccountPool) accountHasModel(accountID, model string) bool {
	list, ok := p.modelLists[accountID]
	if !ok || len(list) == 0 {
		return true // 冷启动：列表未就绪，乐观放行
	}
	return list[strings.ToLower(strings.TrimSpace(model))]
}

// GetNextForModel 获取下一个支持指定模型的可用账号。
// model 应为去掉 thinking 后缀的实际模型名。
// 若无账号有该模型列表数据，行为与 GetNext 相同（乐观路由）。
func (p *AccountPool) GetNextForModel(model string) *config.Account {
	return p.GetNextForModelExcluding(model, nil)
}

// GetNextForModelExcluding 获取支持指定模型的可用账号，同权重层内按消耗均衡选择。
func (p *AccountPool) GetNextForModelExcluding(model string, excluded map[string]bool) *config.Account {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if len(p.accounts) == 0 {
		return nil
	}

	allowOverUsage := config.GetAllowOverUsage()
	now := time.Now()

	// 按权重分层收集候选
	var candidates []*config.Account
	var tierWeight int

	for i := range p.accounts {
		acc := &p.accounts[i]
		w := effectiveWeight(acc.Weight)

		if len(candidates) > 0 && w < tierWeight {
			break
		}

		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if !p.accountHasModel(acc.ID, model) {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok && now.Before(cooldown) {
			continue
		}
		if acc.ExpiresAt > 0 && time.Now().Unix() > acc.ExpiresAt-tokenRefreshSkewSeconds {
			continue
		}
		if isQuotaBlocked(*acc, allowOverUsage) {
			continue
		}

		if len(candidates) == 0 {
			tierWeight = w
		}
		candidates = append(candidates, acc)
	}

	if len(candidates) > 0 {
		return selectByUsage(candidates)
	}

	// fallback：找冷却时间最短且支持该模型的账号
	var best *config.Account
	var earliest time.Time
	for i := range p.accounts {
		acc := &p.accounts[i]
		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if !p.accountHasModel(acc.ID, model) {
			continue
		}
		if isQuotaBlocked(*acc, allowOverUsage) {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok {
			if best == nil || cooldown.Before(earliest) {
				best = acc
				earliest = cooldown
			}
		} else {
			return acc
		}
	}
	return best
}

// HasKiroCapacity reports whether the pool holds ANY enabled, non-quota-blocked
// Kiro account at all (ignoring cooldown / near-expiry). Used to decide whether
// a request can be served by the six Kiro account types before falling back to
// the passthrough tier. Cooldown is intentionally ignored: a cooling-down Kiro
// account is still "capacity" that will recover, so we don't want a transient
// cooldown to divert traffic to passthrough.
func (p *AccountPool) HasKiroCapacity() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts) > 0
}

// HasKiroForModel reports whether ANY Kiro account can serve the given model
// (by cached model list), ignoring cooldown / near-expiry. When no account has
// a model list yet (cold start) accountHasModel is optimistic, so this returns
// true and the passthrough fallback stays dormant until Kiro is proven unable.
func (p *AccountPool) HasKiroForModel(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for i := range p.accounts {
		if p.accountHasModel(p.accounts[i].ID, model) {
			return true
		}
	}
	return false
}

// GetPassthrough returns the next available passthrough (fallback) account,
// weight-layered and cooldown-aware, skipping any in excluded. Returns nil when
// no passthrough account is available. Passthrough accounts are model-agnostic
// (the target decides what it serves), so there is no per-model filtering here.
func (p *AccountPool) GetPassthrough(excluded map[string]bool) *config.Account {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if len(p.passthrough) == 0 {
		return nil
	}
	now := time.Now()

	var candidates []*config.Account
	var tierWeight int
	for i := range p.passthrough {
		acc := &p.passthrough[i]
		w := effectiveWeight(acc.Weight)
		if len(candidates) > 0 && w < tierWeight {
			break
		}
		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok && now.Before(cooldown) {
			continue
		}
		if len(candidates) == 0 {
			tierWeight = w
		}
		candidates = append(candidates, acc)
	}
	if len(candidates) > 0 {
		return selectByUsage(candidates)
	}

	// All cooling down (or excluded): fall back to the shortest-cooldown one not
	// excluded, so a single flaky target doesn't hard-block the fallback tier.
	var best *config.Account
	var earliest time.Time
	for i := range p.passthrough {
		acc := &p.passthrough[i]
		if excluded != nil && excluded[acc.ID] {
			continue
		}
		if cooldown, ok := p.cooldowns[acc.ID]; ok {
			if best == nil || cooldown.Before(earliest) {
				best = acc
				earliest = cooldown
			}
		} else {
			return acc
		}
	}
	return best
}

// GetByID 根据 ID 获取账号
func (p *AccountPool) GetByID(id string) *config.Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for i := range p.accounts {
		if p.accounts[i].ID == id {
			return &p.accounts[i]
		}
	}
	for i := range p.passthrough {
		if p.passthrough[i].ID == id {
			return &p.passthrough[i]
		}
	}
	return nil
}

// RecordSuccess 记录请求成功，清除冷却
func (p *AccountPool) RecordSuccess(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cooldowns, id)
	p.errorCounts[id] = 0
}

// RecordError 记录请求错误，设置冷却
func (p *AccountPool) RecordError(id string, isQuotaError bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.errorCounts[id]++

	if isQuotaError {
		// 配额错误，冷却 1 小时
		p.cooldowns[id] = time.Now().Add(time.Hour)
	} else if p.errorCounts[id] >= 3 {
		// 连续 3 次错误，冷却 1 分钟
		p.cooldowns[id] = time.Now().Add(time.Minute)
	}
}

// IsAuthFailure reports whether an error indicates the refresh token / credentials
// have been revoked or invalidated upstream (401, 403 with auth markers, etc.).
// These accounts cannot be recovered automatically and must be re-authenticated.
func IsAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	lower := strings.ToLower(msg)

	// Match HTTP status codes only when they appear as standalone tokens to avoid
	// false positives from arbitrary digits in the error body (e.g. request IDs).
	if hasStatusToken(msg, "401") || hasStatusToken(msg, "403") {
		return true
	}
	if strings.Contains(lower, "bad credentials") ||
		strings.Contains(lower, "invalid_grant") ||
		strings.Contains(lower, "invalid grant") ||
		strings.Contains(lower, "invalid_token") ||
		strings.Contains(lower, "invalid token") ||
		strings.Contains(lower, "token expired") ||
		strings.Contains(lower, "token has expired") ||
		strings.Contains(lower, "unauthorized") {
		return true
	}
	return false
}

// hasStatusToken returns true when status appears in s with non-digit boundaries
// on both sides, so "401" matches "HTTP 401 from ..." but not "request_401abc".
func hasStatusToken(s, status string) bool {
	for {
		idx := strings.Index(s, status)
		if idx < 0 {
			return false
		}
		leftOK := idx == 0 || !isDigit(s[idx-1])
		rightIdx := idx + len(status)
		rightOK := rightIdx >= len(s) || !isDigit(s[rightIdx])
		if leftOK && rightOK {
			return true
		}
		s = s[idx+len(status):]
	}
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// IsSuspensionError reports whether the error indicates the account has been
// temporarily suspended by upstream or has no available Kiro profile.
// Unlike auth failures (revoked credentials), these may be transient, but
// the account should be disabled until an operator re-enables it.
func IsSuspensionError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "temporarily_suspended") ||
		strings.Contains(lower, "temporarily suspended") ||
		strings.Contains(lower, "no available kiro profile")
}

// DisableAccount marks an account as disabled (auth revoked / unrecoverable),
// removes it from the in-memory pool so subsequent requests skip it, and
// persists the change via config.SetAccountBanStatus.
func (p *AccountPool) DisableAccount(id, reason string) {
	if err := config.SetAccountBanStatus(id, "DISABLED", reason); err != nil {
		// best effort — even if persistence fails, drop it from memory
		_ = err
	}
	p.mu.Lock()
	// Long cooldown as a safety net in case Reload races
	p.cooldowns[id] = time.Now().Add(24 * time.Hour)
	p.mu.Unlock()
	p.Reload()
}

// MarkOverLimit marks an account as over usage limit (after a 402 / OVERAGE response).
// With the upstream OverageStatus model, the live status is refreshed via
// FetchOverageStatus from the request handler; here we just cooldown briefly so
// the next attempt picks a different account, then reload.
func (p *AccountPool) MarkOverLimit(id string) {
	p.mu.Lock()
	p.cooldowns[id] = time.Now().Add(time.Hour)
	p.mu.Unlock()
	p.Reload()
}

// UpdateToken 更新账号 Token
func (p *AccountPool) UpdateToken(id, accessToken, refreshToken string, expiresAt int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.accounts {
		if p.accounts[i].ID == id {
			p.accounts[i].AccessToken = accessToken
			if refreshToken != "" {
				p.accounts[i].RefreshToken = refreshToken
			}
			p.accounts[i].ExpiresAt = expiresAt
		}
	}
}

// Count 返回账号总数
func (p *AccountPool) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.totalAccounts > 0 {
		return p.totalAccounts
	}

	seen := make(map[string]bool)
	for _, acc := range p.accounts {
		seen[acc.ID] = true
	}
	return len(seen)
}

// AvailableCount 返回可用账号数
func (p *AccountPool) AvailableCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	count := 0
	seen := make(map[string]bool)
	for _, acc := range p.accounts {
		if seen[acc.ID] {
			continue
		}
		seen[acc.ID] = true
		if cooldown, ok := p.cooldowns[acc.ID]; ok && now.Before(cooldown) {
			continue
		}
		count++
	}
	return count
}

// UpdateStats 更新账号统计
func (p *AccountPool) UpdateStats(id string, tokens int, credits float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var updated bool
	var requestCount, errorCount, totalTokens int
	var totalCredits float64
	var lastUsed int64
	// A given id lives in exactly one of the two slices (accounts XOR
	// passthrough), so scan both; the shared syncMatch closure applies the
	// same update / duplicate-mirroring logic used before the passthrough split.
	syncMatch := func(slice []config.Account, i int) {
		if !updated {
			slice[i].RequestCount++
			slice[i].TotalTokens += tokens
			slice[i].TotalCredits += credits
			slice[i].LastUsed = time.Now().Unix()

			requestCount = slice[i].RequestCount
			errorCount = slice[i].ErrorCount
			totalTokens = slice[i].TotalTokens
			totalCredits = slice[i].TotalCredits
			lastUsed = slice[i].LastUsed
			updated = true
			return
		}
		slice[i].RequestCount = requestCount
		slice[i].ErrorCount = errorCount
		slice[i].TotalTokens = totalTokens
		slice[i].TotalCredits = totalCredits
		slice[i].LastUsed = lastUsed
	}
	for i := range p.accounts {
		if p.accounts[i].ID == id {
			syncMatch(p.accounts, i)
		}
	}
	for i := range p.passthrough {
		if p.passthrough[i].ID == id {
			syncMatch(p.passthrough, i)
		}
	}
	if updated {
		go config.UpdateAccountStats(id, requestCount, errorCount, totalTokens, totalCredits, lastUsed)
	}
}

// GetAllAccounts 获取所有账号副本（含 passthrough 兜底账号）
func (p *AccountPool) GetAllAccounts() []config.Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	result := make([]config.Account, 0, len(p.accounts)+len(p.passthrough))
	result = append(result, p.accounts...)
	result = append(result, p.passthrough...)
	return result
}

func isOverUsageLimit(acc config.Account) bool {
	return acc.UsageLimit > 0 && acc.UsageCurrent >= acc.UsageLimit
}

// isQuotaBlocked reports whether an over-quota account should be skipped:
// the per-account upstream Overages switch (OverageStatus=ENABLED) and the
// global allowOverUsage setting are the two ways to keep it routable.
func isQuotaBlocked(acc config.Account, allowOverUsage bool) bool {
	return isOverUsageLimit(acc) && !isUpstreamOverageEnabled(acc) && !allowOverUsage
}

// isUpstreamOverageEnabled reports whether the upstream Overages switch is ON for this account.
// "ENABLED" → true; anything else (DISABLED, UNKNOWN, empty) → false.
func isUpstreamOverageEnabled(acc config.Account) bool {
	return strings.EqualFold(acc.OverageStatus, "ENABLED")
}

func effectiveWeight(weight int) int {
	if weight < 1 {
		return 1
	}
	return weight
}

// selectByUsage 在候选账号中按消耗均衡的加权随机选择。
// 权重 = (组内最大消耗 - 本账号消耗 + baseline)，消耗越低命中概率越高，
// baseline 保证消耗相近时仍有分散效果而非总选同一个。
func selectByUsage(candidates []*config.Account) *config.Account {
	if len(candidates) == 1 {
		return candidates[0]
	}

	// 找组内最大消耗
	maxUsage := candidates[0].UsageCurrent
	for _, acc := range candidates[1:] {
		if acc.UsageCurrent > maxUsage {
			maxUsage = acc.UsageCurrent
		}
	}

	// baseline: 最大消耗的 20%（最低 1.0），保证差距收敛后仍有随机分散
	baseline := maxUsage * 0.2
	if baseline < 1.0 {
		baseline = 1.0
	}

	// 计算加权随机
	weights := make([]float64, len(candidates))
	var totalWeight float64
	for i, acc := range candidates {
		w := maxUsage - acc.UsageCurrent + baseline
		weights[i] = w
		totalWeight += w
	}

	r := rand.Float64() * totalWeight
	for i, w := range weights {
		r -= w
		if r <= 0 {
			return candidates[i]
		}
	}
	return candidates[len(candidates)-1]
}
