package codextps

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

type liveTierSetting struct {
	At   time.Time
	Tier string
}

type liveTierFallback struct {
	Model string     `json:"model"`
	From  time.Time  `json:"from"`
	To    *time.Time `json:"to,omitempty"`
	Tier  string     `json:"tier"`
}

func readLiveTierFallbacks(path string) ([]liveTierFallback, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rules []liveTierFallback
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, err
	}
	for i, rule := range rules {
		rule.Model = strings.ToLower(strings.TrimSpace(rule.Model))
		rule.Tier = normalizeServiceTier(rule.Tier)
		if rule.Tier == "priority" {
			rule.Tier = "fast"
		}
		if _, ok := quotaRate(rule.Model); !ok || rule.From.IsZero() ||
			(rule.To != nil && !rule.From.Before(*rule.To)) || (rule.Tier != "fast" && rule.Tier != "default") {
			return nil, fmt.Errorf("第 %d 条回退规则需要有效的模型、起止时间和 fast 或 default 档位", i+1)
		}
		rules[i] = rule
	}
	return rules, nil
}

// Resolve only unverified Ultrafast. A child setting recorded in its own log
// takes precedence over a profile-specific fallback for inherited settings.
func effectiveServiceTier(model, tier, source string, at time.Time, rules []liveTierFallback) (string, string) {
	if tier != "ultrafast" || (source != "inherited" && source != "") {
		return tier, source
	}
	if source == "inherited" {
		model = strings.ToLower(strings.TrimSpace(model))
		for i := len(rules) - 1; i >= 0; i-- {
			rule := rules[i]
			if rule.Model == model && !at.Before(rule.From) && (rule.To == nil || at.Before(*rule.To)) {
				return rule.Tier, "fallback_estimate"
			}
		}
	}
	return "", "ultrafast_unconfirmed"
}

func normalizeServiceTier(tier string) string {
	tier = strings.ToLower(strings.TrimSpace(tier))
	switch tier {
	case "standard":
		return "default"
	case "auto", "unset":
		return ""
	default:
		return tier
	}
}

func loggedServiceTierSource(tier string) string {
	if tier == "" {
		return ""
	}
	return "logged"
}

func (s *liveSession) applyServiceTier(tier string, at time.Time) {
	s.serviceTier = normalizeServiceTier(tier)
	// Most settings arrive in order. A late one must remain searchable by
	// effective time, with the last logged setting winning timestamp ties.
	i := len(s.serviceTiers)
	if i > 0 && s.serviceTiers[i-1].At.After(at) {
		i = s.tierUpperBound(at)
	}
	s.serviceTiers = append(s.serviceTiers, liveTierSetting{})
	copy(s.serviceTiers[i+1:], s.serviceTiers[i:])
	s.serviceTiers[i] = liveTierSetting{at, s.serviceTier}
}

func (s *liveSession) tierUpperBound(at time.Time) int {
	return sort.Search(len(s.serviceTiers), func(i int) bool { return s.serviceTiers[i].At.After(at) })
}

func (s *liveSession) serviceTierAt(at time.Time) (string, bool) {
	if at.IsZero() {
		return "", false
	}
	i := s.tierUpperBound(at)
	if i == 0 || s.serviceTiers[i-1].Tier == "" {
		return "", false
	}
	return s.serviceTiers[i-1].Tier, true
}

// The root session supplies a preference when the child has no own setting.
func liveTierRoot(s *liveSession, sessions map[string]*liveFile) *liveFile {
	seen := map[string]bool{}
	for {
		if seen[s.ID] {
			return nil
		}
		seen[s.ID] = true
		f := sessions[s.ID]
		if f == nil {
			return nil
		}
		if s.ParentID == "" {
			return f
		}
		parent := sessions[s.ParentID]
		if parent == nil {
			return nil
		}
		s = parent.session
	}
}

func inheritedServiceTier(s *liveSession, sessions map[string]*liveFile, at time.Time, current bool) (string, string) {
	if s.ParentID == "" {
		return "", ""
	}
	root := liveTierRoot(s, sessions)
	if root == nil {
		return "", ""
	}
	if current {
		if root.offset < root.size || root.session.serviceTier == "" {
			return "", ""
		}
		return root.session.serviceTier, "inherited"
	}
	tier, known := root.session.serviceTierAt(at)
	if !known {
		return "", ""
	}
	return tier, "inherited"
}

func fillRequestedServiceTier(s *liveSession, response *liveResponse, sessions map[string]*liveFile) {
	if response.ServiceTierSource != "" {
		return
	}
	at := response.StartedAt
	if turn := s.turnsByID[response.TurnID]; turn != nil {
		at = turn.StartedAt
	}
	response.ServiceTier, response.ServiceTierSource = inheritedServiceTier(s, sessions, at, false)
}

func fillResponseServiceTier(s *liveSession, response *liveResponse, sessions map[string]*liveFile, rules []liveTierFallback) {
	fillRequestedServiceTier(s, response, sessions)
	response.ServiceTier, response.ServiceTierSource = effectiveServiceTier(response.Model, response.ServiceTier, response.ServiceTierSource, response.RecordedAt, rules)
}

func tierSessionView(f *liveFile, now time.Time, window int, sessions map[string]*liveFile, policies ...liveQuotaRules) liveSessionView {
	v := sessionView(f, now, window)
	rules := creditRules(policies)
	for _, turn := range f.session.Turns[windowStart(f.session, window):] {
		v.Credits.add(turnCredits(f.session, turn, sessions, rules))
	}
	if !v.Indexing && v.ServiceTierSource == "" {
		v.ServiceTier, v.ServiceTierSource = inheritedServiceTier(f.session, sessions, time.Time{}, true)
		v.ServiceTier, v.ServiceTierSource = effectiveServiceTier(v.Model, v.ServiceTier, v.ServiceTierSource, now, rules.TierFallbacks)
	}
	if v.LatestResponse != nil {
		copy := *v.LatestResponse
		fillResponseServiceTier(f.session, &copy, sessions, rules.TierFallbacks)
		priceResponse(&copy, rules)
		v.LatestResponse = &copy
	}
	return v
}
