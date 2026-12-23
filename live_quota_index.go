package codextps

import (
	"sort"
	"sync"
	"time"
)

// Quota requests share an ordered index. Collection only publishes immutable
// records under the monitor lock; sorting and classification use a separate lock.
type liveQuotaIndex struct {
	mu       sync.Mutex
	records  []*liveQuotaRecord
	groups   map[string]*liveQuotaSeries
	revision uint64
	costs    *quotaIntervalCache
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

func (c *quotaIntervalCache) lookup(previous *quotaIntervalCache, records []*liveQuotaRecord, rules liveQuotaRules) quotaCostLookup {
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
func (h *liveQuotaHistory) takeIndexChanges() ([]*liveQuotaRecord, map[string]*liveQuotaRecord) {
	changes := h.indexChanges
	if changes == nil {
		// IDs are already unique. Don't clone hundreds of thousands of
		// string keys while the log collector and other views are waiting.
		seed := make([]*liveQuotaRecord, 0, len(h.records))
		for _, record := range h.records {
			seed = append(seed, record)
		}
		h.indexChanges = make(map[string]*liveQuotaRecord)
		return seed, nil
	}
	if len(changes) == 0 {
		return nil, nil
	}
	h.indexChanges = make(map[string]*liveQuotaRecord)
	return nil, changes
}

func (idx *liveQuotaIndex) update(seed []*liveQuotaRecord, changes map[string]*liveQuotaRecord) {
	if len(seed) == 0 && len(changes) == 0 {
		return
	}
	if idx.groups == nil {
		idx.groups = make(map[string]*liveQuotaSeries)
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
		if changes[r.ID] == nil {
			ordered = append(ordered, r)
		}
	}
	for _, r := range changes {
		ordered = append(ordered, r)
	}
	suffix := ordered[start:]
	sort.Slice(suffix, func(i, j int) bool {
		if suffix[i].At.Equal(suffix[j].At) {
			return suffix[i].ID < suffix[j].ID
		}
		return suffix[i].At.Before(suffix[j].At)
	})
	idx.records = ordered
	for id, g := range idx.groups {
		end := sort.Search(len(g.Points), func(i int) bool { return !g.Points[i].At.Before(first) })
		if end == 0 {
			delete(idx.groups, id)
		} else {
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
					idx.groups[id] = &liveQuotaSeries{ID: id, Bucket: bucket, Window: name, Points: make([]liveQuotaPoint, 0, c[i])}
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
				return tail[i].UsedPercent < tail[j].UsedPercent
			}
			return tail[i].At.Before(tail[j].At)
		})
		classifyQuotaPoints(points[quotaStableAnchor(points, first):])
	}
}

func (idx *liveQuotaIndex) addWindow(r *liveQuotaRecord, name string, window *liveQuotaWindow) {
	if window == nil {
		return
	}
	id := r.Bucket + "/" + name
	g := idx.groups[id]
	if g == nil {
		g = &liveQuotaSeries{ID: id, Bucket: r.Bucket, Window: name, LimitName: r.LimitName}
		idx.groups[id] = g
	}
	if len(g.Points) == 0 {
		g.LimitName = r.LimitName
	}
	g.Points = append(g.Points, liveQuotaPoint{
		At: r.At, UsedPercent: window.UsedPercent, RemainingPercent: max(0, 100-window.UsedPercent),
		ResetsAt: window.ResetsAt, WindowMinutes: window.WindowMinutes, PlanType: r.PlanType, Balance: r.Balance,
	})
}

// A rollback can depend on a recovery up to six hours later. Keep one
// previously accepted point strictly before that horizon, with its segment
// and baseline state. No later report can alter that point's classification.
func quotaStableAnchor(points []liveQuotaPoint, at time.Time) int {
	cutoff := at.Add(-quotaContinuity)
	i := sort.Search(len(points), func(i int) bool { return !points[i].At.Before(cutoff) }) - 1
	for i > 0 && points[i].Stale {
		i--
	}
	return max(0, i)
}

func (idx *liveQuotaIndex) snapshot(from, to time.Time) []*liveQuotaRecord {
	start := sort.Search(len(idx.records), func(i int) bool { return !idx.records[i].At.Before(from) })
	end := sort.Search(len(idx.records), func(i int) bool { return idx.records[i].At.After(to) })
	return append([]*liveQuotaRecord(nil), idx.records[start:end]...)
}

func (idx *liveQuotaIndex) series(from, to, now time.Time) map[string]*liveQuotaSeries {
	groups := make(map[string]*liveQuotaSeries, len(idx.groups))
	for id, source := range idx.groups {
		points := source.Points
		end := sort.Search(len(points), func(i int) bool { return points[i].At.After(to) })
		if end == 0 {
			continue
		}
		g := *source
		start := quotaStableAnchor(points[:end], from)
		g.Points = append([]liveQuotaPoint(nil), points[start:end]...)
		if end < len(points) {
			// A past range must not see recoveries after its own end.
			classifyQuotaPoints(g.Points[quotaStableAnchor(g.Points, to):])
		}
		for i := range g.Points {
			p := &g.Points[i]
			p.Expired = p.ResetsAt > 0 && p.ResetsAt <= now.Unix()
		}
		last := g.Points[len(g.Points)-1]
		g.WindowMinutes, g.PlanType = last.WindowMinutes, last.PlanType
		groups[id] = &g
	}
	return groups
}
