package codextps

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// Quota requests share an ordered index. Collection only publishes immutable
// records under the monitor lock; sorting and classification use a separate lock.
type liveQuotaIndex struct {
	mu       sync.Mutex
	records  []*quotaCheckpoint
	groups   map[string]*quotaIndexGroup
	revision uint64
	costs    *quotaIntervalCache
	lastView time.Time
}

// Called under m.mu. A quota request takes idx.mu before m.mu, so the
// collector must never wait for idx.mu here. Snapshot readers own their
// slices. Bump the revision so a finishing reader cannot republish old costs.
func (m *liveMonitor) releaseQuotaIndex(now time.Time) bool {
	if m.quota == nil || m.quota.indexChanges == nil {
		return false
	}
	idx := &m.quotaIndex
	if !idx.mu.TryLock() {
		return false
	}
	defer idx.mu.Unlock()
	if now.Sub(idx.lastView) < 2*time.Minute {
		return false
	}
	for name := range m.trendViews {
		if strings.HasPrefix(name, "quota/") {
			return false
		}
	}
	large := len(idx.records) >= 100000
	idx.records, idx.groups, idx.costs = nil, nil, nil
	idx.revision++
	m.quota.indexChanges = nil
	return large
}

// A checkpoint can appear in two windows. Keep only a reference and the
// classification specific to this window; expand the requested slice on read.
type quotaIndexGroup struct {
	ID, Bucket, Window, LimitName string
	Points                        quotaIndexPoints
}

type quotaIndexPoint struct {
	*quotaCheckpoint
	segment, staleCount             int
	stale, baselineReady, secondary bool
}

type quotaIndexPoints []quotaIndexPoint

func (p quotaIndexPoint) window() *liveQuotaWindow {
	if p.secondary {
		return p.Secondary
	}
	return p.Primary
}

func (points quotaIndexPoints) point(i int) liveQuotaPoint {
	p := points[i]
	w := p.window()
	return liveQuotaPoint{
		At: p.At, UsedPercent: w.UsedPercent, RemainingPercent: max(0, 100-w.UsedPercent),
		ResetsAt: w.ResetsAt, WindowMinutes: w.WindowMinutes, PlanType: p.PlanType, Balance: p.Balance,
		Segment: p.segment, Stale: p.stale, staleCount: p.staleCount, baselineReady: p.baselineReady,
	}
}

func (points quotaIndexPoints) save(i int, p liveQuotaPoint) {
	q := &points[i]
	q.segment, q.stale, q.staleCount, q.baselineReady = p.Segment, p.Stale, p.staleCount, p.baselineReady
}

type quotaIntervalCost struct {
	credits                                    float64
	priced, unpriced, unknown, long, fallbacks int
	models                                     []liveQuotaModelCost
}

// Only the most recent query's completed intervals are retained. The key uses
// both exact endpoints, never a range length or a rounded percentage. Neither
// the selected target model nor the chart viewport sets past response prices.
type quotaIntervalCache struct {
	bucket  string
	pricing livePricingKey
	through time.Time
	entries map[[2]time.Time]quotaIntervalCost
}

type quotaCostLookup func(from, to time.Time) quotaIntervalCost

func (c *quotaIntervalCache) lookup(previous *quotaIntervalCache, records []*quotaCheckpoint, rules liveQuotaRules) quotaCostLookup {
	if previous != nil && (previous.bucket != c.bucket || previous.pricing != c.pricing) {
		previous = nil
	}
	return func(from, to time.Time) quotaIntervalCost {
		key := [2]time.Time{from, to}
		if cost, ok := c.entries[key]; ok {
			return cost
		}
		var cost quotaIntervalCost
		var found bool
		if previous != nil {
			cost, found = previous.entries[key]
		}
		if !found {
			cost = quotaUsageBetween(records, c.bucket, from, to, rules)
		}
		c.entries[key] = cost
		if to.After(c.through) {
			c.through = to
		}
		return cost
	}
}

// Called under m.mu. Until a quota page is opened there is no secondary index.
func (h *liveQuotaHistory) takeIndexChanges() ([]*quotaCheckpoint, map[quotaKey]*quotaCheckpoint) {
	changes := h.indexChanges
	if changes == nil {
		// IDs are already unique. Don't clone hundreds of thousands of
		// string keys while the log collector and other views are waiting.
		seed := make([]*quotaCheckpoint, 0, h.records.count)
		h.records.each(func(record *quotaCheckpoint) {
			seed = append(seed, record)
		})
		h.indexChanges = make(map[quotaKey]*quotaCheckpoint)
		return seed, nil
	}
	if len(changes) == 0 {
		return nil, nil
	}
	h.indexChanges = make(map[quotaKey]*quotaCheckpoint)
	return nil, changes
}

func (idx *liveQuotaIndex) update(seed []*quotaCheckpoint, changes map[quotaKey]*quotaCheckpoint) {
	if len(seed) == 0 && len(changes) == 0 {
		return
	}
	if idx.groups == nil {
		idx.groups = make(map[string]*quotaIndexGroup)
	}
	// Checkpoint IDs include the timestamp. Rebuild the changed suffix, including
	// peers at the same time, so corrections and backfill never double count.
	var first time.Time
	for _, r := range changes {
		if first.IsZero() || r.At.Before(first) {
			first = r.At
		}
	}
	idx.revision++
	// Appends after the last priced endpoint cannot affect any cached cost.
	// Backfill, a same-time peer or a pricing correction can. Never mutate a
	// published map: an earlier request may still be reading it without the lock.
	if idx.costs != nil && !first.After(idx.costs.through) {
		idx.costs = nil
	}
	start := sort.Search(len(idx.records), func(i int) bool { return !idx.records[i].At.Before(first) })
	ordered := idx.records[:start]
	if seed != nil {
		// Sort the published slice in place. No previous suffix exists yet.
		ordered = seed
	}
	for _, r := range idx.records[start:] {
		if changes[r.key()] == nil {
			ordered = append(ordered, r)
		}
	}
	for _, r := range changes {
		ordered = append(ordered, r)
	}
	suffix := ordered[start:]
	sort.Slice(suffix, func(i, j int) bool {
		if suffix[i].At.Equal(suffix[j].At) {
			return suffix[i].lessID(suffix[j])
		}
		return suffix[i].At.Before(suffix[j].At)
	})
	idx.records = ordered
	for id, g := range idx.groups {
		end := sort.Search(len(g.Points), func(i int) bool { return !g.Points[i].At.Before(first) })
		if end == 0 {
			delete(idx.groups, id)
		} else {
			clear(g.Points[end:])
			g.Points = g.Points[:end]
		}
	}
	if seed != nil {
		// Reserve the initial point arrays once, grouped by limit bucket.
		counts := make(map[string][2]int)
		for _, r := range suffix {
			c := counts[r.Bucket]
			if r.Primary != nil {
				c[0]++
			}
			if r.Secondary != nil {
				c[1]++
			}
			counts[r.Bucket] = c
		}
		for bucket, c := range counts {
			for i, name := range []string{"primary", "secondary"} {
				if c[i] > 0 {
					id := bucket + "/" + name
					idx.groups[id] = &quotaIndexGroup{ID: id, Bucket: bucket, Window: name, Points: make(quotaIndexPoints, 0, c[i])}
				}
			}
		}
	}
	for _, r := range suffix {
		idx.addWindow(r, "primary", r.Primary)
		idx.addWindow(r, "secondary", r.Secondary)
	}
	for _, g := range idx.groups {
		points := g.Points
		i := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(first) })
		tail := points[i:]
		sort.SliceStable(tail, func(i, j int) bool {
			if tail[i].At.Equal(tail[j].At) {
				return tail[i].window().UsedPercent < tail[j].window().UsedPercent
			}
			return tail[i].At.Before(tail[j].At)
		})
		span := points[quotaAnchor(len(points), first, points.point):]
		classifyQuotaRange(len(span), span.point, span.save)
	}
}

func (idx *liveQuotaIndex) addWindow(r *quotaCheckpoint, name string, window *liveQuotaWindow) {
	if window == nil {
		return
	}
	id := r.Bucket + "/" + name
	g := idx.groups[id]
	if g == nil {
		g = &quotaIndexGroup{ID: id, Bucket: r.Bucket, Window: name, LimitName: r.LimitName}
		idx.groups[id] = g
	}
	if len(g.Points) == 0 {
		g.LimitName = r.LimitName
	}
	g.Points = append(g.Points, quotaIndexPoint{quotaCheckpoint: r, secondary: name == "secondary"})
}

// A rollback can depend on a recovery up to six hours later. Keep one
// previously accepted point strictly before that horizon, with its segment
// and baseline state. No later report can alter that point's classification.
func quotaStableAnchor(points []liveQuotaPoint, at time.Time) int {
	return quotaAnchor(len(points), at, func(i int) liveQuotaPoint { return points[i] })
}

func quotaAnchor(count int, at time.Time, point func(int) liveQuotaPoint) int {
	cutoff := at.Add(-quotaContinuity)
	i := sort.Search(count, func(i int) bool { return !point(i).At.Before(cutoff) }) - 1
	for i > 0 && point(i).Stale {
		i--
	}
	return max(0, i)
}

func (idx *liveQuotaIndex) snapshot(from, to time.Time) []*quotaCheckpoint {
	start := sort.Search(len(idx.records), func(i int) bool { return !idx.records[i].At.Before(from) })
	end := sort.Search(len(idx.records), func(i int) bool { return idx.records[i].At.After(to) })
	return append([]*quotaCheckpoint(nil), idx.records[start:end]...)
}

func (idx *liveQuotaIndex) series(from, to, now time.Time) map[string]*liveQuotaSeries {
	groups := make(map[string]*liveQuotaSeries, len(idx.groups))
	for id, source := range idx.groups {
		points := source.Points
		end := sort.Search(len(points), func(i int) bool { return points[i].At.After(to) })
		if end == 0 {
			continue
		}
		start := quotaAnchor(end, from, points.point)
		g := liveQuotaSeries{ID: id, Bucket: source.Bucket, Window: source.Window, LimitName: source.LimitName,
			Points: make([]liveQuotaPoint, end-start)}
		for i := range g.Points {
			p := points.point(start + i)
			p.Expired = p.ResetsAt > 0 && p.ResetsAt <= now.Unix()
			g.Points[i] = p
		}
		if end < len(points) {
			// A past range must not see recoveries after its own end.
			classifyQuotaPoints(g.Points[quotaStableAnchor(g.Points, to):])
		}
		last := g.Points[len(g.Points)-1]
		g.WindowMinutes, g.PlanType = last.WindowMinutes, last.PlanType
		groups[id] = &g
	}
	return groups
}
