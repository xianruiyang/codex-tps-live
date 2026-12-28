package codextps

// Credits are an estimate at the selected Codex credit rates. Unknown model or
// speed data stays unpriced, rather than silently contributing zero cost.
type liveCreditUsage struct {
	Value              *float64 `json:"value"`
	Priced             int      `json:"priced_responses"`
	Unpriced           int      `json:"unpriced_responses"`
	LongContext        int      `json:"long_context_responses"`
	UltrafastEstimate  *float64 `json:"ultrafast_estimate,omitempty"`
	UltrafastEstimated int      `json:"ultrafast_estimated_responses,omitempty"`
	NoUltrafastRate    int      `json:"no_ultrafast_rate_responses,omitempty"`
}

type liveCreditPolicy struct {
	Basis   string  `json:"basis"`
	Context string  `json:"context_policy"`
	AsOf    string  `json:"as_of"`
	Fast    float64 `json:"fast_multiplier"`
	Ultra   float64 `json:"ultra_multiplier"`
}

func creditRules(policies []liveQuotaRules) liveQuotaRules {
	if len(policies) > 0 {
		return policies[0]
	}
	return quotaRules(nil)
}

func creditPolicy(rules liveQuotaRules) liveCreditPolicy {
	return liveCreditPolicy{Basis: rules.Basis, Context: rules.Context, AsOf: rules.AsOf, Fast: rules.Fast, Ultra: rules.Ultra}
}

func priceResponse(response *liveResponse, rules liveQuotaRules) liveCreditUsage {
	request := liveQuotaUsage{Model: response.Model, ServiceTier: response.ServiceTier, Tokens: response.Tokens, planType: response.quotaPlanType}
	cost, priced, long := quotaCost(request, rules, response.RecordedAt)
	usage := liveCreditUsage{}
	if long {
		usage.LongContext = 1
	}
	if priced {
		usage.Value, usage.Priced = quotaPointer(cost), 1
	} else {
		usage.Unpriced = 1
		// The alternate price applies only to a missing setting. It must stay
		// separate from counted usage and never enters quota calibration.
		switch normalizeServiceTier(request.ServiceTier) {
		case "":
			request.ServiceTier = "ultrafast"
			if estimate, supported, _ := quotaCost(request, rules, response.RecordedAt); supported {
				usage.UltrafastEstimate, usage.UltrafastEstimated = quotaPointer(estimate), 1
			}
		case "ultrafast":
			if rate, known := quotaRate(request.Model); known && !rate.Ultrafast {
				usage.NoUltrafastRate = 1
			}
		}
	}
	response.Credits = &usage
	return usage
}

func (usage *liveCreditUsage) add(other liveCreditUsage) {
	if other.Value != nil {
		if usage.Value == nil {
			usage.Value = quotaPointer(0)
		}
		*usage.Value += *other.Value
	}
	if other.UltrafastEstimate != nil {
		if usage.UltrafastEstimate == nil {
			usage.UltrafastEstimate = quotaPointer(0)
		}
		*usage.UltrafastEstimate += *other.UltrafastEstimate
		usage.UltrafastEstimated += other.UltrafastEstimated
	}
	usage.Priced += other.Priced
	usage.Unpriced += other.Unpriced
	usage.LongContext += other.LongContext
	usage.NoUltrafastRate += other.NoUltrafastRate
}

type liveTurnCredits struct {
	key       livePricingKey
	inherited string
	count     int
	usage     liveCreditUsage
}

// Called under the monitor write lock. A rebuilt log creates new turns;
// within a turn only new responses need pricing while the policy and
// historical parent tier remain unchanged.
func turnCredits(s *liveSession, turn *liveTurn, sessions map[string]*liveFile, rules liveQuotaRules) liveCreditUsage {
	key := liveCreditCacheKey(rules)
	inherited, _ := inheritedServiceTier(s, sessions, turn.StartedAt, false)
	start := 0
	usage := liveCreditUsage{}
	if prev := turn.credits; prev != nil && prev.key == key && prev.inherited == inherited && prev.count <= len(turn.Responses) {
		if prev.count == len(turn.Responses) {
			return prev.usage
		}
		start = prev.count
		// Older snapshots may still be encoding these pointers.
		usage.add(prev.usage)
	}
	for i := start; i < len(turn.Responses); i++ {
		response := turn.responseAt(i)
		// Resolve the response's historical tier, including subagent inheritance,
		// before pricing. Do not use a turn's latest model or speed for all rows.
		fillResponseServiceTier(s, &response, sessions, rules.TierFallbacks)
		usage.add(priceResponse(&response, rules))
	}
	turn.credits = &liveTurnCredits{key: key, inherited: inherited, count: len(turn.Responses), usage: usage}
	return usage
}
