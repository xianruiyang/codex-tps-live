package codextps

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Codex credit rates, checked 2026-12-12 for GPT-6.3 Astra.
// Included-plan capacity is inferred from observed quota movement, not a claim
// that OpenAI denominates a subscription's allowance in purchased credits.
type liveQuotaModelRate struct {
	Model     string  `json:"model"`
	Input     float64 `json:"input"`
	Cached    float64 `json:"cached"`
	Output    float64 `json:"output"`
	Ultrafast bool    `json:"supports_ultrafast"`
}

var liveQuotaModelRates = []liveQuotaModelRate{
	{Model: "gpt-6.3-astra", Input: 200, Cached: 10, Output: 1000},
	{Model: "gpt-6.2-astra", Input: 200, Cached: 10, Output: 1000, Ultrafast: true},
	{Model: "gpt-6.2-sol", Input: 50, Cached: 2.5, Output: 250, Ultrafast: true},
	{Model: "gpt-6-astra", Input: 250, Cached: 25, Output: 1250, Ultrafast: true},
	{Model: "gpt-6.1-sol", Input: 50, Cached: 2.5, Output: 250, Ultrafast: true},
	{Model: "gpt-6.1-terra", Input: 25, Cached: 1.25, Output: 125},
	{Model: "gpt-6-sol", Input: 50, Cached: 5, Output: 250},
	{Model: "gpt-6-luna", Input: 2.5, Cached: .25, Output: 12.5},
	{Model: "gpt-5.6-sol", Input: 100, Cached: 10, Output: 500},
	{Model: "gpt-5.6-terra", Input: 50, Cached: 5, Output: 300},
	{Model: "gpt-5.6-luna", Input: 5, Cached: .5, Output: 30},
	{Model: "daybreak-blue", Input: 100, Cached: 10, Output: 500},
	{Model: "daybreak-red", Input: 312.5, Cached: 31.25, Output: 1875},
	{Model: "gpt-rosalind-research", Input: 125, Cached: 12.5, Output: 625},
}

// The official promotion ends at midnight March 1 Pacific time (UTC−08:00).
var quota62UltrafastPromoEnd = time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)

var quotaBusinessFastPromoEnd = time.Date(2027, time.January, 1, 8, 0, 0, 0, time.UTC)

type liveQuotaPoint struct {
	At               time.Time `json:"at"`
	UsedPercent      float64   `json:"used_percent"`
	RemainingPercent float64   `json:"remaining_percent"`
	ResetsAt         int64     `json:"resets_at"`
	Segment          int       `json:"segment"`
	WindowMinutes    int64     `json:"window_minutes"`
	Balance          *float64  `json:"credits_balance,omitempty"`
	Expired          bool      `json:"expired"`
	PlanType         string    `json:"plan_type,omitempty"`
	Stale            bool      `json:"stale,omitempty"`
}

type liveQuotaSeries struct {
	ID            string           `json:"id"`
	Bucket        string           `json:"bucket"`
	LimitName     string           `json:"limit_name"`
	Window        string           `json:"window"`
	WindowMinutes int64            `json:"window_minutes"`
	PlanType      string           `json:"plan_type"`
	Points        []liveQuotaPoint `json:"points"`
}

type liveQuotaRules struct {
	AsOf          string               `json:"as_of"`
	Sources       []map[string]string  `json:"sources"`
	Models        []liveQuotaModelRate `json:"models"`
	Basis         string               `json:"basis"`
	Fast          float64              `json:"fast_multiplier"`
	Ultra         float64              `json:"ultra_multiplier"`
	Context       string               `json:"context_policy"`
	ContextNote   string               `json:"context_note"`
	TierFallbacks []liveTierFallback   `json:"tier_fallbacks,omitempty"`
}

type liveQuotaModelCost struct {
	Model         string  `json:"model"`
	Tier          string  `json:"service_tier"`
	Responses     int     `json:"responses"`
	Input         int64   `json:"input"`
	Cached        int64   `json:"cached"`
	Output        int64   `json:"output"`
	Credits       float64 `json:"credits"`
	LongContext   int     `json:"long_context_responses"`
	Unpriced      int     `json:"unpriced"`
	TierFallbacks int     `json:"tier_fallback_responses,omitempty"`
}

type liveQuotaTarget struct {
	Model           string       `json:"model"`
	Tier            string       `json:"tier"`
	Multiplier      *float64     `json:"speed_multiplier,omitempty"`
	AllowanceWeight *float64     `json:"allowance_weight,omitempty"`
	TokensFull      *float64     `json:"total_tokens_full"`
	TokensRemain    *float64     `json:"total_tokens_remaining"`
	MixedRate       *float64     `json:"credits_per_million_mixed_tokens"`
	Mix             liveQuotaMix `json:"mix"`
	LongContext     bool         `json:"long_context"`
}

type liveQuotaMix struct {
	Model          string    `json:"model"`
	Source         string    `json:"source"`
	Responses      int       `json:"responses"`
	MinResponses   int       `json:"min_responses"`
	Sufficient     bool      `json:"sufficient"`
	Fallback       bool      `json:"fallback"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	NonCached      int64     `json:"non_cached"`
	Cached         int64     `json:"cached"`
	Output         int64     `json:"output"`
	Total          int64     `json:"total"`
	NonCachedRatio float64   `json:"non_cached_ratio"`
	CachedRatio    float64   `json:"cached_ratio"`
	OutputRatio    float64   `json:"output_ratio"`
	LongContext    int       `json:"long_context_responses"`
}

type liveQuotaEstimate struct {
	Status        string               `json:"status"`
	Full          *float64             `json:"full_credits"`
	FullLow       *float64             `json:"full_low"`
	FullHigh      *float64             `json:"full_high"`
	Used          *float64             `json:"used_credits"`
	Remaining     *float64             `json:"remaining_credits"`
	From          time.Time            `json:"from"`
	To            time.Time            `json:"to"`
	DeltaPercent  float64              `json:"delta_percent"`
	Credits       float64              `json:"credits"`
	Priced        int                  `json:"priced_responses"`
	Unpriced      int                  `json:"unpriced_responses"`
	UnknownTier   int                  `json:"unknown_tier_responses"`
	TierFallbacks int                  `json:"tier_fallback_responses,omitempty"`
	LongContext   int                  `json:"long_context_responses"`
	Intervals     int                  `json:"intervals"`
	Notes         []string             `json:"notes"`
	Models        []liveQuotaModelCost `json:"model_breakdown"`
	Target        liveQuotaTarget      `json:"target"`
}

type liveQuotaChange struct {
	At           time.Time `json:"at"`
	FromPercent  float64   `json:"from_percent"`
	ToPercent    float64   `json:"to_percent"`
	DeltaPercent float64   `json:"delta_percent"`
	Credits      float64   `json:"credits"`
	Full         *float64  `json:"full_credits"`
	Priced       int       `json:"priced_responses"`
	Unpriced     int       `json:"unpriced_responses"`
	Segment      int       `json:"segment"`
	Excluded     bool      `json:"excluded_from_calibration,omitempty"`
}

type liveQuotaData struct {
	From            time.Time                 `json:"from"`
	To              time.Time                 `json:"to"`
	RecordFrom      time.Time                 `json:"record_from"`
	RecordTo        time.Time                 `json:"record_to"`
	UpdatedAt       time.Time                 `json:"updated_at"`
	PendingFiles    int                       `json:"pending_files"`
	Files           int                       `json:"files"`
	HistoryPath     string                    `json:"history_path"`
	HistoryError    string                    `json:"history_error"`
	Series          []liveQuotaSeries         `json:"series"`
	Selected        string                    `json:"selected_series"`
	Latest          *liveQuotaPoint           `json:"latest"`
	Rules           liveQuotaRules            `json:"rules"`
	Estimate        liveQuotaEstimate         `json:"estimate"`
	Changes         []liveQuotaChange         `json:"changes"`
	Forecast        *liveQuotaForecast        `json:"forecast,omitempty"`
	CapacityHistory *liveQuotaCapacityHistory `json:"capacity_history,omitempty"`
}

func quotaRate(model string) (liveQuotaModelRate, bool) {
	for _, rate := range liveQuotaModelRates {
		if model == rate.Model || (strings.HasPrefix(model, rate.Model+"-20") && len(model) == len(rate.Model)+11) {
			return rate, true
		}
	}
	return liveQuotaModelRate{}, false
}

func quotaSpeedMultiplier(rate liveQuotaModelRate, tier string, rules liveQuotaRules, at time.Time, plan string) (float64, bool) {
	is62 := rate.Model == "gpt-6.2-astra" || rate.Model == "gpt-6.2-sol"
	switch normalizeServiceTier(tier) {
	case "default":
		return 1, true
	case "fast", "priority":
		if rate.Model == "gpt-6.3-astra" && (plan == "business" || plan == "team") && !at.IsZero() && at.Before(quotaBusinessFastPromoEnd) {
			return 1, true
		}
		if is62 || rate.Model == "gpt-6.3-astra" {
			return 2, true
		}
		return rules.Fast, true
	case "ultrafast":
		if !rate.Ultrafast {
			return 0, false
		}
		if !is62 {
			return rules.Ultra, true
		}
		if rules.Basis == "credits" {
			if at.IsZero() {
				return 0, false
			}
			if at.Before(quota62UltrafastPromoEnd) {
				return 3, true
			}
		}
		return 6, true
	default:
		return 0, false
	}
}

func quotaAllowanceWeight(rate liveQuotaModelRate, rules liveQuotaRules, plan string) (float64, bool) {
	if rate.Model != "gpt-6.3-astra" || rules.Basis != "included" {
		return 1, true
	}
	// The published allowance comparison gives an approximate workload ratio,
	// not an exact per-token debit schedule. Use it only on the named plans.
	switch plan {
	case "plus", "pro", "prolite", "business", "team":
		return 1.0 / 3, true
	default:
		return 0, false
	}
}

func quotaCost(u liveQuotaUsage, rules liveQuotaRules, at time.Time) (cost float64, priced, long bool) {
	long = u.Tokens.Input > 272000
	rate, ok := quotaRate(u.Model)
	if !ok || u.Tokens.Input < 0 || u.Tokens.Output < 0 || u.Tokens.Cached < 0 || u.Tokens.Cached > u.Tokens.Input {
		return 0, false, long
	}
	plan := strings.ToLower(strings.TrimSpace(u.planType))
	multiplier, ok := quotaSpeedMultiplier(rate, u.ServiceTier, rules, at, plan)
	if !ok {
		return 0, false, long
	}
	weight, ok := quotaAllowanceWeight(rate, rules, plan)
	if !ok {
		return 0, false, long
	}
	inputMultiplier, outputMultiplier := 1.0, 1.0
	if long && rules.Context == "api_assumption" {
		// This optional scenario is API guidance, not a confirmed Codex credit rule.
		inputMultiplier, outputMultiplier = 2, 1.5
	}
	cost = (float64(u.Tokens.Input-u.Tokens.Cached)*rate.Input*inputMultiplier + float64(u.Tokens.Cached)*rate.Cached*inputMultiplier + float64(u.Tokens.Output)*rate.Output*outputMultiplier) * multiplier * weight / 1e6
	return cost, true, long
}

func quotaRules(r *http.Request) liveQuotaRules {
	rules := liveQuotaRules{AsOf: "2026-12-12", Basis: "included", Fast: 2.5, Ultra: 8, Context: "standard", Models: liveQuotaModelRates,
		ContextNote: "完整上下文输入逐次计入，缓存输入按独立积分价；Codex 未明确公布长上下文额外倍率。当前按标准积分表校准等效容量。",
		Sources: []map[string]string{
			{"title": "Codex 积分表与额度说明", "url": "https://learn.chatgpt.com/docs/pricing"},
			{"title": "Codex Fast / Ultrafast 倍率", "url": "https://learn.chatgpt.com/docs/agent-configuration/speed"},
			{"title": "GPT-6.3 Astra 订阅用量对比", "url": "https://help.openai.com/en/articles/20001275-chatgpt-work-and-codex"},
			{"title": "API 长上下文规则（仅供情景假设）", "url": "https://developers.openai.com/api/docs/pricing"},
		}}
	if r != nil && r.URL.Query().Get("basis") == "credits" {
		rules.Basis, rules.Fast, rules.Ultra = "credits", 2, 6
	}
	if r != nil && r.URL.Query().Get("context") == "api_assumption" {
		rules.Context = "api_assumption"
		rules.ContextNote = "情景假设：单次输入 >272,000 token 时，整次请求输入/缓存 2×、输出 1.5×，再叠加速度倍率。此规则来自 API，未获 Codex 订阅积分口径确认。"
	}
	return rules
}

func newQuotaTarget(r *http.Request, rules liveQuotaRules, asOf time.Time) liveQuotaTarget {
	model, tier := r.URL.Query().Get("model"), r.URL.Query().Get("tier")
	if model == "" {
		model = "gpt-6.1-sol"
	}
	if tier == "" {
		tier = "default"
	}
	target := liveQuotaTarget{Model: model, Tier: tier, Mix: liveQuotaMix{Source: "insufficient", MinResponses: 10}}
	if rate, ok := quotaRate(model); ok {
		if multiplier, priced := quotaSpeedMultiplier(rate, tier, rules, asOf, ""); priced {
			target.Multiplier = quotaPointer(multiplier)
		}
	}
	return target
}

func quotaPointer(n float64) *float64 { return &n }

func quotaTargetMix(target liveQuotaTarget, records []liveQuotaRecord, bucket string, rules liveQuotaRules, asOf time.Time, plan string) liveQuotaTarget {
	// Choose the target's observed workload after ten responses. Until then,
	// prefer whichever of Astra and Sol has more actual records in this range.
	// A small sample remains visible as provisional; never invent a fixed mix.
	targetModel := target.Model
	if rate, ok := quotaRate(targetModel); ok {
		targetModel = rate.Model
		plan = strings.ToLower(strings.TrimSpace(plan))
		if multiplier, priced := quotaSpeedMultiplier(rate, target.Tier, rules, asOf, plan); priced {
			target.Multiplier = quotaPointer(multiplier)
		}
		if weight, priced := quotaAllowanceWeight(rate, rules, plan); priced && weight != 1 {
			target.AllowanceWeight = quotaPointer(weight)
		}
	}
	byModel := map[string][]liveQuotaRecord{}
	for _, record := range records {
		if record.Bucket != bucket || record.Usage == nil {
			continue
		}
		u := record.Usage
		t := u.Tokens
		if t.Input < 0 || t.Output < 0 || t.Cached < 0 || t.Cached > t.Input || (t.Input == 0 && t.Output == 0) {
			continue
		}
		model := u.Model
		if rate, ok := quotaRate(model); ok {
			model = rate.Model
		}
		if model == targetModel || model == "gpt-6-astra" || model == "gpt-6.1-sol" {
			byModel[model] = append(byModel[model], record)
		}
	}
	model := targetModel
	if len(byModel[model]) < target.Mix.MinResponses {
		reference := "gpt-6-astra"
		if len(byModel["gpt-6.1-sol"]) > len(byModel[reference]) {
			reference = "gpt-6.1-sol"
		}
		if len(byModel[reference]) > 0 {
			model = reference
		}
	}
	samples := byModel[model]
	if len(samples) == 0 {
		return target
	}
	mix := liveQuotaMix{Model: model, Source: "target", Responses: len(samples), MinResponses: target.Mix.MinResponses,
		Sufficient: len(samples) >= target.Mix.MinResponses, Fallback: model != targetModel, From: samples[0].At, To: samples[len(samples)-1].At}
	if mix.Fallback {
		mix.Source = "fallback"
	}
	cost, valid := 0.0, true
	for _, record := range samples {
		t := record.Usage.Tokens
		mix.NonCached += t.Input - t.Cached
		mix.Cached += t.Cached
		mix.Output += t.Output
		// Reprice each real request, preserving its cache split and context
		// length. Applying a long-context rule to an average would be wrong.
		// The sample supplies token proportions. The selected range end supplies
		// the rate for the target capacity estimate, including any promotions.
		pricedCost, priced, long := quotaCost(liveQuotaUsage{Model: target.Model, ServiceTier: target.Tier, Tokens: t, planType: plan}, rules, asOf)
		cost += pricedCost
		valid = valid && priced
		if long {
			mix.LongContext++
		}
	}
	mix.Total = mix.NonCached + mix.Cached + mix.Output
	mix.NonCachedRatio = float64(mix.NonCached) / float64(mix.Total)
	mix.CachedRatio = float64(mix.Cached) / float64(mix.Total)
	mix.OutputRatio = float64(mix.Output) / float64(mix.Total)
	target.Mix, target.LongContext = mix, mix.LongContext > 0
	if valid && cost > 0 {
		target.MixedRate = quotaPointer(cost * 1e6 / float64(mix.Total))
	}
	return target
}

func quotaWindowChanged(a, b liveQuotaPoint) bool {
	return a.WindowMinutes != b.WindowMinutes ||
		(a.PlanType != "" && b.PlanType != "" && a.PlanType != b.PlanType) ||
		(a.ResetsAt > 0) != (b.ResetsAt > 0) ||
		(a.ResetsAt > 0 && b.ResetsAt > 0 && math.Abs(float64(a.ResetsAt-b.ResetsAt)) > 120)
}

func quotaShortRollback(points []liveQuotaPoint, index int, accepted liveQuotaPoint) bool {
	current := points[index]
	if current.UsedPercent >= accepted.UsedPercent {
		return false
	}
	if quotaWindowChanged(accepted, current) {
		// An isolated rollback can also carry a slightly different reset timestamp.
		// Preserve zero usage and reports near or after the scheduled reset,
		// even when an old-window snapshot follows immediately.
		const resetDrift = 5 * time.Minute
		if index+1 >= len(points) || accepted.ResetsAt <= 0 || current.ResetsAt <= 0 ||
			current.UsedPercent <= 0 || !current.At.Before(time.Unix(accepted.ResetsAt, 0).Add(-resetDrift)) ||
			!current.At.Before(time.Unix(current.ResetsAt, 0).Add(-resetDrift)) ||
			math.Abs(float64(current.ResetsAt-accepted.ResetsAt)) > resetDrift.Seconds() ||
			current.WindowMinutes != accepted.WindowMinutes ||
			(current.PlanType != "" && accepted.PlanType != "" && current.PlanType != accepted.PlanType) ||
			current.At.Sub(accepted.At) > 2*time.Minute {
			return false
		}
		next := points[index+1]
		return next.At.Sub(current.At) <= 2*time.Minute &&
			!quotaWindowChanged(accepted, next) && next.UsedPercent >= accepted.UsedPercent
	}
	// Concurrent sessions may report older snapshots more than one point behind.
	// A quiet period before the rollback says nothing about how long it lasts.
	// Accept a promptly corrected report even when the last good report is older.
	// Keep sparse recovery for bursts starting near the accepted report, but do
	// not merge sustained lower usage or cross a quota window/continuity boundary.
	nearAccepted := current.At.Sub(accepted.At) <= 2*time.Minute
	for _, next := range points[index+1:] {
		if next.At.Sub(accepted.At) > 6*time.Hour || quotaWindowChanged(accepted, next) {
			break
		}
		if next.UsedPercent >= accepted.UsedPercent {
			return nearAccepted || next.At.Sub(current.At) <= 2*time.Minute
		}
		if next.At.Sub(current.At) > 2*time.Minute {
			return false
		}
	}
	return false
}

func quotaRecordRange(r *http.Request, from, to time.Time) (time.Time, time.Time, error) {
	query := r.URL.Query()
	if !query.Has("record_from") && !query.Has("record_to") {
		return from, to, nil
	}
	start, startErr := time.Parse(time.RFC3339Nano, query.Get("record_from"))
	end, endErr := time.Parse(time.RFC3339Nano, query.Get("record_to"))
	if startErr != nil || endErr != nil || !start.Before(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("记录范围需要有效的起止时间，且开始时间必须早于结束时间")
	}
	return start, end, nil
}

// Build quota segments through a single as-of time. Later reports can confirm
// a stale rollback, so a longer chart must not change an earlier estimate.
func quotaSeriesByWindow(records []liveQuotaRecord, now time.Time) map[string]*liveQuotaSeries {
	groups := map[string]*liveQuotaSeries{}
	for _, record := range records {
		for name, window := range map[string]*liveQuotaWindow{"primary": record.Primary, "secondary": record.Secondary} {
			if window == nil {
				continue
			}
			id := record.Bucket + "/" + name
			g := groups[id]
			if g == nil {
				g = &liveQuotaSeries{ID: id, Bucket: record.Bucket, Window: name, LimitName: record.LimitName, PlanType: record.PlanType, Points: []liveQuotaPoint{}}
				groups[id] = g
			}
			g.WindowMinutes, g.PlanType = window.WindowMinutes, record.PlanType
			g.Points = append(g.Points, liveQuotaPoint{At: record.At, UsedPercent: window.UsedPercent, RemainingPercent: max(0, 100-window.UsedPercent), ResetsAt: window.ResetsAt, WindowMinutes: window.WindowMinutes, PlanType: record.PlanType, Balance: record.Balance, Expired: window.ResetsAt > 0 && window.ResetsAt <= now.Unix()})
		}
	}
	for _, g := range groups {
		sort.SliceStable(g.Points, func(i, j int) bool {
			if g.Points[i].At.Equal(g.Points[j].At) {
				return g.Points[i].UsedPercent < g.Points[j].UsedPercent
			}
			return g.Points[i].At.Before(g.Points[j].At)
		})
		classifyQuotaPoints(g.Points)
	}
	return groups
}

func classifyQuotaPoints(points []liveQuotaPoint) {
	if len(points) == 0 {
		return
	}
	segment := 1
	accepted := points[0]
	for i := range points {
		points[i].Stale = false
		if i > 0 {
			current := points[i]
			if quotaShortRollback(points, i, accepted) {
				points[i].Stale, points[i].Segment = true, segment
				continue
			}
			if current.UsedPercent < accepted.UsedPercent || quotaWindowChanged(accepted, current) || current.At.Sub(accepted.At) > 6*time.Hour {
				segment++
			}
		}
		points[i].Segment = segment
		accepted = points[i]
	}
}

func (m *liveMonitor) withTierFallbacks(rules liveQuotaRules) liveQuotaRules {
	if m.quota != nil {
		rules.TierFallbacks = m.quota.tierFallbacks
	}
	return rules
}

func (m *liveMonitor) quotaData(r *http.Request, from, to, recordFrom, recordTo time.Time) liveQuotaData {
	m.mu.Lock()
	query := r.URL.Query()
	view := query.Get("view")
	if view == "" {
		view = "default"
	}
	if m.trendViews == nil {
		m.trendViews = map[string]liveTrendRequest{}
	}
	includeHistory := query.Has("record_from")
	lookback := to.Sub(from)
	earliest := from
	if includeHistory && recordFrom.Add(-lookback).Before(earliest) {
		earliest = recordFrom.Add(-lookback)
	}
	now := time.Now()
	m.trendViews["quota/"+view] = liveTrendRequest{from: earliest, seen: now}
	m.updateTrendScope(now)
	rules := m.withTierFallbacks(quotaRules(r))
	data := liveQuotaData{
		From: from, To: to, RecordFrom: recordFrom, RecordTo: recordTo,
		UpdatedAt: m.updated, Files: len(m.files), Series: []liveQuotaSeries{}, Rules: rules,
		Changes:  []liveQuotaChange{},
		Estimate: liveQuotaEstimate{Status: "insufficient", Notes: []string{}, Models: []liveQuotaModelCost{}, Target: newQuotaTarget(r, rules, to)},
	}
	calcPending := 0
	if m.discovered.IsZero() {
		data.PendingFiles, calcPending = 1, 1
	}
	for _, f := range m.files {
		f.requestSince(m.trendSince)
		inProgress := !f.initialized || f.offset < f.size
		if inProgress || f.rangeMissing(earliest) {
			data.PendingFiles++
		}
		if inProgress || f.rangeMissing(from) {
			calcPending++
		}
	}
	if m.quota == nil {
		data.HistoryError = "额度记录尚未初始化"
		m.mu.Unlock()
		return data
	}
	data.HistoryPath, data.HistoryError = m.quota.path, m.quota.errorText
	if m.quota.tierRuleError != "" {
		data.HistoryError = strings.TrimSpace(data.HistoryError + " " + m.quota.tierRuleError)
	}
	latestEnd := to
	if includeHistory && recordTo.After(latestEnd) {
		latestEnd = recordTo
	}
	records := make([]liveQuotaRecord, 0, len(m.quota.records))
	for _, record := range m.quota.records {
		if !record.At.After(latestEnd) {
			if record.Usage != nil {
				usage := *record.Usage
				usage.ServiceTier, usage.ServiceTierSource = effectiveServiceTier(usage.Model, usage.ServiceTier, usage.ServiceTierSource, record.At, rules.TierFallbacks)
				record.Usage = &usage
			}
			records = append(records, record)
		}
	}
	// History renders from this snapshot without blocking log ingestion.
	m.mu.Unlock()
	sort.Slice(records, func(i, j int) bool {
		if records[i].At.Equal(records[j].At) {
			return records[i].ID < records[j].ID
		}
		return records[i].At.Before(records[j].At)
	})
	calcEnd := sort.Search(len(records), func(i int) bool { return records[i].At.After(to) })
	calcGroups := quotaSeriesByWindow(records[:calcEnd], now)
	for _, g := range calcGroups {
		data.Series = append(data.Series, *g)
	}
	sort.Slice(data.Series, func(i, j int) bool { return data.Series[i].ID < data.Series[j].ID })
	bucket, window := query.Get("bucket"), query.Get("window")
	if window != "secondary" {
		window = "primary"
	}
	knownBucket := false
	for _, series := range data.Series {
		if series.Bucket == bucket {
			knownBucket = true
		}
	}
	if !knownBucket && len(data.Series) > 0 {
		bucket = data.Series[0].Bucket
	}
	selected := bucket + "/" + window
	data.Selected = selected
	if group := calcGroups[selected]; group != nil {
		last := group.Points[len(group.Points)-1]
		data.Latest = &last
		forecast := forecastQuota(group, r, from, to, calcPending)
		data.Forecast = &forecast
		calcStart := sort.Search(calcEnd, func(i int) bool { return !records[i].At.Before(from) })
		calcRecords := records[calcStart:calcEnd]
		target := quotaTargetMix(data.Estimate.Target, calcRecords, group.Bucket, data.Rules, to, last.PlanType)
		estimate, changes := estimateQuota(group, calcRecords, data.Rules, target, from, calcPending)
		data.Estimate = estimate
		for i := len(changes) - 1; i >= 0; i-- {
			if !changes[i].At.Before(from) {
				data.Changes = append(data.Changes, changes[i])
			}
		}
	}
	if includeHistory {
		recordEnd := sort.Search(len(records), func(i int) bool { return records[i].At.After(recordTo) })
		recordGroups := calcGroups
		if recordEnd != calcEnd {
			recordGroups = quotaSeriesByWindow(records[:recordEnd], now)
		}
		history := rollingQuotaCapacity(r.Context(), recordGroups[selected], records[:recordEnd], rules, recordFrom, minTime(recordTo, now), lookback)
		data.CapacityHistory = &history
	}
	for i := range data.Series {
		// Keep both ends of each plateau, without returning thousands of identical points.
		points := data.Series[i].Points
		start := sort.Search(len(points), func(j int) bool { return !points[j].At.Before(from) })
		points = points[start:]
		compact := make([]liveQuotaPoint, 0, len(points))
		for j, point := range points {
			if j > 0 && j+1 < len(points) && !point.Stale && !points[j-1].Stale && !points[j+1].Stale && point.Segment == points[j-1].Segment && point.Segment == points[j+1].Segment && point.UsedPercent == points[j-1].UsedPercent && point.UsedPercent == points[j+1].UsedPercent {
				continue
			}
			compact = append(compact, point)
		}
		data.Series[i].Points = compact
	}
	return data
}

func quotaUsageBetween(records []liveQuotaRecord, bucket string, from, to time.Time, rules liveQuotaRules) (float64, int, int, int, int, []liveQuotaModelCost) {
	var credits float64
	priced, unpriced, unknown, longCount := 0, 0, 0, 0
	groups := map[string]*liveQuotaModelCost{}
	start := sort.Search(len(records), func(i int) bool { return records[i].At.After(from) })
	for _, record := range records[start:] {
		if record.At.After(to) {
			break
		}
		if record.Usage == nil || (record.Bucket != bucket && record.Bucket != "unidentified") {
			continue
		}
		u := *record.Usage
		u.planType = record.PlanType
		cost, ok, long := quotaCost(u, rules, record.At)
		if record.Bucket != bucket {
			ok = false
		}
		key := u.Model + "/" + u.ServiceTier
		group := groups[key]
		if group == nil {
			group = &liveQuotaModelCost{Model: u.Model, Tier: u.ServiceTier}
			groups[key] = group
		}
		group.Responses++
		group.Input += u.Tokens.Input
		group.Cached += u.Tokens.Cached
		group.Output += u.Tokens.Output
		if long {
			longCount++
			group.LongContext++
		}
		if normalizeServiceTier(u.ServiceTier) == "" || u.ServiceTier == "unknow" {
			unknown++
		}
		if ok {
			credits += cost
			group.Credits += cost
			if u.ServiceTierSource == "fallback_estimate" {
				group.TierFallbacks++
			}
			priced++
		} else {
			unpriced++
			group.Unpriced++
		}
	}
	models := make([]liveQuotaModelCost, 0, len(groups))
	for _, group := range groups {
		models = append(models, *group)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Credits == models[j].Credits {
			return models[i].Model+models[i].Tier < models[j].Model+models[j].Tier
		}
		return models[i].Credits > models[j].Credits
	})
	return credits, priced, unpriced, unknown, longCount, models
}

func forEachQuotaChange(points []liveQuotaPoint, from time.Time, visit func(anchor, point liveQuotaPoint, excluded bool)) (baselineReady bool, staleCount int) {
	anchor := points[0]
	for _, point := range points[1:] {
		if point.Stale {
			staleCount++
			continue
		}
		if point.Segment != anchor.Segment {
			anchor = point
			baselineReady = false
			continue
		}
		if point.UsedPercent <= anchor.UsedPercent {
			continue
		}
		if anchor.At.Before(from) {
			// Earlier points preserve the segment baseline, but contribute no usage.
			anchor, baselineReady = point, true
			continue
		}
		// A segment's first observed rise establishes a baseline. The time
		// before that rise may contain only part of the observed consumption.
		visit(anchor, point, !baselineReady)
		anchor, baselineReady = point, true
	}
	return baselineReady, staleCount
}

func quotaCalibrationCompatible(point, latest liveQuotaPoint) bool {
	return point.WindowMinutes == latest.WindowMinutes &&
		(point.PlanType == "" || latest.PlanType == "" || point.PlanType == latest.PlanType)
}

func estimateQuota(group *liveQuotaSeries, records []liveQuotaRecord, rules liveQuotaRules, target liveQuotaTarget, from time.Time, pending int) (liveQuotaEstimate, []liveQuotaChange) {
	e := liveQuotaEstimate{Status: "insufficient", Target: target, Notes: []string{}, Models: []liveQuotaModelCost{}}
	changes := []liveQuotaChange{}
	points := group.Points
	latest := points[len(points)-1]
	models := map[string]liveQuotaModelCost{}
	calibrationRuns, lastCalibrationSegment := 0, -1
	baselineReady, staleCount := forEachQuotaChange(points, from, func(anchor, point liveQuotaPoint, excluded bool) {
		cost, priced, unpriced, unknown, longCount, breakdown := quotaUsageBetween(records, group.Bucket, anchor.At, point.At, rules)
		delta := point.UsedPercent - anchor.UsedPercent
		change := liveQuotaChange{At: point.At, FromPercent: anchor.UsedPercent, ToPercent: point.UsedPercent, DeltaPercent: delta, Credits: cost, Priced: priced, Unpriced: unpriced, Segment: point.Segment, Excluded: excluded}
		if !excluded && cost > 0 {
			change.Full = quotaPointer(cost * 100 / delta)
			if quotaCalibrationCompatible(point, latest) {
				if e.Intervals == 0 {
					e.From = anchor.At
				}
				if lastCalibrationSegment != point.Segment || !e.To.Equal(anchor.At) {
					calibrationRuns++
					lastCalibrationSegment = point.Segment
				}
				e.To = point.At
				e.DeltaPercent += delta
				e.Credits += cost
				e.Priced += priced
				e.Unpriced += unpriced
				e.UnknownTier += unknown
				e.LongContext += longCount
				e.Intervals++
				for _, model := range breakdown {
					key := model.Model + "/" + model.Tier
					total := models[key]
					total.Model, total.Tier = model.Model, model.Tier
					total.Responses += model.Responses
					total.Input += model.Input
					total.Cached += model.Cached
					total.Output += model.Output
					total.Credits += model.Credits
					total.LongContext += model.LongContext
					total.Unpriced += model.Unpriced
					total.TierFallbacks += model.TierFallbacks
					e.TierFallbacks += model.TierFallbacks
					models[key] = total
				}
			}
		}
		changes = append(changes, change)
	})
	for _, model := range models {
		e.Models = append(e.Models, model)
	}
	sort.Slice(e.Models, func(i, j int) bool {
		a, b := e.Models[i], e.Models[j]
		if a.Credits == b.Credits {
			return a.Model+a.Tier < b.Model+b.Tier
		}
		return a.Credits > b.Credits
	})
	e.Notes = append(e.Notes, "额度校准汇总上方所选起止时间内、同额度桶和周期长度、无已知套餐冲突的连续段内有计价消耗的完整区间，按百分点加权。合并估算假设这些区间的满额相近。图上拖选只影响耗尽预测。仅使用已采集记录，不代表已覆盖整个额度周期。重置、未恢复的百分比回退、周期变化或超过 6 小时的上报空窗重新建立基线。每段首次正向百分比变化仅建立基线，之前的起始区间可能不完整，保留明细但不参与积分、百分点和有效区间校准。", "等效积分是模型加权后的本机估计，不是服务端公开的订阅积分余额；假设这些日志属于同一账号，且涵盖同期扣量。其他设备、云任务和共享功能的消耗会使估计偏低。", "百分点上报可能取整并存在延迟；区间仅反映每组相邻校准区间的端点合计约 ±1 个百分点的分辨率，不是统计置信区间。")
	if pending > 0 {
		// Backfill is explicit in the UI; do not silently treat missing history as zero.
		e.Notes = append(e.Notes, "历史仍在补读，目前的用量覆盖不完整，估算会随补读变化。")
	}
	if staleCount > 0 {
		e.Notes = append(e.Notes, fmt.Sprintf("截至所选结束时间的已采集历史内，%d 条同周期短时回退已观察到恢复，按迟到快照标记并保留，不受回退百分点幅度限制，不用该快照重新建立基线。回退须距前一有效快照不超过 2 分钟，低位上报持续不超过 2 分钟；后续恢复允许等待下一次稀疏上报，但不得超过前一有效快照后的 6 小时或跨周期。对应响应用量仍计入校准，未观察到恢复或持续低位上报时仍重新分段。", staleCount))
	}
	if latest.Expired {
		e.Notes = append(e.Notes, "最近快照已超过重置时间，剩余量暂不可确认；等待新的额度上报。")
	}
	if latest.ResetsAt <= 0 || latest.WindowMinutes <= 0 {
		e.Notes = append(e.Notes, "当前快照缺少可靠的周期或重置时间，无法确认其窗口边界；请谨慎使用容量估计。")
	}
	if e.Unpriced > 0 {
		e.Notes = append(e.Notes, fmt.Sprintf("区间内 %d 次响应缺少适用的额度桶、模型、速度档位或套餐计价依据。当前点估计只覆盖已知部分，可能明显偏低，上界未知。", e.Unpriced))
	}
	if e.TierFallbacks > 0 {
		e.Notes = append(e.Notes, fmt.Sprintf("%d 次子代理响应按本地规则估算回退档位。积分包含这部分估算。", e.TierFallbacks))
	}
	allowanceApproximation := e.Target.AllowanceWeight != nil
	if rules.Basis == "included" {
		for _, model := range e.Models {
			if rate, ok := quotaRate(model.Model); ok && rate.Model == "gpt-6.3-astra" && model.Credits > 0 {
				allowanceApproximation = true
				break
			}
		}
	}
	if allowanceApproximation {
		e.Notes = append(e.Notes, "GPT-6.3 Astra 已按适用套餐约 3 倍可用量推算，订阅内采用约 1/3 的等效积分权重。")
	}
	if e.LongContext > 0 && rules.Context == "standard" {
		e.Notes = append(e.Notes, "包含 >272K 上下文请求，已计算其全部输入与缓存；Codex 额外长上下文倍率未确认，可切换 API 情景比较。")
	}
	if e.DeltaPercent > 0 && e.Credits > 0 {
		full := e.Credits * 100 / e.DeltaPercent
		precision := float64(calibrationRuns)
		e.Full, e.FullLow = quotaPointer(full), quotaPointer(e.Credits*100/(e.DeltaPercent+precision))
		if e.DeltaPercent > precision && e.Unpriced == 0 {
			e.FullHigh = quotaPointer(e.Credits * 100 / (e.DeltaPercent - precision))
		}
		e.Used = quotaPointer(full * latest.UsedPercent / 100)
		if !latest.Expired {
			e.Remaining = quotaPointer(full * latest.RemainingPercent / 100)
		}
		e.Status = "provisional"
		if e.DeltaPercent >= precision+2 && e.Unpriced == 0 && e.TierFallbacks == 0 && !allowanceApproximation && pending == 0 && !latest.Expired {
			e.Status = "estimated"
		}
	} else {
		if !baselineReady {
			e.Notes = append(e.Notes, "当前连续段尚未观察到首次正向百分比变化，等待建立校准基线；曲线继续记录。")
		} else if e.DeltaPercent <= 0 {
			e.Notes = append(e.Notes, "已排除起始不完整区间并建立基线，等待下一次正向百分比变化形成完整校准区间。")
		} else {
			e.Notes = append(e.Notes, "完整校准区间尚无可计价响应用量，先记录曲线，等待更多数据。")
		}
	}
	if e.Target.MixedRate != nil {
		costPerToken := *e.Target.MixedRate / 1e6
		if e.Full != nil {
			e.Target.TokensFull = quotaPointer(math.Floor(*e.Full / costPerToken))
		}
		if e.Remaining != nil {
			e.Target.TokensRemain = quotaPointer(math.Floor(*e.Remaining / costPerToken))
		}
	} else if e.Target.Mix.Responses == 0 {
		e.Notes = append(e.Notes, "所选范围内目标模型及 Astra / Sol 都没有有效用量记录，暂不假定缓存、非缓存和输出比例，等待实际样本。")
	} else {
		e.Notes = append(e.Notes, "目标模型或速度组合无法按当前规则计价，指定模型的混合 token 暂不估算。")
	}
	return e, changes
}
