package codextps

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// History contains only quota snapshots and usage counters, never chat text or credentials.
// Keys include the source conversation and checkpoint, so tail replay, moved files,
// and history backfill can update a record without counting its tokens again.
type liveQuotaWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int64   `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

type liveQuotaRecord struct {
	ID        string           `json:"id"`
	At        time.Time        `json:"at"`
	Bucket    string           `json:"bucket"`
	LimitName string           `json:"limit_name,omitempty"`
	PlanType  string           `json:"plan_type,omitempty"`
	Primary   *liveQuotaWindow `json:"primary,omitempty"`
	Secondary *liveQuotaWindow `json:"secondary,omitempty"`
	Balance   *float64         `json:"credits_balance,omitempty"`
	Usage     *liveQuotaUsage  `json:"usage,omitempty"`
	response  *liveResponse
	legacyID  string
}

type liveQuotaUsage struct {
	Model             string     `json:"model"`
	Effort            string     `json:"effort,omitempty"`
	ServiceTier       string     `json:"service_tier"`
	ServiceTierSource string     `json:"service_tier_source,omitempty"`
	Tokens            liveTokens `json:"tokens"`
	planType          string
}

// The JSONL row also carries transient replay fields. Keep only immutable
// checkpoint data in memory and share the repeated plan and model metadata.
type quotaCheckpoint struct {
	At time.Time
	*quotaSnapshot
	labels *quotaUsageLabels
	digest [16]byte
	counts [6]uint32
	extra  *quotaExtra
}

// Unusual IDs and signed or large counters are kept verbatim. The on-disk
// schema and the arithmetic always use the full original values.
type quotaExtra struct {
	legacy string
	tokens liveTokens
}

func (c *quotaCheckpoint) tokens() liveTokens {
	if c.extra != nil {
		return c.extra.tokens
	}
	n := c.counts
	return liveTokens{Input: int64(n[0]), Cached: int64(n[1]), CacheWrite: int64(n[2]), Output: int64(n[3]), Reasoning: int64(n[4]), Visible: int64(n[5])}
}

type quotaSnapshot struct {
	Bucket, LimitName, PlanType string
	Primary, Secondary          *liveQuotaWindow
	Balance                     *float64
}

type quotaUsageLabels struct {
	model, effort, tier, source string
}

func (h *liveQuotaHistory) checkpoint(r *liveQuotaRecord) *quotaCheckpoint {
	s := h.lastSnapshots[r.Bucket]
	if s == nil || s.PlanType != r.PlanType || s.LimitName != r.LimitName ||
		!equalQuotaValue(s.Primary, r.Primary) || !equalQuotaValue(s.Secondary, r.Secondary) ||
		!equalQuotaValue(s.Balance, r.Balance) {
		s = &quotaSnapshot{r.Bucket, r.LimitName, r.PlanType, r.Primary, r.Secondary, r.Balance}
		h.lastSnapshots[r.Bucket] = s
	}
	k := parseQuotaKey(r.ID)
	c := &quotaCheckpoint{digest: k.digest, At: r.At, quotaSnapshot: s}
	if k.legacy != "" {
		c.extra = &quotaExtra{legacy: k.legacy}
	}
	if u := r.Usage; u != nil {
		key := quotaUsageLabels{u.Model, u.Effort, u.ServiceTier, u.ServiceTierSource}
		labels := h.labels[key]
		if labels == nil {
			labels = new(quotaUsageLabels)
			*labels = key
			h.labels[key] = labels
		}
		c.labels = labels
		t := u.Tokens
		c.counts = [6]uint32{uint32(t.Input), uint32(t.Cached), uint32(t.CacheWrite), uint32(t.Output), uint32(t.Reasoning), uint32(t.Visible)}
		if c.tokens() != t {
			c.extra = &quotaExtra{legacy: k.legacy, tokens: t}
		}
	}
	return c
}

func (c *quotaCheckpoint) usage() liveQuotaUsage {
	l := c.labels
	return liveQuotaUsage{Model: l.model, Effort: l.effort, ServiceTier: l.tier, ServiceTierSource: l.source, Tokens: c.tokens()}
}

func (c *quotaCheckpoint) record() liveQuotaRecord {
	r := liveQuotaRecord{ID: c.id(), At: c.At, Bucket: c.Bucket, LimitName: c.LimitName,
		PlanType: c.PlanType, Primary: c.Primary, Secondary: c.Secondary, Balance: c.Balance}
	if c.labels != nil {
		u := c.usage()
		r.Usage = &u
	}
	return r
}

func quotaUsageFrom(r *liveResponse) *liveQuotaUsage {
	u := &liveQuotaUsage{Model: r.Model, Effort: r.Effort, ServiceTier: r.ServiceTier, Tokens: r.Tokens}
	if r.ServiceTier == "ultrafast" {
		u.ServiceTierSource = r.ServiceTierSource
	}
	return u
}

type liveQuotaHistory struct {
	revision      uint64
	clockRevision uint64
	nextReset     int64
	resetReady    bool
	path          string
	errorText     string
	records       quotaTable
	indexChanges  map[quotaKey]*quotaCheckpoint
	lastSnapshots map[string]*quotaSnapshot
	labels        map[quotaUsageLabels]*quotaUsageLabels
	dirty         map[string]liveQuotaRecord
	flushedAt     time.Time
	waitingTier   map[string]liveQuotaTierWait
	tierFallbacks []liveTierFallback
	tierRuleError string
}

type liveQuotaTierWait struct {
	thread string
	at     time.Time
}

func quotaNumber(v any) (float64, bool) {
	var n float64
	var err error
	switch x := v.(type) {
	case json.Number:
		n, err = x.Float64()
	case float64:
		n = x
	case string:
		n, err = strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		return 0, false
	}
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func parseQuotaWindow(raw any) *liveQuotaWindow {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	used, ok := quotaNumber(m["used_percent"])
	if !ok || used < 0 {
		return nil
	}
	return &liveQuotaWindow{UsedPercent: used, WindowMinutes: integer(m, "window_minutes"), ResetsAt: integer(m, "resets_at")}
}

func (s *liveSession) captureQuota(p map[string]any, at time.Time, previous int) {
	limits, _ := p["rate_limits"].(map[string]any)
	record := liveQuotaRecord{At: at, Bucket: textField(limits, "limit_id"), LimitName: textField(limits, "limit_name"), PlanType: textField(limits, "plan_type"), Primary: parseQuotaWindow(limits["primary"]), Secondary: parseQuotaWindow(limits["secondary"])}
	if credits, ok := limits["credits"].(map[string]any); ok {
		if n, valid := quotaNumber(credits["balance"]); valid && n >= 0 {
			record.Balance = &n
		}
	}
	if s.Metrics.Responses > previous && s.current != nil && len(s.current.Responses) > 0 {
		r := s.current.responseAt(len(s.current.Responses) - 1)
		record.response = &r
		record.Usage = quotaUsageFrom(&r)
	}
	if record.Primary == nil && record.Secondary == nil && record.Balance == nil && record.Usage == nil {
		return
	}
	// Missing limit IDs are a separate, explicit bucket, never silently mixed with codex.
	if record.Bucket == "" {
		record.Bucket = "unidentified"
	}
	info, _ := p["info"].(map[string]any)
	total, _ := info["total_token_usage"].(map[string]any)
	checkpoint, _ := json.Marshal(total)
	checkpointID := func(id string) string {
		key := sha256.Sum256([]byte(id + "\x00" + at.Format(time.RFC3339Nano) + "\x00" + record.Bucket + "\x00" + string(checkpoint)))
		return hex.EncodeToString(key[:16])
	}
	record.ID = checkpointID(s.ID)
	if s.legacyID != "" && s.legacyID != s.ID {
		record.legacyID = checkpointID(s.legacyID)
	}
	s.quotaPending = append(s.quotaPending, record)
}

func openLiveQuotaHistory(home, dataDir, profile string) *liveQuotaHistory {
	h := &liveQuotaHistory{
		dirty: map[string]liveQuotaRecord{}, waitingTier: map[string]liveQuotaTierWait{},
		lastSnapshots: map[string]*quotaSnapshot{}, labels: map[quotaUsageLabels]*quotaUsageLabels{},
	}
	if dataDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			h.errorText = "无法定位本机数据目录，额度记录暂存内存: " + err.Error()
			return h
		}
		dataDir = filepath.Join(base, "CodexTPSLive")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		h.errorText = "无法定位额度记录目录: " + err.Error()
		return h
	}
	if err := os.MkdirAll(abs, 0700); err != nil {
		h.errorText = "无法创建额度记录目录，暂存内存: " + err.Error()
		return h
	}
	keyHome := filepath.Clean(home)
	if os.PathSeparator == '\\' {
		keyHome = strings.ToLower(keyHome)
	}
	key := sha256.Sum256([]byte(keyHome + "\x00" + profile))
	h.path = filepath.Join(abs, "quota-"+hex.EncodeToString(key[:8])+".jsonl")
	h.tierFallbacks, err = readLiveTierFallbacks(strings.TrimSuffix(h.path, ".jsonl") + ".tier-fallbacks.json")
	if err != nil {
		h.tierRuleError = "无法读取本地速度回退规则: " + err.Error()
	}
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		h.errorText = "无法读取额度历史，暂存内存: " + err.Error()
		return h
	}
	defer f.Close()
	loadedAt := time.Now().Unix()
	h.resetReady = true
	reader := bufio.NewReaderSize(f, 128*1024)
	remember := func(record *liveQuotaRecord) {
		c := h.checkpoint(record)
		h.records.put(c)
		h.observeReset(c, loadedAt)
	}
	var offset int64
	var record liveQuotaRecord
	for {
		// The decoder may reuse non-nil pointers. Never let it overwrite
		// a window or balance shared by an earlier checkpoint.
		record = liveQuotaRecord{}
		line, readErr := reader.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			// Preserve support for oversized legacy records and truncated tails.
			head := bytes.Clone(line)
			var rest []byte
			rest, readErr = reader.ReadBytes('\n')
			line = append(head, rest...)
		}
		if readErr == io.EOF {
			if len(line) > 0 {
				if err := json.Unmarshal(line, &record); err == nil && record.ID != "" && !record.At.IsZero() {
					remember(&record)
					if _, err := f.Write([]byte{'\n'}); err != nil {
						h.errorText = "额度历史末行缺少换行，修复失败: " + err.Error()
					}
				} else {
					// Drop only an interrupted final record, not complete historical records.
					h.errorText = "上次未完整落盘的最后一条额度记录已丢弃，可从源日志重新补回"
					if err := f.Truncate(offset); err != nil {
						h.errorText = "额度历史末行不完整，无法修复: " + err.Error()
					}
				}
			}
			break
		}
		if readErr != nil {
			h.errorText = "额度历史读取中断: " + readErr.Error()
			break
		}
		offset += int64(len(line))
		if err := json.Unmarshal(line, &record); err != nil || record.ID == "" || record.At.IsZero() {
			h.errorText = "额度历史包含无法解析的记录，已保留原文件；其余记录继续加载"
			continue
		}
		remember(&record)
	}
	return h
}

func (h *liveQuotaHistory) existingRecordID(record liveQuotaRecord) string {
	if record.legacyID == "" || h.records.get(record.ID) != nil {
		return record.ID
	}
	if h.records.get(record.legacyID) != nil {
		// The key is opaque: reuse the old saved record rather than adding
		// the same consumption under the corrected conversation identity.
		return record.legacyID
	}
	return record.ID
}

func equalQuotaValue[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func (h *liveQuotaHistory) put(record liveQuotaRecord) {
	// These fields are only for matching and pricing the incoming checkpoint.
	// Do not pin a second copy of every response in the permanent history.
	record.response, record.legacyID = nil, ""
	if saved := h.records.get(record.ID); saved != nil {
		old := saved.record()
		// Later backfill can have a better checkpoint baseline or inherited tier.
		// A quota-only replay must never erase already recorded usage.
		if record.Usage == nil {
			record.Usage = old.Usage
		} else if old.Usage != nil && record.Usage.ServiceTier == "" && old.Usage.ServiceTier != "" {
			record.Usage.ServiceTier = old.Usage.ServiceTier
			record.Usage.ServiceTierSource = old.Usage.ServiceTierSource
		}
		if record.Usage != nil && old.Usage != nil && record.Usage != old.Usage && record.Usage.Model == "" {
			record.Usage.Model = old.Usage.Model
		}
		if old.At.Equal(record.At) && old.Bucket == record.Bucket && old.LimitName == record.LimitName &&
			old.PlanType == record.PlanType && equalQuotaValue(old.Primary, record.Primary) &&
			equalQuotaValue(old.Secondary, record.Secondary) && equalQuotaValue(old.Balance, record.Balance) &&
			equalQuotaValue(old.Usage, record.Usage) {
			return
		}
	}
	// Published records are immutable. Readers may retain them outside m.mu.
	c := h.checkpoint(&record)
	h.records.put(c)
	if h.indexChanges != nil {
		h.indexChanges[c.key()] = c
	}
	h.dirty[record.ID] = record
	h.revision++
	if h.resetReady {
		h.observeReset(c, time.Now().Unix())
	}
}

func (h *liveQuotaHistory) observeReset(record *quotaCheckpoint, now int64) {
	for _, window := range []*liveQuotaWindow{record.Primary, record.Secondary} {
		if window != nil && window.ResetsAt > now && (h.nextReset == 0 || window.ResetsAt < h.nextReset) {
			h.nextReset = window.ResetsAt
		}
	}
}

func (h *liveQuotaHistory) advanceClock(now int64) {
	if h.resetReady && (h.nextReset == 0 || h.nextReset > now) {
		return
	}
	if h.resetReady {
		h.clockRevision++
	}
	h.nextReset = 0
	h.records.each(func(record *quotaCheckpoint) {
		h.observeReset(record, now)
	})
	h.resetReady = true
}

func (h *liveQuotaHistory) flush(force bool) {
	if h == nil || len(h.dirty) == 0 || h.path == "" || (!force && time.Since(h.flushedAt) < 2*time.Second) {
		return
	}
	rows := make([]liveQuotaRecord, 0, len(h.dirty))
	for _, record := range h.dirty {
		rows = append(rows, record)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].At.Before(rows[j].At) })
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	for _, record := range rows {
		if err := encoder.Encode(record); err != nil {
			h.errorText = "额度记录编码失败: " + err.Error()
			return
		}
	}
	h.flushedAt = time.Now()
	f, err := os.OpenFile(h.path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		h.errorText = "额度历史写入失败，待写内容暂存内存: " + err.Error()
		return
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			h.errorText = "无法检查额度历史末行，待写内容暂存内存: " + err.Error()
			return
		}
		if last[0] != '\n' {
			if _, err := f.Write([]byte{'\n'}); err != nil {
				h.errorText = "无法恢复额度历史记录边界: " + err.Error()
				return
			}
		}
	}
	if _, err := f.Write(data.Bytes()); err != nil {
		h.errorText = "额度历史写入中断，待写内容暂存内存: " + err.Error()
		return
	}
	h.dirty = map[string]liveQuotaRecord{}
	if strings.HasPrefix(h.errorText, "额度历史写入") {
		h.errorText = ""
	}
}

func (m *liveMonitor) collectQuota(files []*liveFile) {
	var sessions map[string]*liveFile
	for _, file := range files {
		for _, f := range []*liveFile{file, file.backfill} {
			if f == nil || len(f.session.quotaPending) == 0 {
				continue
			}
			if m.quota != nil {
				if sessions == nil {
					sessions = m.sessions()
				}
				for _, record := range f.session.quotaPending {
					record.ID = m.quota.existingRecordID(record)
					if record.response != nil {
						fillRequestedServiceTier(f.session, record.response, sessions)
						record.Usage = quotaUsageFrom(record.response)
						if record.Usage.ServiceTier == "" && record.response.ServiceTierSource == "" && f.session.ParentID != "" {
							at := record.response.StartedAt
							if turn := f.session.turnsByID[record.response.TurnID]; turn != nil {
								at = turn.StartedAt
							}
							m.quota.waitingTier[record.ID] = liveQuotaTierWait{thread: f.session.ID, at: at}
						} else {
							delete(m.quota.waitingTier, record.ID)
						}
					}
					m.quota.put(record)
				}
			}
			f.session.quotaPending = nil
		}
	}
	if m.quota != nil && len(m.quota.waitingTier) > 0 {
		if sessions == nil {
			sessions = m.sessions()
		}
		// Parent histories may finish after the child. Retry only unresolved inheritance;
		// never replace an explicitly logged service tier with the parent's current setting.
		for id, pending := range m.quota.waitingTier {
			child := sessions[pending.thread]
			if child == nil {
				delete(m.quota.waitingTier, id)
				continue
			}
			root := liveTierRoot(child.session, sessions)
			if root == nil {
				continue
			}
			tier, known := root.session.serviceTierAt(pending.at)
			if !known {
				if !root.hasEarlier && root.offset >= root.size {
					delete(m.quota.waitingTier, id)
				}
				continue
			}
			record := m.quota.records.get(id).record()
			if record.Usage != nil && record.Usage.ServiceTierSource != "logged" {
				copy := *record.Usage
				copy.ServiceTier = tier
				if tier == "ultrafast" {
					copy.ServiceTierSource = "inherited"
				} else {
					copy.ServiceTierSource = ""
				}
				record.Usage = &copy
				m.quota.put(record)
			}
			delete(m.quota.waitingTier, id)
		}
	}
	m.quota.flush(false)
}

func (h *liveQuotaHistory) description() string {
	if h == nil || h.path == "" {
		return "额度历史仅保存在当前进程内存中"
	}
	return h.path
}
