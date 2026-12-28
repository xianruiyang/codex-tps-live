package codextps

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"
)

// Active chart views share a time-based read request without overriding the
// conversation page's turn window. Hidden/closed/paused views expire naturally.
type liveTrendRequest struct {
	from     time.Time
	calcFrom time.Time
	seen     time.Time
	previous *liveTrendCursor
}

func (m *liveMonitor) updateTrendScope(now time.Time) {
	var since time.Time
	for id, view := range m.trendViews {
		if now.Sub(view.seen) > 15*time.Second {
			delete(m.trendViews, id)
			continue
		}
		if since.IsZero() || view.from.Before(since) {
			since = view.from
		}
	}
	if !since.IsZero() && (m.trendSince.IsZero() || since.Before(m.trendSince)) && m.days > 0 && since.Before(now.AddDate(0, 0, -m.days)) {
		m.discovered = time.Time{}
	}
	m.trendSince = since
}

type liveTrendPoint struct {
	At                   int64           `json:"at"`
	OutputTPS            float64         `json:"output_tps"`
	VisibleTPS           float64         `json:"visible_tps"`
	PerceivedTPS         float64         `json:"perceived_tps"`
	ActualTPS            *float64        `json:"actual_tps"`
	ActualEstimated      bool            `json:"actual_estimated"`
	ActualMin            *float64        `json:"actual_tps_min"`
	ActualMax            *float64        `json:"actual_tps_max"`
	ActualRange          bool            `json:"actual_range"`
	GenerationSeconds    float64         `json:"generation_seconds"`
	GenerationMinSeconds float64         `json:"generation_min_seconds"`
	GenerationMaxSeconds float64         `json:"generation_max_seconds"`
	TTFT                 *liveFirstToken `json:"ttft,omitempty"`
	Output               int64           `json:"output"`
	Reasoning            int64           `json:"reasoning"`
	Seconds              float64         `json:"seconds"`
	SessionID            string          `json:"session_id"`
	Turn                 int             `json:"turn"`
	Response             int             `json:"response"`
	Agent                string          `json:"agent"`
	Child                bool            `json:"child"`
	Inherited            bool            `json:"inherited"`
	ServiceTierSource    string          `json:"service_tier_source,omitempty"`
	Transport            string          `json:"transport"`
	TransportSource      string          `json:"transport_source"`
	TransportFallback    bool            `json:"transport_fallback"`
	TransportInferred    bool            `json:"transport_inferred"`
	TransportNote        string          `json:"transport_note"`
}

type liveTrendSeries struct {
	Model       string           `json:"model"`
	Effort      string           `json:"effort"`
	ServiceTier string           `json:"service_tier"`
	Points      []liveTrendPoint `json:"points"`
}

type liveTrendData struct {
	Cursor       string             `json:"cursor,omitempty"`
	BaseCursor   string             `json:"base_cursor,omitempty"`
	Removed      []liveTrendRemoval `json:"removed,omitempty"`
	From         time.Time          `json:"from"`
	To           time.Time          `json:"to"`
	UpdatedAt    time.Time          `json:"updated_at"`
	PendingFiles int                `json:"pending_files"`
	Files        int                `json:"files"`
	Sessions     int                `json:"sessions"`
	Untimed      int                `json:"untimed"`
	Archived     bool               `json:"archived"`
	Errors       []string           `json:"errors"`
	Series       []liveTrendSeries  `json:"series"`
}

func liveTrendRange(r *http.Request) (time.Time, time.Time, error) {
	to := time.Now()
	if raw := r.URL.Query().Get("to"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("to must be an ISO 8601 timestamp")
		}
		to = parsed
	}
	from := to.Add(-24 * time.Hour)
	if raw := r.URL.Query().Get("from"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("from must be an ISO 8601 timestamp")
		}
		from = parsed
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from must be earlier than to")
	}
	return from, to, nil
}

// Keep only lightweight turn identities and evidence stamps for one refresh.
// A stale cursor (including a dropped response or restart) gets a full snapshot.
type liveTrendTurnID struct {
	Session string `json:"session_id"`
	Turn    int    `json:"turn"`
}

// KeepFrom and KeepTo are inclusive original response numbers. Zero removes
// the entire turn, including any points that moved to a different series.
type liveTrendRemoval struct {
	liveTrendTurnID
	KeepFrom int `json:"keep_from,omitempty"`
	KeepTo   int `json:"keep_to,omitempty"`
}

type liveTrendStamp struct {
	ID                      uint64
	Timing                  liveTurnTimingKey
	Agent, Tier, TierSource string
	Child                   bool
	First, End              int
	From, To                time.Time // Only needed for out-of-order timestamps.
}

type liveTrendEntry struct {
	stamp     liveTrendStamp
	through   time.Time
	consensus bool
	untimed   []int
}

type liveTrendCursor struct {
	token string
	turns map[liveTrendTurnID]liveTrendEntry
}

func trendBounds(turn *liveTurn, from, to time.Time) (int, int) {
	rows := turn.Responses
	n := len(rows)
	if turn.unorderedResponses || n == 0 {
		return 0, n
	}
	if rows[n-1].RecordedAt.Before(from) || rows[0].RecordedAt.After(to) {
		return 0, 0
	}
	start := 0
	if rows[0].RecordedAt.Before(from) {
		start = sort.Search(n, func(i int) bool { return !rows[i].RecordedAt.Before(from) })
	}
	if rows[n-1].RecordedAt.After(to) {
		n = sort.Search(n, func(i int) bool { return rows[i].RecordedAt.After(to) })
	}
	return start, n
}

func (m *liveMonitor) trendData(from, to time.Time, view string, updates bool, cursor string) liveTrendData {
	m.mu.Lock()
	if view == "" {
		view = "default"
	}
	if m.trendViews == nil {
		m.trendViews = map[string]liveTrendRequest{}
	}
	now := time.Now()
	request := liveTrendRequest{from: from, seen: now}
	var prior, current *liveTrendCursor
	if updates {
		old := m.trendViews[view]
		if old.previous != nil && old.previous.token == cursor && now.Sub(old.seen) <= 15*time.Second {
			prior = old.previous
		}
		current = &liveTrendCursor{turns: make(map[liveTrendTurnID]liveTrendEntry)}
		request.previous = current
	}
	m.trendViews[view] = request
	m.updateTrendScope(now)
	data := liveTrendData{From: from, To: to, UpdatedAt: m.updated, Files: len(m.files), Archived: true, Errors: append([]string{}, m.errors...), Series: []liveTrendSeries{}}
	if prior != nil {
		data.BaseCursor = prior.token
	}
	if m.discovered.IsZero() {
		data.PendingFiles++
	}
	for _, f := range m.files {
		f.requestSince(m.trendSince)
		if !f.initialized || f.offset < f.size || f.rangeMissing(from) {
			data.PendingFiles++
		}
	}
	sessions := m.sessions()
	fallbacks := m.withTierFallbacks(liveQuotaRules{}).TierFallbacks
	groups := map[string]*liveTrendSeries{}
	for _, file := range sessions {
		s := file.session
		inRange := false
		agent := "主对话"
		if s.ParentID != "" {
			agent = s.agentName()
			if agent == "" {
				agent = "子代理"
			}
		}
		for _, turn := range s.Turns {
			first, end := trendBounds(turn, from, to)
			if first == end {
				continue
			}
			key := liveTrendTurnID{Session: s.ID, Turn: turn.Number}
			var entry liveTrendEntry
			var old liveTrendEntry
			keepFirst, keepEnd := 0, 0
			if current != nil {
				if turn.trendID == 0 {
					m.turnRevision++
					turn.trendID = m.turnRevision
				}
				tier, source := inheritedServiceTier(s, sessions, turn.StartedAt, false)
				stamp := liveTrendStamp{ID: turn.trendID, Timing: m.turnTimingKey(s, turn), Agent: agent,
					Tier: tier, TierSource: source, Child: s.ParentID != "", First: first, End: end}
				if turn.unorderedResponses {
					stamp.From, stamp.To = from, to
				}
				entry.stamp, entry.through = stamp, turnTimingEnd(s, turn)
				if prior != nil {
					old = prior.turns[key]
					if old.stamp == stamp {
						current.turns[key] = old
						data.Untimed += len(old.untimed)
						inRange = true
						continue
					}
					// A single long turn can fill an entire day. Retain the overlap
					// if it has the same identity, metadata and timing evidence.
					meta := old.stamp
					meta.First, meta.End, meta.Timing = first, end, stamp.Timing
					if !turn.unorderedResponses && meta == stamp && m.reusableTiming(s, old.stamp.Timing, stamp.Timing, old.through, old.consensus) {
						lo, hi := max(first, old.stamp.First), min(end, old.stamp.End)
						if lo < hi {
							keepFirst, keepEnd = lo, hi
							entry.consensus = old.consensus
							for _, index := range old.untimed {
								if index >= lo && index < hi {
									entry.untimed = append(entry.untimed, index)
									data.Untimed++
								}
							}
						}
					}
				}
			}
			seen := keepEnd > keepFirst
			inRange = inRange || seen
			for i := first; i < end; i++ {
				if i == keepFirst && keepEnd > keepFirst {
					i = keepEnd - 1
					continue
				}
				recorded := turn.Responses[i]
				if recorded.RecordedAt.Before(from) || recorded.RecordedAt.After(to) {
					continue
				}
				inRange, seen = true, true
				r := turn.responseAt(i)
				m.enrichTiming(s, turn, &r)
				if r.Seconds <= 0 || r.TPS.Output == nil || r.TPS.Visible == nil || !validLiveTrendRate(*r.TPS.Output) || !validLiveTrendRate(*r.TPS.Visible) {
					data.Untimed++
					if current != nil {
						entry.untimed = append(entry.untimed, i)
					}
					continue
				}
				if current != nil {
					entry.consensus = entry.consensus || usesTurnConsensus(&r)
				}
				fillResponseServiceTier(s, &r, sessions, fallbacks)
				tier := ""
				switch r.ServiceTier {
				case "fast", "priority":
					tier = "fast"
				case "default", "ultrafast":
					tier = r.ServiceTier
				}
				model := r.Model
				if model == "" {
					model = "未记录模型"
				}
				key := model + "\x00" + r.Effort + "\x00" + tier
				group := groups[key]
				if group == nil {
					group = &liveTrendSeries{Model: model, Effort: r.Effort, ServiceTier: tier, Points: []liveTrendPoint{}}
					groups[key] = group
				}
				group.Points = append(group.Points, liveTrendPoint{At: r.RecordedAt.UnixMilli(), OutputTPS: *r.TPS.Output, VisibleTPS: *r.TPS.Visible, PerceivedTPS: *r.TPS.Perceived, ActualTPS: r.TPS.Actual, ActualEstimated: r.TPS.ActualEstimated, ActualMin: r.TPS.ActualMin, ActualMax: r.TPS.ActualMax, ActualRange: r.TPS.ActualRange, GenerationSeconds: r.GenerationSeconds, GenerationMinSeconds: r.GenerationMinSeconds, GenerationMaxSeconds: r.GenerationMaxSeconds, TTFT: r.TTFT, Output: r.Tokens.Output, Reasoning: r.Tokens.Reasoning, Seconds: r.Seconds, SessionID: s.ID, Turn: turn.Number, Response: r.TurnIndex, Agent: agent, Child: s.ParentID != "", Inherited: r.ServiceTierSource == "inherited", ServiceTierSource: r.ServiceTierSource, Transport: r.Transport, TransportSource: r.TransportSource, TransportFallback: r.TransportFallback, TransportInferred: r.TransportInferred, TransportNote: r.TransportNote})
			}
			if current != nil && seen {
				current.turns[key] = entry
				if old.stamp.ID != 0 && (keepFirst != old.stamp.First || keepEnd != old.stamp.End) {
					remove := liveTrendRemoval{liveTrendTurnID: key}
					if keepEnd > keepFirst {
						remove.KeepFrom, remove.KeepTo = keepFirst+1, keepEnd
					}
					data.Removed = append(data.Removed, remove)
				}
			}
		}
		if inRange {
			data.Sessions++
		}
	}
	if current != nil {
		if prior != nil {
			for id := range prior.turns {
				if _, ok := current.turns[id]; !ok {
					data.Removed = append(data.Removed, liveTrendRemoval{liveTrendTurnID: id})
				}
			}
		}
		if prior != nil && len(groups) == 0 && len(data.Removed) == 0 && len(current.turns) == len(prior.turns) {
			current.token = prior.token
		} else {
			m.turnRevision++
			current.token = liveChangeHash(now.UnixNano(), m.turnRevision)
		}
		data.Cursor = current.token
	}
	// The points now contain only response values and immutable metadata.
	// Sorting a large chart must not hold up ingestion or the conversation UI.
	m.mu.Unlock()
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		group := groups[key]
		sort.Slice(group.Points, func(i, j int) bool {
			a, b := group.Points[i], group.Points[j]
			if a.At != b.At {
				return a.At < b.At
			}
			if a.SessionID != b.SessionID {
				return a.SessionID < b.SessionID
			}
			if a.Turn != b.Turn {
				return a.Turn < b.Turn
			}
			return a.Response < b.Response
		})
		data.Series = append(data.Series, *group)
	}
	return data
}

func validLiveTrendRate(rate float64) bool {
	return rate >= 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

// The chart repeats the same agent and evidence descriptions thousands of
// times. Intern these per series for the dashboard only. The full endpoint
// remains available without compact=1.
type liveTrendContext struct {
	SessionID         string         `json:"session_id"`
	Turn              int            `json:"turn"`
	Agent             string         `json:"agent"`
	Child             bool           `json:"child"`
	ServiceTierSource string         `json:"service_tier_source"`
	ActualEstimated   bool           `json:"actual_estimated"`
	TransportSource   string         `json:"transport_source"`
	Inferred          bool           `json:"transport_inferred"`
	Transport         string         `json:"transport"`
	Fallback          bool           `json:"transport_fallback"`
	Note              string         `json:"transport_note"`
	FirstToken        liveFirstToken `json:"ttft"`
}

type liveTrendSample struct {
	At                int64    `json:"at"`
	Context           int      `json:"context"`
	Response          int      `json:"response"`
	Output            int64    `json:"output"`
	Reasoning         int64    `json:"reasoning"`
	Seconds           float64  `json:"seconds"`
	Perceived         float64  `json:"perceived_tps"`
	Actual            *float64 `json:"actual_tps"`
	FirstTokenSeconds float64  `json:"wait,omitempty"`
	Generation        float64  `json:"generation_seconds,omitempty"`
	ActualRange       bool     `json:"actual_range,omitempty"`
	ActualMin         *float64 `json:"actual_tps_min,omitempty"`
	ActualMax         *float64 `json:"actual_tps_max,omitempty"`
	GenerationMin     float64  `json:"generation_min_seconds,omitempty"`
	GenerationMax     float64  `json:"generation_max_seconds,omitempty"`
}

func compactLiveTrends(data liveTrendData) any {
	type series struct {
		liveTrendSeries
		Contexts []liveTrendContext `json:"contexts"`
		Points   []liveTrendSample  `json:"points"`
	}
	groups := make([]series, 0, len(data.Series))
	for _, group := range data.Series {
		row := series{liveTrendSeries: group, Points: make([]liveTrendSample, 0, len(group.Points))}
		ids := make(map[liveTrendContext]int)
		for i := range group.Points {
			p := &group.Points[i]
			key := liveTrendContext{SessionID: p.SessionID, Turn: p.Turn, Agent: p.Agent, Child: p.Child,
				ActualEstimated: p.ActualEstimated, TransportSource: p.TransportSource, Inferred: p.TransportInferred,
				ServiceTierSource: p.ServiceTierSource, Transport: p.Transport, Fallback: p.TransportFallback, Note: p.TransportNote}
			sample := liveTrendSample{At: p.At, Response: p.Response, Output: p.Output, Reasoning: p.Reasoning,
				Seconds: p.Seconds, Perceived: p.PerceivedTPS, Actual: p.ActualTPS, Generation: p.GenerationSeconds}
			if p.TTFT != nil {
				key.FirstToken = *p.TTFT
				sample.FirstTokenSeconds, key.FirstToken.Seconds = p.TTFT.Seconds, 0
			}
			if p.ActualRange {
				sample.ActualRange, sample.ActualMin, sample.ActualMax = true, p.ActualMin, p.ActualMax
				sample.GenerationMin, sample.GenerationMax = p.GenerationMinSeconds, p.GenerationMaxSeconds
			}
			id, exists := ids[key]
			if !exists {
				id = len(row.Contexts)
				ids[key] = id
				row.Contexts = append(row.Contexts, key)
			}
			sample.Context = id
			row.Points = append(row.Points, sample)
		}
		row.liveTrendSeries.Points = nil
		groups = append(groups, row)
	}
	data.Series = nil
	return struct {
		liveTrendData
		Series []series `json:"series"`
	}{data, groups}
}
