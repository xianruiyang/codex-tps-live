package codextps

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

const liveReadBudget = 8 * 1024 * 1024
const liveMaxLine = 16 * 1024 * 1024

type liveFile struct {
	path         string
	archived     bool
	offset, size int64
	line         int
	pendingBytes int
	dropping     bool
	info         os.FileInfo
	checkpoint   []byte
	modified     time.Time
	verifiedAt   time.Time
	session      *liveSession
	initialized  bool
	hasEarlier   bool
	wantedTurns  int
	windowTurns  int
	familyTurns  int
	loadedWindow int
	wantedSince  time.Time
	loadedSince  time.Time
	backfill     *liveFile
}

func liveID(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if len(name) >= 36 {
		id := name[len(name)-36:]
		if sessionIDPattern.MatchString(id) {
			return id
		}
	}
	return name
}
func newLiveFile(path string) *liveFile {
	return &liveFile{path: path, session: newLiveSession(liveID(path)), wantedTurns: 10, windowTurns: 10}
}

func (f *liveFile) setLocation(path string, archived bool) {
	f.path, f.archived = path, archived
	if f.backfill != nil {
		f.backfill.setLocation(path, archived)
	}
}

// One poller owns both buffers. A partial line is tracked by its length in
// the file, so neither a huge tool result nor an incomplete write pins a
// growing buffer to each session.
type liveReadBuffers struct {
	block         []byte
	split         []byte
	lastLargeRead time.Time
}

const liveSmallBuffer = 1 << 20

// Replay can need an 8 MiB block and a 16 MiB split line. Stop holding
// those allocations once the poller has returned to small tail reads.
func (b *liveReadBuffers) releaseIdle(now time.Time) bool {
	if b.lastLargeRead.IsZero() || now.Sub(b.lastLargeRead) < 15*time.Second {
		return false
	}
	large := cap(b.block)+cap(b.split) >= liveReadBudget
	if cap(b.block) > liveSmallBuffer {
		b.block = nil
	}
	if cap(b.split) > liveSmallBuffer {
		b.split = nil
	}
	b.lastLargeRead = time.Time{}
	return large
}

func (b *liveReadBuffers) chunk(n int64) []byte {
	if n > liveSmallBuffer {
		b.lastLargeRead = time.Now()
	}
	if int64(cap(b.block)) < n {
		size := liveSmallBuffer
		if n > int64(size) {
			size = liveReadBudget
		}
		b.block = make([]byte, size)
	}
	return b.block[:n]
}

// The caller has already found both boundaries and applied the line limit.
// Contiguous rows borrow the block. For a cross-block row, fetch only the
// missing prefix or suffix once, using the same bounded scratch space.
func (b *liveReadBuffers) lineAt(file *os.File, block []byte, base, start, end int64) ([]byte, error) {
	blockEnd := base + int64(len(block))
	if start >= base && end <= blockEnd {
		return block[start-base : end-base], nil
	}
	n := end - start
	if n > liveSmallBuffer {
		b.lastLargeRead = time.Now()
	}
	if int64(cap(b.split)) < n {
		b.split = make([]byte, min(int64(liveMaxLine), max(n, 64<<10, int64(cap(b.split)*2))))
	}
	row := b.split[:n]
	lo, hi := max(base, start), min(blockEnd, end)
	if lo > start {
		if _, err := file.ReadAt(row[:lo-start], start); err != nil {
			return nil, err
		}
	}
	copy(row[lo-start:hi-start], block[lo-base:hi-base])
	if hi < end {
		if _, err := file.ReadAt(row[hi-start:], hi); err != nil {
			return nil, err
		}
	}
	return row, nil
}

func (f *liveFile) read(buffers *liveReadBuffers, staged *[]liveLogEntry) error {
	now := time.Now()
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	// Continue checking size/mtime at the normal live interval. Unchanged files
	// only need the stronger content checkpoint periodically, not twice a second.
	if f.initialized && f.info != nil && f.offset == info.Size() && f.size == info.Size() && f.modified.Equal(info.ModTime()) && now.Sub(f.verifiedAt) < 5*time.Second && os.SameFile(f.info, info) {
		return nil
	}
	file, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return err
	}
	reset := f.info != nil && (!os.SameFile(f.info, info) || info.Size() < f.offset)
	if !reset && f.offset > 0 && len(f.checkpoint) > 0 {
		check := make([]byte, len(f.checkpoint))
		n, _ := file.ReadAt(check, f.offset-int64(len(check)))
		reset = n != len(check) || !bytes.Equal(check, f.checkpoint)
	}
	if !reset && f.info != nil && info.Size() == f.offset && !info.ModTime().Equal(f.modified) {
		reset = true
	}
	if reset {
		wanted, base, family, since, archived := f.wantedTurns, f.windowTurns, f.familyTurns, f.wantedSince, f.archived
		*f = *newLiveFile(f.path)
		f.archived = archived
		f.wantedTurns = wanted
		f.windowTurns, f.familyTurns = base, family
		f.wantedSince = since
		f.session.warn("日志已重建或截断，统计已从文件重新建立")
	}
	f.info, f.size, f.modified = info, info.Size(), info.ModTime()
	if !f.initialized {
		if err := f.initialize(file, info, buffers); err != nil {
			return err
		}
	}
	if f.offset >= f.size {
		f.verifiedAt = now
		return nil
	}
	if _, err = file.Seek(f.offset, io.SeekStart); err != nil {
		return err
	}
	consume := func(entry liveLogEntry) {
		if staged != nil {
			*staged = append(*staged, entry)
		} else {
			f.session.consume(entry)
		}
	}
	remaining := min(int64(liveReadBudget), f.size-f.offset)
	for remaining > 0 {
		buffer := buffers.chunk(remaining)
		n, readErr := file.Read(buffer)
		block := buffer[:n]
		for pos := 0; pos < n; {
			end := bytes.IndexByte(block[pos:], '\n')
			take := n - pos
			if end >= 0 {
				take = end + 1
			}
			if !f.dropping && f.pendingBytes+take > liveMaxLine {
				f.pendingBytes = 0
				f.dropping = true
				consume(liveLogEntry{warning: "存在超过 16 MiB 的日志行，已跳过该行以限制内存占用"})
			}
			if end < 0 {
				if !f.dropping {
					f.pendingBytes += take
				}
				break
			}
			if !f.dropping {
				start := f.offset + int64(pos)
				raw, err := buffers.lineAt(file, block, f.offset, start-int64(f.pendingBytes), start+int64(end))
				if err != nil {
					return err
				}
				if line := bytes.TrimSpace(raw); len(line) > 0 {
					consume(decodeLiveEntry(line, f.line+1))
				}
			}
			f.line++
			f.pendingBytes, f.dropping = 0, false
			pos += take
		}
		f.offset += int64(n)
		remaining -= int64(n)
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
		if n == 0 {
			break
		}
	}
	if f.offset > 0 {
		f.checkpoint = make([]byte, min(int64(64), f.offset))
		_, _ = file.ReadAt(f.checkpoint, f.offset-int64(len(f.checkpoint)))
	}
	f.verifiedAt = now
	return nil
}

type liveMonitor struct {
	mu                   sync.RWMutex
	home                 string
	days                 int
	showArchived         bool
	interval             time.Duration
	files                map[string]*liveFile
	readBuffers          liveReadBuffers
	lastReclaim          time.Time
	errors               []string
	updated              time.Time
	discovered           time.Time
	trendSince           time.Time
	trendViews           map[string]liveTrendRequest
	quota                *liveQuotaHistory
	quotaIndex           liveQuotaIndex
	names                liveSessionNames
	timingReader         *liveTimingReader
	timings              liveTimingIndex
	timingError          string
	captureReader        *liveCaptureReader
	captureStatus        liveCaptureStatus
	captureRecords       map[string]liveCapturedTiming
	transportCache       *liveTransportCache
	wsDiagnostics        map[string]liveWSDiagnostic
	wsDiagnosticSince    time.Time
	wsDiagnosticsTrimmed bool
	familyFiles          map[string]liveFamilyFile
	familyViews          map[string]liveFamilyRequest
	familyReady          bool
	changeEpoch          string
	fileChanges          liveChangeSet[liveViewFileStamp]
	trendChanges         liveChangeSet[liveTrendPollStamp]
	turnRevision         uint64
	sessionViews         map[string]liveSessionCacheEntry
}

func newLiveMonitor(home string, days int, showArchived bool, interval time.Duration) *liveMonitor {
	return &liveMonitor{home: home, days: days, showArchived: showArchived, interval: interval, files: map[string]*liveFile{}, errors: []string{}}
}
func (m *liveMonitor) discover(now time.Time) {
	// Collection is independent of the conversation list's display preference.
	roots := []string{"sessions", "archived_sessions"}
	type discoveredFile struct {
		info     os.FileInfo
		archived bool
	}
	seen := map[string]discoveredFile{}
	previousFamily := m.familyFiles
	family := make(map[string]liveFamilyFile)
	var failures []string
	scanFamily := m.hasActiveFamilyViews(now)
	known := map[string][]*liveFile{}
	for _, f := range m.files {
		id := liveID(f.path)
		known[id] = append(known[id], f)
	}
	// The sole poller owns the file list. Walk the disk and read family
	// metadata privately, keeping the last complete snapshot available.
	cutoff := now.AddDate(0, 0, -m.days)
	if !m.trendSince.IsZero() && m.trendSince.Before(cutoff) {
		cutoff = m.trendSince
	}
	m.mu.Unlock()
	for _, root := range roots {
		path := filepath.Join(m.home, root)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				failures = append(failures, "无法读取日志目录: "+path+" ("+err.Error()+")")
				if entry != nil && entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			if scanFamily {
				meta, exists := previousFamily[path]
				if !exists || meta.Info.Size() != info.Size() || !meta.Info.ModTime().Equal(info.ModTime()) || !os.SameFile(meta.Info, info) {
					meta = readLiveFamilyFile(path, info, root == "archived_sessions")
				}
				meta.Info, meta.Archived = info, root == "archived_sessions"
				family[path] = meta
			}
			if m.days > 0 && info.ModTime().Before(cutoff) && len(known[liveID(path)]) == 0 {
				return nil
			}
			seen[path] = discoveredFile{info: info, archived: root == "archived_sessions"}
			return nil
		})
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	_, homeErr := os.Stat(m.home)
	m.mu.Lock()
	for _, failure := range failures {
		m.addError(failure)
	}
	if scanFamily {
		m.familyFiles = family
		parents := m.familyParents(m.sessions())
		wanted := map[string]bool{}
		for id, request := range m.familyViews {
			if now.Sub(request.At) <= 20*time.Second {
				_, members, _ := liveFamilyTree(id, parents)
				for member := range members {
					wanted[member] = true
				}
			}
		}
		for path, meta := range m.familyFiles {
			if wanted[meta.ID] {
				seen[path] = discoveredFile{info: meta.Info, archived: meta.Archived}
			}
		}
		m.familyReady = true
	}
	for path, found := range seen {
		f := m.files[path]
		if f == nil {
			// A rename keeps the same file identity. Retain tail checkpoints and
			// in-flight backfill instead of briefly removing the conversation.
			for _, old := range known[liveID(path)] {
				if _, exists := seen[old.path]; !exists && old.info != nil && os.SameFile(old.info, found.info) {
					f = old
					delete(m.files, old.path)
					break
				}
			}
			if f == nil {
				f = newLiveFile(path)
				f.modified = found.info.ModTime()
			}
			m.files[path] = f
		}
		f.setLocation(path, found.archived)
	}
	for path := range m.files {
		if _, exists := seen[path]; !exists {
			delete(m.files, path)
		}
	}
	if homeErr != nil {
		m.addError("Codex 日志目录不可用: " + m.home)
	}
	m.discovered = now
	// A request arriving during the walk may have widened its scope.
	if (!scanFamily && m.hasActiveFamilyViews(time.Now())) || (m.days > 0 && !m.trendSince.IsZero() && m.trendSince.Before(cutoff)) {
		m.discovered = time.Time{}
	}
}
func (m *liveMonitor) addError(s string) {
	for _, old := range m.errors {
		if old == s {
			return
		}
	}
	if len(m.errors) < 12 {
		m.errors = append(m.errors, s)
	}
}

// Catch up between normal poll ticks. Only the current lagging file is
// touched, and the next live poll takes priority over another history chunk.
// A short proportional pause bounds sustained single-core contention.
func (m *liveMonitor) runPoller(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	queue := m.poll()
	delay := 8 * time.Millisecond
	for {
		var resume <-chan time.Time
		if len(queue) > 0 {
			timer.Reset(delay)
			resume = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			timer.Stop()
			queue = m.poll()
			delay = 8 * time.Millisecond
		case <-resume:
			file := queue[0]
			queue = queue[1:]
			start := time.Now()
			err := m.readLatest(file)
			m.mu.Lock()
			if err != nil {
				m.addError("无法读取 " + filepath.Base(file.path) + ": " + err.Error())
			} else {
				m.collectQuota([]*liveFile{file})
				m.updated = time.Now()
				if file.offset < file.size || file.backfill != nil {
					queue = append(queue, file)
				}
			}
			m.mu.Unlock()
			delay = max(8*time.Millisecond, time.Since(start)/2)
		}
	}
}

func (m *liveMonitor) poll() []*liveFile {
	m.mu.Lock()
	now := time.Now()
	reclaim := m.readBuffers.releaseIdle(now)
	m.errors = []string{}
	if m.timingError != "" {
		m.addError(m.timingError)
	}
	m.refreshSessionNames()
	m.updateTrendScope(now)
	reclaim = m.releaseQuotaIndex(now) || reclaim
	if m.discovered.IsZero() || now.Sub(m.discovered) >= 5*time.Second {
		m.discover(now)
	}
	m.updateFamilyScope(now)
	files := make([]*liveFile, 0, len(m.files))
	for _, f := range m.files {
		f.requestSince(m.trendSince)
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].modified.Equal(files[j].modified) {
			return files[i].path < files[j].path
		}
		return files[i].modified.After(files[j].modified)
	})
	m.mu.Unlock()
	var queue []*liveFile
	for _, f := range files {
		if err := m.readLatest(f); err != nil {
			m.mu.Lock()
			m.addError("无法读取 " + filepath.Base(f.path) + ": " + err.Error())
			m.mu.Unlock()
			continue
		}
		m.mu.RLock()
		if f.offset < f.size || f.backfill != nil {
			queue = append(queue, f)
		}
		m.mu.RUnlock()
	}
	m.mu.Lock()
	m.collectQuota(files)
	m.updated = time.Now()
	m.mu.Unlock()
	m.pollTiming(time.Now())
	m.pollCapture(time.Now())
	// Idle polling may allocate too little for Go to promptly return the
	// post-replay high-water mark. Only reclaim after a large release, outside
	// the monitor locks and off the backfill path. No periodic forced GC.
	if reclaim && len(queue) == 0 && m.readBuffers.lastLargeRead.IsZero() && now.Sub(m.lastReclaim) >= 2*time.Minute {
		m.lastReclaim = now
		debug.FreeOSMemory()
	}
	return queue
}

// A duplicate/moved rollout represents the same conversation, never additive usage.
func (m *liveMonitor) sessions() map[string]*liveFile {
	byID := make(map[string]*liveFile, len(m.files))
	for _, f := range m.files {
		if !f.initialized {
			continue
		}
		old := byID[f.session.ID]
		if old == nil || f.modified.After(old.modified) || (f.modified.Equal(old.modified) && ((old.archived && !f.archived) || (f.archived == old.archived && f.path < old.path))) {
			byID[f.session.ID] = f
		}
	}
	return byID
}

type liveSessionView struct {
	ID                string          `json:"id"`
	Archived          bool            `json:"archived"`
	Title             string          `json:"title"`
	CWD               string          `json:"cwd"`
	Model             string          `json:"model"`
	Effort            string          `json:"effort"`
	ServiceTier       string          `json:"service_tier"`
	ServiceTierSource string          `json:"service_tier_source,omitempty"`
	ParentID          string          `json:"parent_id,omitempty"`
	AgentNickname     string          `json:"agent_nickname,omitempty"`
	AgentRole         string          `json:"agent_role,omitempty"`
	AgentPath         string          `json:"agent_path,omitempty"`
	Status            string          `json:"status"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	LastResponseAt    time.Time       `json:"last_response_at"`
	Turns             int             `json:"turns"`
	TotalTurns        int             `json:"total_turns"`
	TotalKnown        bool            `json:"total_known"`
	HistoryPending    bool            `json:"history_pending"`
	Window            int             `json:"window"`
	Metrics           liveMetrics     `json:"metrics"`
	TPS               liveRates       `json:"tps"`
	Rate30            liveTokens      `json:"recorded_tokens_30s"`
	Warnings          []string        `json:"warnings"`
	Indexing          bool            `json:"indexing"`
	PendingLine       bool            `json:"pending_line"`
	LatestResponse    *liveResponse   `json:"latest_response"`
	Credits           liveCreditUsage `json:"credits"`
	TimingPending     bool            `json:"timing_pending"`
}

func windowStart(s *liveSession, window int) int { return max(0, len(s.Turns)-window) }

func sessionView(f *liveFile, now time.Time, window int) liveSessionView {
	s := f.session
	status := "idle"
	if len(s.Turns) > 0 {
		t := s.Turns[len(s.Turns)-1]
		if t.Status == "active" {
			status = "active"
		}
	}
	start := windowStart(s, window)
	metrics := liveMetrics{}
	var latest *liveResponse
	for _, turn := range s.Turns[start:] {
		metrics.merge(turn.Metrics)
		for ri := len(turn.Responses) - 1; ri >= 0; ri-- {
			r := turn.responseAt(ri)
			if latest == nil || r.RecordedAt.After(latest.RecordedAt) {
				latest = &r
			}
			break
		}
	}
	v := liveSessionView{ID: s.ID, Title: s.Title, CWD: s.CWD, Model: s.model, Effort: s.effort, ParentID: s.ParentID, Status: status, UpdatedAt: s.UpdatedAt, Turns: len(s.Turns) - start, TotalTurns: len(s.Turns), Window: window, Metrics: metrics, TPS: metrics.rates(), Warnings: s.Warnings, Indexing: f.offset < f.size, PendingLine: f.pendingBytes > 0 || f.dropping, LatestResponse: latest}
	v.CreatedAt, v.LastResponseAt = s.CreatedAt, s.LastResponseAt
	v.Archived = f.archived
	v.TotalKnown = !f.hasEarlier
	v.AgentNickname, v.AgentRole = s.AgentNickname, s.AgentRole
	v.AgentPath = s.AgentPath
	v.ServiceTier = s.serviceTier
	v.ServiceTierSource = loggedServiceTierSource(v.ServiceTier)
	v.HistoryPending = f.historyPending(window)
	if v.Indexing {
		v.LatestResponse = nil
		v.ServiceTier = ""
		v.ServiceTierSource = ""
	}
	if v.Title == "" && s.ParentID != "" {
		v.Title = s.agentName()
	}
	if v.Title == "" {
		v.Title = "未命名对话"
	}
	cutoff := now.Add(-30 * time.Second)
	for ti := len(s.Turns) - 1; ti >= start; ti-- {
		responses := s.Turns[ti].Responses
		for ri := len(responses) - 1; ri >= 0; ri-- {
			r := responses[ri]
			if r.RecordedAt.Before(cutoff) {
				return v
			}
			v.Rate30.add(r.Tokens)
		}
	}
	return v
}

type liveSnapshot struct {
	Home                  string            `json:"codex_home"`
	Days                  int               `json:"days"`
	IntervalMS            int64             `json:"interval_ms"`
	UpdatedAt             time.Time         `json:"updated_at"`
	Errors                []string          `json:"errors"`
	Sessions              []liveSessionView `json:"sessions"`
	CreditRules           liveCreditPolicy  `json:"credit_rules"`
	ShowArchivedByDefault bool              `json:"show_archived_by_default"`
	CaptureStatus         liveCaptureStatus `json:"capture_status"`
}

func (m *liveMonitor) snapshot(window int, policies ...liveQuotaRules) liveSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.files {
		f.requestWindow(window)
	}
	rules := m.withTierFallbacks(creditRules(policies))
	policy := liveCreditCacheKey(rules)
	result := liveSnapshot{Home: m.home, Days: m.days, IntervalMS: m.interval.Milliseconds(), UpdatedAt: m.updated, Errors: m.errors, Sessions: []liveSessionView{}, CreditRules: creditPolicy(rules), ShowArchivedByDefault: m.showArchived}
	result.CaptureStatus = m.captureStatus
	sessions := m.sessions()
	for id := range m.sessionViews {
		if sessions[id] == nil {
			delete(m.sessionViews, id)
		}
	}
	now := time.Now()
	for _, f := range sessions {
		result.Sessions = append(result.Sessions, m.cachedSessionView(f, now, window, sessions, rules, policy))
	}
	sort.Slice(result.Sessions, func(i, j int) bool {
		a, b := result.Sessions[i], result.Sessions[j]
		at, bt := a.LastResponseAt, b.LastResponseAt
		if at.IsZero() {
			at = a.CreatedAt
		}
		if bt.IsZero() {
			bt = b.CreatedAt
		}
		if at.Equal(bt) {
			return a.ID < b.ID
		}
		return at.After(bt)
	})
	return result
}

type liveTurnView struct {
	*liveTurn
	ResponseRevision string          `json:"response_revision"`
	TPS              liveRates       `json:"tps"`
	Position         int             `json:"position"`
	Credits          liveCreditUsage `json:"credits"`
	TTFT             *liveFirstToken `json:"ttft,omitempty"`
}
type liveDetail struct {
	Session     liveSessionView  `json:"session"`
	Turns       []liveTurnView   `json:"turns"`
	Total       int              `json:"total"`
	Offset      int              `json:"offset"`
	CreditRules liveCreditPolicy `json:"credit_rules"`
}

func (m *liveMonitor) detail(id string, offset, limit, window int, policies ...liveQuotaRules) (liveDetail, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := m.sessions()
	f := sessions[id]
	if f == nil {
		return liveDetail{}, false
	}
	s := f.session
	f.requestWindow(window)
	start := windowStart(s, window)
	rules := m.withTierFallbacks(creditRules(policies))
	out := liveDetail{Session: m.cachedSessionView(f, time.Now(), window, sessions, rules, liveCreditCacheKey(rules)), Turns: []liveTurnView{}, Total: len(s.Turns) - start, Offset: offset, CreditRules: creditPolicy(rules)}
	var inherited liveViewTierStamp
	if s.ParentID != "" {
		inherited = viewTierStamp(s, sessions)
	}
	for i := len(s.Turns) - 1 - offset; i >= start && len(out.Turns) < limit; i-- {
		copy := *s.Turns[i]
		copy.Metrics = m.timedTurn(s, s.Turns[i])
		if copy.ServiceTierSource == "" {
			if count := len(copy.Responses); count > 0 {
				response := copy.responseAt(count - 1)
				fillResponseServiceTier(s, &response, sessions, rules.TierFallbacks)
				copy.ServiceTier, copy.ServiceTierSource = response.ServiceTier, response.ServiceTierSource
			} else {
				copy.ServiceTier, copy.ServiceTierSource = inheritedServiceTier(s, sessions, copy.StartedAt, false)
				copy.ServiceTier, copy.ServiceTierSource = effectiveServiceTier(copy.Model, copy.ServiceTier, copy.ServiceTierSource, copy.StartedAt, rules.TierFallbacks)
			}
		}
		if s.ParentID != "" && (copy.Title == "" || copy.Title == "等待用户轮次信息") {
			if name := s.agentName(); name != "" {
				copy.Title = name
			}
		}
		var first *liveFirstToken
		if len(copy.Responses) > 0 {
			response := copy.responseAt(0)
			m.enrichTiming(s, s.Turns[i], &response)
			first = response.TTFT
		}
		revision := liveChangeHash(m.changeEpoch, s.Turns[i].timing.revision, inherited)
		out.Turns = append(out.Turns, liveTurnView{liveTurn: &copy, ResponseRevision: revision, TPS: copy.Metrics.rates(), Position: len(s.Turns) - i, Credits: turnCredits(s, s.Turns[i], sessions, rules), TTFT: first})
	}
	return out, true
}
func (m *liveMonitor) responses(id, turnID string, policies ...liveQuotaRules) ([]liveResponse, bool) {
	return m.responsePage(id, turnID, 0, 0, policies...)
}

// End is the inclusive forward response number, zero means latest. Keep
// chronological order and the full unpaged result for existing API clients.
func (m *liveMonitor) responsePage(id, turnID string, end, limit int, policies ...liveQuotaRules) ([]liveResponse, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sessions := m.sessions()
	f := sessions[id]
	if f == nil {
		return nil, false
	}
	t := f.session.turnsByID[turnID]
	if t == nil {
		return nil, false
	}
	if end <= 0 || end > len(t.Responses) {
		end = len(t.Responses)
	}
	start := 0
	if limit > 0 {
		start = max(0, end-limit)
	}
	rows := make([]liveResponse, end-start)
	rules := m.withTierFallbacks(creditRules(policies))
	for i := range rows {
		rows[i] = t.responseAt(start + i)
		m.enrichTiming(f.session, t, &rows[i])
		fillResponseServiceTier(f.session, &rows[i], sessions, rules.TierFallbacks)
		priceResponse(&rows[i], rules)
	}
	return rows, true
}
func (m *liveMonitor) allResponses(id string, window int) ([]liveResponse, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.sessions()[id]
	if f == nil {
		return nil, false
	}
	f.requestWindow(window)
	result := []liveResponse{}
	for _, t := range f.session.Turns[windowStart(f.session, window):] {
		for i := range t.Responses {
			r := t.responseAt(i)
			m.enrichTiming(f.session, t, &r)
			result = append(result, r)
		}
	}
	return result, true
}
