package codextps

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// No exporter, proxy, Codex setting or request hook is installed. SQLite is opened
// read-only, without a busy wait or a long-running read transaction.
type liveFirstToken struct {
	Seconds   float64 `json:"seconds"`
	Source    string  `json:"source"`
	Estimated bool    `json:"estimated"`
	Assumed   bool    `json:"assumed"`
	// Retained for API/CSV compatibility; the upper-bound fallback is retired.
	UpperBound bool   `json:"upper_bound"`
	Note       string `json:"note"`
}

type liveTimingEvent struct {
	id                          int64
	at                          time.Time
	process, thread, turn, kind string
	status                      int
	cached                      bool
	diagnostic                  *liveWSDiagnostic
}

type liveTimingReader struct {
	path           string
	db             *sql.DB
	lastRead       time.Time
	latest, oldest int64
	historyFrom    time.Time
	historyDone    bool
	reset          bool
	backfillNext   bool
	missing        bool
}

var timingThread = regexp.MustCompile(`\bthread_id[=:]\s*"?([0-9a-fA-F-]{36})`)
var timingTurn = regexp.MustCompile(`\bturn_id[=:]\s*"?([0-9a-fA-F-]{36})`)
var timingStatus = regexp.MustCompile(`\bstatus[=:]\s*(\d{3})\b`)
var timingWSRequest = regexp.MustCompile(`\b(?:model_client\.stream_responses_websocket|responses_websocket\.stream_request)\b`)
var timingHTTPRequest = regexp.MustCompile(`\b(?:model_client\.stream_responses_api|responses\.stream_request|responses\.stream)\b`)
var timingWarmup = regexp.MustCompile(`\b(?:websocket\.)?warmup"?\s*[=:]\s*"?true\b|\bgenerate"?\s*[=:]\s*"?false\b`)

func timingField(pattern *regexp.Regexp, body string) string {
	if match := pattern.FindStringSubmatch(body); len(match) == 2 {
		return match[1]
	}
	return ""
}

func (r *liveTimingReader) close() {
	if r != nil && r.db != nil {
		_ = r.db.Close()
	}
}

func (r *liveTimingReader) read(now, since time.Time) ([]liveTimingEvent, error) {
	if now.Sub(r.lastRead) < time.Second {
		return nil, nil
	}
	r.lastRead = now
	if r.db == nil {
		if _, err := os.Stat(r.path); err != nil {
			if os.IsNotExist(err) {
				r.missing = true
				return nil, nil
			}
			return nil, err
		}
		r.missing = false
		absolute, err := filepath.Abs(r.path)
		if err != nil {
			return nil, err
		}
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
		if filepath.VolumeName(absolute) != "" && !strings.HasPrefix(u.Path, "/") {
			u.Path = "/" + u.Path
		}
		q := u.Query()
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(1)")
		q.Add("_pragma", "busy_timeout(0)")
		u.RawQuery = q.Encode()
		r.db, err = sql.Open("sqlite", u.String())
		if err != nil {
			return nil, err
		}
		r.db.SetMaxOpenConns(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var maximum int64
	if err := r.db.QueryRowContext(ctx, "SELECT coalesce(max(id),0) FROM logs").Scan(&maximum); err != nil {
		return nil, err
	}
	if maximum < r.latest { // A replaced/rotated database has a new ID sequence.
		r.latest, r.oldest, r.historyDone = 0, 0, false
		r.reset = true
	}
	if r.historyFrom.IsZero() || since.Before(r.historyFrom) {
		r.historyFrom, r.historyDone = since, false
		if r.oldest == 0 {
			r.latest = 0
		}
	}
	const fields = `SELECT id,ts,ts_nanos,coalesce(process_uuid,''),coalesce(thread_id,''),target,coalesce(level,''),substr(coalesce(feedback_log_body,''),1,8192) FROM logs WHERE (target IN ('codex_http_client::request','codex_http_client::client','codex_api::endpoint::responses_websocket','feedback_tags','codex_core::client','codex_api::sse::responses') OR (target IN ('codex_core::codex','codex_core::responses_retry') AND level IN ('WARN','ERROR'))) AND ts >= ?`
	query, args := "", []any{since.Unix()}
	forward := r.latest > 0 && maximum > r.latest
	if forward && r.backfillNext && !r.historyDone && r.oldest > 0 {
		forward = false
	}
	if forward {
		r.backfillNext = true
		query = fields + " AND id > ? AND id <= ? ORDER BY id LIMIT 128"
		args = append(args, r.latest, maximum)
	} else if r.latest == 0 {
		// Page by the same immutable key as the cursor. Log timestamps can be
		// out of insertion order across processes and delayed batches.
		query = fields + " AND id <= ? ORDER BY id DESC LIMIT 128"
		args = append(args, maximum)
	} else if !r.historyDone && r.oldest > 0 {
		query = fields + " AND id < ? ORDER BY id DESC LIMIT 128"
		args = append(args, r.oldest)
	} else {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []liveTimingEvent{}
	count, oldest, newest := 0, int64(0), int64(0)
	for rows.Next() {
		var event liveTimingEvent
		var seconds, nanos int64
		var target, level, body string
		if err := rows.Scan(&event.id, &seconds, &nanos, &event.process, &event.thread, &target, &level, &body); err != nil {
			return nil, err
		}
		count++
		if oldest == 0 || event.id < oldest {
			oldest = event.id
		}
		if event.id > newest {
			newest = event.id
		}
		event.at = time.Unix(seconds, nanos)
		// Regexp submatches alias body. Keep the IDs, not the full log line.
		if event.thread == "" {
			event.thread = strings.Clone(timingField(timingThread, body))
		}
		event.turn = strings.Clone(timingField(timingTurn, body))
		requestTags := target == "feedback_tags" || target == "codex_api::sse::responses"
		wsRequest, httpRequest := requestTags && timingWSRequest.MatchString(body), requestTags && timingHTTPRequest.MatchString(body)
		switch {
		case (wsRequest || httpRequest) && timingWarmup.MatchString(body):
			// generate=false / warmup is not an inference request.
			continue
		case wsRequest && httpRequest:
			event.kind = "mixed_request"
		case wsRequest:
			event.kind = "websocket_request"
		case httpRequest:
			event.kind = "http_request"
		case target == "codex_core::client" && strings.Contains(body, "falling back to HTTP"):
			event.kind = "http_fallback"
		case target == "codex_http_client::request" && strings.Contains(body, "Compressed request body with zstd"):
			event.kind = "compressed"
		case target == "codex_http_client::client":
			status := timingField(timingStatus, body)
			event.status, _ = strconv.Atoi(status)
			if event.status != 0 {
				event.kind = "headers"
			}
		case target == "codex_api::endpoint::responses_websocket":
			// Endpoint/handshake messages alone do not confirm request transport.
			event.kind = "websocket_connection"
		}
		event.diagnostic = parseWSDiagnostic(event, target, level, body)
		// Raw log bodies (including HTTP headers) never enter the API or cache.
		if event.kind != "" || event.diagnostic != nil {
			result = append(result, event)
		}
	}
	readErr := rows.Err()
	if readErr != nil && (count == 0 || !errors.Is(readErr, context.DeadlineExceeded)) {
		return nil, readErr
	}
	if forward {
		if count < 128 && readErr == nil {
			r.latest = maximum
		} else {
			r.latest = newest
		}
	} else {
		r.backfillNext = false
		if r.latest == 0 {
			r.latest = maximum
		}
		if oldest > 0 {
			r.oldest = oldest
		}
		r.historyDone = count < 128 && readErr == nil
	}
	return result, nil
}

type liveTimingIndex struct {
	revision          uint64
	orphanCorrections uint64
	threadRevisions   map[string]uint64
	threadCorrections map[string]uint64
	fallbackThreads   map[string]bool
	threads           map[string][]liveTimingEvent
	headers           map[string][]liveTimingEvent
	pending           bool
	unavailable       bool
}

func (x *liveTimingIndex) add(events []liveTimingEvent) {
	if len(events) == 0 {
		return
	}
	if x.threads == nil {
		x.threads = map[string][]liveTimingEvent{}
		x.headers = map[string][]liveTimingEvent{}
		x.threadRevisions = map[string]uint64{}
		x.threadCorrections = map[string]uint64{}
		x.fallbackThreads = map[string]bool{}
	}

	// Search the existing ordered slices directly. Only out-of-order appends
	// need a temporary lookup until this batch is sorted, not a second
	// permanent copy of every event and a formatted key for its lifetime.
	dirtyThreads, dirtyHeaders := map[string]int{}, map[string]int{}
	pending := map[liveTimingKey]int{}
	for _, e := range events {
		if e.kind == "" || (e.thread == "" && e.kind != "headers") {
			continue
		}
		e.diagnostic = nil
		groups, dirty, id := x.threads, dirtyThreads, e.thread
		if e.thread == "" {
			groups, dirty, id = x.headers, dirtyHeaders, e.process
		}
		group := groups[id]
		// Native observations repeat the same UUIDs in nearly every row.
		if len(group) != 0 {
			last := &group[len(group)-1]
			e.thread = last.thread
			if e.process == last.process {
				e.process = last.process
			}
			if e.turn == last.turn {
				e.turn = last.turn
			}
		}
		n, unordered := dirty[id]
		if !unordered {
			n = len(group)
		}
		key := timingEventKey(e)
		pos, found := pending[key]
		if !found && n > 0 && !e.at.After(group[n-1].at) {
			pos = sort.Search(n, func(i int) bool { return !group[i].at.Before(e.at) })
			for ; pos < n && group[pos].at.Equal(e.at); pos++ {
				if timingEventKey(group[pos]) == key {
					found = true
					break
				}
			}
		}
		if found {
			old := group[pos]
			// A retained observation cannot supersede native evidence.
			if old == e || (!old.cached && e.cached) {
				continue
			}
			group[pos] = e
			if e.thread == "" {
				x.orphanCorrections++
			} else {
				x.threadCorrections[e.thread]++
			}
		} else {
			if !unordered && n > 0 {
				last := group[n-1]
				unordered = last.at.After(e.at) || (last.at.Equal(e.at) && last.id > e.id)
				if unordered {
					dirty[id] = n
				}
			}
			if unordered {
				pending[key] = len(group)
			}
			groups[id] = append(group, e)
		}
		x.revision++
		if e.thread != "" {
			x.threadRevisions[e.thread] = x.revision
			if e.kind == "http_fallback" {
				x.fallbackThreads[e.thread] = true
			}
		}
	}
	for index, dirty := range []map[string]int{dirtyThreads, dirtyHeaders} {
		for key := range dirty {
			group := x.threads[key]
			if index == 1 {
				group = x.headers[key]
			}
			sort.Slice(group, func(i, j int) bool {
				if group[i].at.Equal(group[j].at) {
					return group[i].id < group[j].id
				}
				return group[i].at.Before(group[j].at)
			})
		}
	}
}

func timingRange(events []liveTimingEvent, start, end time.Time) []liveTimingEvent {
	if end.Before(start) || len(events) == 0 {
		return nil
	}
	i := sort.Search(len(events), func(i int) bool { return !events[i].at.Before(start) })
	j := sort.Search(len(events), func(i int) bool { return events[i].at.After(end) })
	return events[i:j]
}

func (m *liveMonitor) enrichTiming(s *liveSession, turn *liveTurn, r *liveResponse) {
	m.fillTransport(s, turn, r)
	if r.Seconds > 0 {
		sample := ResponseSample{ElapsedSeconds: r.Seconds, OutputTokens: r.Tokens.Output, ReasoningOutputTokens: r.Tokens.Reasoning, VisibleOutputTokens: r.Tokens.Visible}
		output, visible, reasoning := sample.EffectiveTPS(), sample.VisibleTPS(), sample.ReasoningTPS()
		r.TPS = liveRates{Output: &output, Visible: &visible, Reasoning: &reasoning, Perceived: &output}
	} else {
		r.TimingNote = "缺少可靠响应边界；保留 token，TPS 不可用"
	}
	if r.TTFT != nil && !r.TTFT.Estimated && r.applyFirstToken() {
		return
	}
	if r.StartedAt.IsZero() || r.CompletedAt.IsZero() || r.Seconds <= 0 {
		r.assumeFirstOnly(turn, "响应时间边界不完整。")
		return
	}
	if r.Transport == "websocket" || r.Transport == "mixed" {
		r.assumeFirstOnly(turn, "请求协议证据为 WebSocket 或混合路径，不把通用 HTTP 日志分配为本次首 Token 计时。")
		return
	}
	// Provider engine/cumulative timing is diagnostic data. It has neither a
	// client first-content timestamp nor a verified rollout response identity,
	// so it must not alter TTFT, transport attribution or generation TPS.
	var requests []liveTimingEvent
	for _, e := range timingRange(m.timings.threads[s.ID], r.StartedAt, r.CompletedAt) {
		if e.kind == "compressed" && (e.turn == "" || e.turn == turn.ID) {
			requests = append(requests, e)
		}
	}
	if len(requests) == 0 {
		r.assumeFirstOnly(turn, "未记录可归属的逐次首 Token 或 HTTP 压缩计时。")
		return
	}
	first := requests[0]
	var header *liveTimingEvent
	for _, e := range timingRange(m.timings.threads[s.ID], first.at, r.CompletedAt) {
		if e.kind == "headers" && e.status == 200 && e.process == first.process && e.turn == turn.ID {
			copy := e
			header = &copy // last successful attempt includes retry wait
		}
	}
	value := liveFirstToken{Estimated: true, Source: "request_headers", Note: "同进程、同对话、同轮次，压缩日志→HTTP 200 响应头；尚不含响应头后的首 token 等待。"}
	if header != nil {
		value.Seconds = header.at.Sub(first.at).Seconds()
		if len(requests) > 1 {
			value.Note += "包含本次响应内多次尝试的等待。"
		}
	} else {
		// Older clients can omit the header's thread span. A sole successful
		// candidate in the response bounds is usable as an explicit estimate.
		candidates := []liveTimingEvent{}
		for _, e := range timingRange(m.timings.headers[first.process], first.at, r.CompletedAt) {
			if e.status == 200 {
				candidates = append(candidates, e)
			}
		}
		if len(candidates) == 1 {
			value.Seconds = candidates[0].at.Sub(first.at).Seconds()
			value.Source, value.Note = "request_headers_temporal", "响应头缺少对话标识，使用同进程、本响应边界内唯一 HTTP 200 响应头估算。"
		} else {
			// A compression timestamp still provides an observed lower bound:
			// the first token cannot precede preparation of its own request.
			value.Seconds = first.at.Sub(r.StartedAt).Seconds()
			value.Source, value.Note = "request_preparation", "仅有压缩日志可归属：使用响应开始→请求压缩的已知等待下限；响应头缺失或未能唯一归属，未把其他请求强行配对。"
		}
	}
	if value.Seconds < 0 {
		return
	}
	r.TTFT = &value
	if !r.applyFirstToken() {
		r.assumeFirstOnly(turn, "HTTP 日志估值与本次响应时间不一致，未将其用于扣除等待。")
	}
}

// The user's provisional policy: keep attributable request timings; otherwise
// use the native turn TTFT only for its first response and assume zero later.
// The native clock starts at task launch, so wall-clock log offsets can only
// approximate its conversion to the first response's duration origin.
func (r *liveResponse) assumeFirstOnly(turn *liveTurn, reason string) {
	first := len(turn.Responses) > 0 && r.Index == turn.Responses[0].Index
	if first && turn.TimeToFirstTokenMS != nil && *turn.TimeToFirstTokenMS >= 0 && !turn.StartedAt.IsZero() && !r.StartedAt.IsZero() {
		offset := max(0, r.StartedAt.Sub(turn.StartedAt).Seconds())
		wait := max(0, float64(*turn.TimeToFirstTokenMS)/1000-offset)
		if r.Seconds > wait {
			r.TTFT = &liveFirstToken{Seconds: wait, Source: "turn_first_token", Estimated: true, Note: reason + "按每轮仅首次计入 TTFT 的约定，使用轮次原生 TTFT 并扣除任务开始至首响应开始的日志时间差近似换算；原生计时从任务启动开始，此值不是逐请求实测。"}
			r.applyFirstToken()
			return
		}
		reason += "轮次原生 TTFT 无法与首响应耗时一致换算。"
	}
	source, note := "subsequent_assumed_zero", "按每轮仅首次计入 TTFT 的临时约定，后续响应暂按 0；并非实测为零，实际 TPS 据此估算并等于可见 TPS。"
	if first {
		source, note = "first_missing_assumed_zero", "首次响应缺少可用首 Token 计时，暂按 0 估算；并非实测为零。"
		if turn.Status == "active" {
			source, note = "first_pending_assumed_zero", "首次响应的轮次原生 TTFT 尚未上报，暂按 0 估算；轮次完成并上报后自动更新。"
		}
	}
	r.TTFT = &liveFirstToken{Source: source, Estimated: true, Assumed: true, Note: reason + note}
	r.applyFirstToken()
}

func (r *liveResponse) applyFirstToken() bool {
	if r.TTFT.Source == "request_headers" || r.TTFT.Source == "request_headers_temporal" {
		upper := r.FirstOutputAt.Sub(r.StartedAt).Seconds()
		if !r.FirstOutputAt.IsZero() && r.TTFT.Seconds > upper+.001 {
			return false
		}
	}
	r.GenerationSeconds = r.Seconds - r.TTFT.Seconds
	if r.GenerationSeconds <= 0 {
		r.GenerationSeconds = 0
		return false
	}
	r.TPS.Actual = ratio(float64(r.Tokens.Output), r.GenerationSeconds)
	r.TPS.ActualEstimated = r.TTFT.Estimated
	r.TPS.ActualRange = false
	r.GenerationMinSeconds, r.GenerationMaxSeconds = r.GenerationSeconds, r.GenerationSeconds
	r.TPS.ActualMin, r.TPS.ActualMax = r.TPS.Actual, r.TPS.Actual
	if r.TTFT.Source == "request_preparation" {
		r.setActualBounds(0, r.GenerationSeconds)
	}
	return true
}

func (r *liveResponse) setActualBounds(minimum, maximum float64) {
	r.GenerationMinSeconds, r.GenerationMaxSeconds = max(0, minimum), maximum
	r.GenerationSeconds = 0
	r.TPS.Actual, r.TPS.ActualRange, r.TPS.ActualEstimated = nil, true, true
	r.TPS.ActualMin = ratio(float64(r.Tokens.Output), maximum)
	r.TPS.ActualMax = ratio(float64(r.Tokens.Output), minimum)
}

type liveTurnTimingKey struct {
	Responses, Events               int
	Status, ReadError               string
	Orphan                          liveOrphanStamp
	FirstToken                      *int64
	Corrections                     uint64
	HasEvents, Pending, Unavailable bool
}

type liveTurnTiming struct {
	key       liveTurnTimingKey
	through   time.Time
	consensus bool
	metrics   liveMetrics
	revision  uint64
}

// Called under m.mu. Rollout responses are append-only for the lifetime of a
// turn. Later log inserts only affect it through its evidence horizon, while a
// correction to an existing native/cache observation invalidates the thread.
func turnTimingEnd(s *liveSession, turn *liveTurn) time.Time {
	end := turn.EndedAt
	if end.IsZero() {
		end = s.UpdatedAt
	}
	return maxTime(end, turn.lastEvidence)
}

func (m *liveMonitor) turnTimingKey(s *liveSession, turn *liveTurn) liveTurnTimingKey {
	end := turnTimingEnd(s, turn)
	thread := m.timings.threads[s.ID]
	return liveTurnTimingKey{
		Responses: len(turn.Responses), Status: turn.Status, FirstToken: turn.TimeToFirstTokenMS,
		Events:    sort.Search(len(thread), func(i int) bool { return thread[i].at.After(end) }),
		HasEvents: len(thread) != 0, Corrections: m.timings.threadCorrections[s.ID],
		Orphan: m.timings.orphanStampBefore(end), ReadError: m.timingError,
		Pending: m.timings.pending, Unavailable: m.timings.unavailable,
	}
}

// Late evidence can revise old requests. For an append, compare the evidence
// up to the old horizon as well as the count across the entire turn when a
// missing request was inferred using the turn's overall transport.
func (m *liveMonitor) reusableTiming(s *liveSession, old, next liveTurnTimingKey, through time.Time, consensus bool) bool {
	if old == next {
		return true
	}
	if next.Responses < old.Responses || (consensus && next.Events != old.Events) {
		return false
	}
	thread := m.timings.threads[s.ID]
	next.Responses = old.Responses
	next.Events = sort.Search(len(thread), func(i int) bool { return thread[i].at.After(through) })
	next.Orphan = m.timings.orphanStampBefore(through)
	return old == next
}

func usesTurnConsensus(r *liveResponse) bool {
	return r.Transport == "unknown" || strings.HasPrefix(r.TransportSource, "turn_consensus")
}

func (m *liveMonitor) timedTurn(s *liveSession, turn *liveTurn) liveMetrics {
	key := m.turnTimingKey(s, turn)
	prev := turn.timing
	if prev != nil && prev.key == key {
		return prev.metrics
	}
	start := 0
	metrics := liveMetrics{}
	consensus := false
	if prev != nil && m.reusableTiming(s, prev.key, key, prev.through, prev.consensus) {
		start, metrics, consensus = prev.key.Responses, prev.metrics, prev.consensus
		if start == len(turn.Responses) {
			prev.key, prev.through = key, turnTimingEnd(s, turn)
			return metrics
		}
	}
	for i := start; i < len(turn.Responses); i++ {
		r := turn.responseAt(i)
		m.enrichTiming(s, turn, &r)
		consensus = consensus || usesTurnConsensus(&r)
		metrics.add(r)
	}
	m.turnRevision++
	turn.timing = &liveTurnTiming{key: key, metrics: metrics, revision: m.turnRevision, through: turnTimingEnd(s, turn), consensus: consensus}
	return metrics
}

func (m *liveMonitor) pollTiming(now time.Time) {
	since := now.AddDate(0, 0, -max(7, m.days))
	m.mu.RLock()
	if !m.trendSince.IsZero() && m.trendSince.Before(since) {
		since = m.trendSince
	}
	if !m.wsDiagnosticSince.IsZero() && m.wsDiagnosticSince.Before(since) {
		since = m.wsDiagnosticSince
	}
	m.mu.RUnlock()
	if m.timingReader == nil {
		m.timingReader = &liveTimingReader{path: filepath.Join(m.home, "logs_2.sqlite")}
	}
	if now.Sub(m.timingReader.lastRead) < time.Second {
		return
	}
	events, err := m.timingReader.read(now, since)
	if m.transportCache == nil {
		m.transportCache = &liveTransportCache{}
	}
	retained, cacheErr := m.transportCache.sync(m.home, events)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.timingError = ""
	} else {
		m.timingError = "首 Token 本地日志读取暂不可用: " + err.Error()
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		m.addError("首 Token 本地日志读取暂不可用: " + err.Error())
	}
	if m.timingReader.reset {
		// A database replacement does not invalidate previously observed native
		// request protocols. Timestamp/process keyed observations do not collide.
		m.timingReader.reset = false
	}
	if cacheErr != nil {
		m.addError("本机协议索引缓存不可用：" + cacheErr.Error())
	}
	m.timings.add(retained)
	m.timings.add(events)
	m.addWSDiagnostics(events)
	m.timings.pending = !m.timingReader.historyDone && !m.timingReader.missing
	m.timings.unavailable = m.timingReader.missing
}
