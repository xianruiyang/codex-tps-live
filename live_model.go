package codextps

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// The live reader reuses codex-tps' response classification and ResponseSample
// timing model, but keeps untimed usage as well. Missing timing is never zero TPS.
type liveTokens struct {
	Input      int64 `json:"input"`
	Cached     int64 `json:"cached"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
	Visible    int64 `json:"visible"`
}

func tokensFrom(m map[string]any) liveTokens {
	x := liveTokens{Input: integer(m, "input_tokens"), Cached: integer(m, "cached_input_tokens"), CacheWrite: integer(m, "cache_write_input_tokens"), Output: integer(m, "output_tokens"), Reasoning: integer(m, "reasoning_output_tokens")}
	x.Visible = max(0, x.Output-x.Reasoning)
	return x
}
func (x *liveTokens) add(y liveTokens) {
	x.Input += y.Input
	x.Cached += y.Cached
	x.CacheWrite += y.CacheWrite
	x.Output += y.Output
	x.Reasoning += y.Reasoning
	x.Visible += y.Visible
}
func (x liveTokens) delta(y liveTokens) (liveTokens, bool) {
	z := liveTokens{Input: x.Input - y.Input, Cached: x.Cached - y.Cached, CacheWrite: x.CacheWrite - y.CacheWrite, Output: x.Output - y.Output, Reasoning: x.Reasoning - y.Reasoning}
	ok := z.Input >= 0 && z.Cached >= 0 && z.CacheWrite >= 0 && z.Output >= 0 && z.Reasoning >= 0
	z.Visible = max(0, z.Output-z.Reasoning)
	return z, ok
}
func (x liveTokens) empty() bool {
	return x.Input == 0 && x.Cached == 0 && x.CacheWrite == 0 && x.Output == 0 && x.Reasoning == 0
}

type liveMetrics struct {
	Transports           liveTransportSummary `json:"transports"`
	Tokens               liveTokens           `json:"tokens"`
	TimedTokens          liveTokens           `json:"timed_tokens"`
	Seconds              float64              `json:"response_seconds"`
	Responses            int                  `json:"responses"`
	TimedResponses       int                  `json:"timed_responses"`
	ActualTokens         int64                `json:"actual_tokens"`
	ActualSeconds        float64              `json:"actual_seconds"`
	ActualResponses      int                  `json:"actual_responses"`
	EstimatedResponses   int                  `json:"estimated_responses"`
	AssumedResponses     int                  `json:"assumed_responses"`
	RangeResponses       int                  `json:"range_responses"`
	GenerationMinSeconds float64              `json:"generation_min_seconds"`
	GenerationMaxSeconds float64              `json:"generation_max_seconds"`
}

func (m *liveMetrics) add(r liveResponse) {
	m.Transports.add(r)
	m.Tokens.add(r.Tokens)
	m.Responses++
	if r.Seconds > 0 {
		m.TimedTokens.add(r.Tokens)
		m.Seconds += r.Seconds
		m.TimedResponses++
		if r.GenerationMaxSeconds > 0 {
			m.GenerationMinSeconds += r.GenerationMinSeconds
			m.GenerationMaxSeconds += r.GenerationMaxSeconds
		} else {
			m.GenerationMaxSeconds += r.Seconds
		}
		if r.TPS.ActualRange || r.TPS.Actual == nil {
			m.RangeResponses++
		}
	}
	if r.GenerationSeconds > 0 && r.TPS.Actual != nil {
		m.ActualTokens += r.Tokens.Output
		m.ActualSeconds += r.GenerationSeconds
		m.ActualResponses++
		if r.TTFT != nil && r.TTFT.Estimated {
			m.EstimatedResponses++
		}
		if r.TTFT != nil && r.TTFT.Assumed {
			m.AssumedResponses++
		}
	}
}

func (m *liveMetrics) merge(other liveMetrics) {
	m.Transports.merge(other.Transports)
	m.Tokens.add(other.Tokens)
	m.TimedTokens.add(other.TimedTokens)
	m.Seconds += other.Seconds
	m.Responses += other.Responses
	m.TimedResponses += other.TimedResponses
	m.ActualTokens += other.ActualTokens
	m.ActualSeconds += other.ActualSeconds
	m.ActualResponses += other.ActualResponses
	m.EstimatedResponses += other.EstimatedResponses
	m.AssumedResponses += other.AssumedResponses
	m.RangeResponses += other.RangeResponses
	m.GenerationMinSeconds += other.GenerationMinSeconds
	m.GenerationMaxSeconds += other.GenerationMaxSeconds
}
func ratio(n float64, d float64) *float64 {
	if d <= 0 {
		return nil
	}
	v := n / d
	return &v
}

type liveRates struct {
	Output          *float64 `json:"output"`
	Visible         *float64 `json:"visible"`
	Reasoning       *float64 `json:"reasoning"`
	Perceived       *float64 `json:"perceived"`
	Actual          *float64 `json:"actual"`
	ActualEstimated bool     `json:"actual_estimated"`
	ActualMin       *float64 `json:"actual_min"`
	ActualMax       *float64 `json:"actual_max"`
	ActualRange     bool     `json:"actual_range"`
}

func (m liveMetrics) rates() liveRates {
	rates := liveRates{Output: ratio(float64(m.TimedTokens.Output), m.Seconds), Visible: ratio(float64(m.TimedTokens.Visible), m.Seconds), Reasoning: ratio(float64(m.TimedTokens.Reasoning), m.Seconds), Perceived: ratio(float64(m.TimedTokens.Output), m.Seconds), Actual: ratio(float64(m.ActualTokens), m.ActualSeconds), ActualEstimated: m.EstimatedResponses > 0 || m.RangeResponses > 0, ActualMin: ratio(float64(m.TimedTokens.Output), m.GenerationMaxSeconds), ActualMax: ratio(float64(m.TimedTokens.Output), m.GenerationMinSeconds), ActualRange: m.RangeResponses > 0}
	if rates.ActualRange {
		rates.Actual = nil
	}
	return rates
}

type liveResponse struct {
	Index                int              `json:"index"`
	TurnIndex            int              `json:"turn_index"`
	TurnID               string           `json:"turn_id"`
	Model                string           `json:"model"`
	Effort               string           `json:"effort"`
	ServiceTier          string           `json:"service_tier"`
	ServiceTierSource    string           `json:"service_tier_source,omitempty"`
	StartedAt            time.Time        `json:"started_at"`
	CompletedAt          time.Time        `json:"completed_at"`
	FirstOutputAt        time.Time        `json:"first_output_at"`
	RecordedAt           time.Time        `json:"recorded_at"`
	Seconds              float64          `json:"seconds"`
	Tokens               liveTokens       `json:"tokens"`
	TPS                  liveRates        `json:"tps"`
	TimingNote           string           `json:"timing_note,omitempty"`
	Credits              *liveCreditUsage `json:"credits,omitempty"`
	quotaPlanType        string
	TTFT                 *liveFirstToken `json:"ttft,omitempty"`
	GenerationSeconds    float64         `json:"generation_seconds"`
	GenerationMinSeconds float64         `json:"generation_min_seconds"`
	GenerationMaxSeconds float64         `json:"generation_max_seconds"`
	Transport            string          `json:"transport"`
	TransportSource      string          `json:"transport_source"`
	TransportFallback    bool            `json:"transport_fallback"`
	TransportInferred    bool            `json:"transport_inferred"`
	TransportNote        string          `json:"transport_note"`
}

// Store only facts from the rollout. Rates, inferred transport, credits and
// TTFT estimates depend on current evidence and are built for readers.
type recordedResponse struct {
	Index                                             int
	StartedAt, CompletedAt, FirstOutputAt, RecordedAt time.Time
	Seconds                                           float64
	Tokens                                            liveTokens
	native                                            *liveFirstToken
	model                                             *responseModel
}

type responseModel struct {
	name, effort, tier, plan string
}

func (t *liveTurn) appendResponse(r liveResponse) {
	model := responseModel{r.Model, r.Effort, r.ServiceTier, r.quotaPlanType}
	var shared *responseModel
	if n := len(t.Responses); n > 0 {
		prior := &t.Responses[n-1]
		if r.RecordedAt.Before(prior.RecordedAt) {
			t.unorderedResponses = true
		}
		if *prior.model == model {
			shared = prior.model
		}
	}
	if shared == nil {
		shared = new(responseModel)
		*shared = model
	}
	t.Responses = append(t.Responses, recordedResponse{
		Index: r.Index, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt, FirstOutputAt: r.FirstOutputAt,
		RecordedAt: r.RecordedAt, Seconds: r.Seconds, Tokens: r.Tokens, native: r.TTFT, model: shared,
	})
}

func (t *liveTurn) responseAt(i int) liveResponse {
	row := &t.Responses[i]
	m := row.model
	return liveResponse{
		Index: row.Index, TurnIndex: i + 1, TurnID: t.ID, Model: m.name, Effort: m.effort, ServiceTier: m.tier,
		ServiceTierSource: loggedServiceTierSource(m.tier), quotaPlanType: m.plan,
		StartedAt: row.StartedAt, CompletedAt: row.CompletedAt, FirstOutputAt: row.FirstOutputAt,
		RecordedAt: row.RecordedAt, Seconds: row.Seconds, Tokens: row.Tokens, TTFT: row.native,
	}
}

type liveTurn struct {
	ID                 string             `json:"id"`
	Number             int                `json:"number"`
	Title              string             `json:"title"`
	Model              string             `json:"model"`
	Effort             string             `json:"effort"`
	ServiceTier        string             `json:"service_tier"`
	ServiceTierSource  string             `json:"service_tier_source,omitempty"`
	Status             string             `json:"status"`
	StartedAt          time.Time          `json:"started_at"`
	EndedAt            time.Time          `json:"ended_at"`
	TimeToFirstTokenMS *int64             `json:"time_to_first_token_ms"`
	Metrics            liveMetrics        `json:"metrics"`
	Responses          []recordedResponse `json:"-"`
	lastEvidence       time.Time
	trendID            uint64
	unorderedResponses bool
	timing             *liveTurnTiming
	credits            *liveTurnCredits
}
type liveSession struct {
	ID                  string
	metadataSet         bool
	legacyID            string
	hasInheritedMeta    bool
	inheritedContext    bool
	Title               string
	CWD                 string
	ParentID            string
	AgentNickname       string
	AgentRole           string
	AgentPath           string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	LastResponseAt      time.Time
	Turns               []*liveTurn
	Metrics             liveMetrics
	Warnings            []string
	turnsByID           map[string]*liveTurn
	current             *liveTurn
	model, effort       string
	configuredEffort    string
	serviceTier         string
	serviceTiers        []liveTierSetting
	start, generatedEnd *time.Time
	firstGenerated      *time.Time
	sawStart            bool
	lastTotal           *liveTokens
	lastUsageKey        string
	quotaPending        []liveQuotaRecord
	trendRevision       uint64
	instance            uint64
}

// Re-reading a file can replace a session with the same thread ID and offsets.
// Cache its identity without keeping the old turns and responses alive.
var liveSessionInstance atomic.Uint64

func newLiveSession(id string) *liveSession {
	return &liveSession{ID: id, instance: liveSessionInstance.Add(1), turnsByID: map[string]*liveTurn{}, Turns: []*liveTurn{}, Warnings: []string{}}
}
func (s *liveSession) agentName() string {
	name := strings.TrimRight(s.AgentPath, "/")
	if name != "" {
		return name[strings.LastIndex(name, "/")+1:]
	}
	return s.AgentNickname
}
func (s *liveSession) warn(message string) {
	for _, old := range s.Warnings {
		if old == message {
			return
		}
	}
	if len(s.Warnings) < 12 {
		s.Warnings = append(s.Warnings, message)
	}
}
func shortText(text string, length int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) > length {
		return string(r[:length]) + "…"
	}
	return string(r)
}
func messageText(p map[string]any) string {
	if v, ok := p["message"].(string); ok {
		return v
	}
	if v, ok := p["content"].(string); ok {
		return v
	}
	parts, _ := p["content"].([]any)
	for _, part := range parts {
		if m, ok := part.(map[string]any); ok {
			if text, ok := m["text"].(string); ok && text != "" {
				return text
			}
		}
	}
	return ""
}
func (s *liveSession) turn(id string, at time.Time) *liveTurn {
	if id == "" {
		id = "unattributed"
	}
	if t := s.turnsByID[id]; t != nil {
		s.current = t
		return t
	}
	t := &liveTurn{ID: id, Number: len(s.Turns) + 1, Title: "等待用户轮次信息", StartedAt: at, Status: "active"}
	if id == "unattributed" {
		t.Title = "缺少轮次标识的用量"
		t.Status = "unknown"
	}
	s.Turns = append(s.Turns, t)
	s.turnsByID[id] = t
	s.current = t
	return t
}
func (s *liveSession) setTitle(p map[string]any) {
	raw := strings.TrimSpace(messageText(p))
	// Codex persists bootstrap/context envelopes as user-role messages too.
	// Use actual request text for navigation, rather than injected workspace metadata.
	for _, prefix := range []string{"# AGENTS.md instructions", "## Referenced chats with Codex:", "<environment_context>", "<external_codex_apps_open_page>", "<send_user_message_question_reply>", "<recommended_plugins>", "<permissions instructions>", "<skills_instructions>", "<codex_apps_"} {
		if strings.HasPrefix(raw, prefix) {
			return
		}
	}
	text := shortText(raw, 100)
	if text == "" {
		return
	}
	if s.current != nil && s.current.Title == "等待用户轮次信息" {
		s.current.Title = text
	}
	if s.Title == "" {
		s.Title = text
	}
}

type liveLogEntry struct {
	line    int
	at      time.Time
	kind    string
	payload map[string]any
	warning string
}

// Long tool results, images, reasoning and context envelopes dominate large
// rollouts. Decode only the fields used for response boundaries in those rows.
// Keep the full decoder for titles, metadata, counters and settings.
func decodeLiveEntry(line []byte, lineNumber int) liveLogEntry {
	if len(line) >= 2048 {
		var header struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type   string `json:"type"`
				Role   string `json:"role"`
				TurnID string `json:"turn_id"`
				Model  string `json:"model"`
				Effort string `json:"effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &header) == nil {
			p := header.Payload
			entry := liveLogEntry{kind: header.Type}
			entry.at, _ = time.Parse(time.RFC3339Nano, header.Timestamp)
			switch header.Type {
			case "turn_context":
				entry.payload = map[string]any{"turn_id": p.TurnID, "model": p.Model, "effort": p.Effort}
				return entry
			case "response_item":
				if p.Role != "user" {
					entry.payload = map[string]any{"type": p.Type, "role": p.Role}
					return entry
				}
			case "event_msg":
				switch p.Type {
				case "thread_settings_applied", "task_started", "task_complete", "turn_aborted", "user_message", "token_count":
				default:
					return entry
				}
			case "session_meta":
			default:
				return entry
			}
		}
	}
	var row map[string]any
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if err := d.Decode(&row); err != nil {
		return liveLogEntry{warning: fmt.Sprintf("当前加载段第 %d 行 JSON 无法解析，已跳过；其余日志继续采集", lineNumber)}
	}
	at, _ := time.Parse(time.RFC3339Nano, textField(row, "timestamp"))
	p, _ := row["payload"].(map[string]any)
	return liveLogEntry{line: lineNumber, at: at, kind: textField(row, "type"), payload: p}
}

func (s *liveSession) consume(entry liveLogEntry) {
	if entry.warning != "" {
		s.warn(entry.warning)
		return
	}
	at, kind, p := entry.at, entry.kind, entry.payload
	if at.IsZero() {
		s.warn("部分日志缺少有效时间戳，无法纳入统计")
		return
	}
	if at.After(s.UpdatedAt) {
		s.UpdatedAt = at
	}
	event := textField(p, "type")
	// Imported histories contain their own task/turn events. Only a setting
	// explicitly addressed to this thread ends that inherited context.
	if s.inheritedContext && kind != "session_meta" {
		if kind != "event_msg" || event != "thread_settings_applied" || textField(p, "thread_id") != s.ID {
			return
		}
		s.inheritedContext = false
	}
	switch {
	case kind == "session_meta":
		s.trendRevision++
		if id := textField(p, "id"); id != "" {
			// Keep the old parser's checkpoint identity solely for history lookup.
			s.legacyID = id
			if s.metadataSet && id != s.ID {
				s.hasInheritedMeta, s.inheritedContext = true, true
				return
			}
			s.ID = id
			s.metadataSet = true
			s.inheritedContext = false
		}
		s.CWD = textField(p, "cwd")
		s.CreatedAt = at
		s.ParentID = textField(p, "parent_thread_id")
		s.AgentNickname = textField(p, "agent_nickname")
		s.AgentRole = textField(p, "agent_role")
		s.AgentPath = textField(p, "agent_path")
		if source, ok := p["source"].(map[string]any); ok {
			if sub, ok := source["subagent"].(map[string]any); ok {
				if spawn, ok := sub["thread_spawn"].(map[string]any); ok {
					if s.ParentID == "" {
						s.ParentID = textField(spawn, "parent_thread_id")
					}
					if s.AgentNickname == "" {
						s.AgentNickname = textField(spawn, "agent_nickname")
					}
					if s.AgentRole == "" {
						s.AgentRole = textField(spawn, "agent_role")
					}
					if s.AgentPath == "" {
						s.AgentPath = textField(spawn, "agent_path")
					}
				}
			}
		}
	case kind == "event_msg" && event == "thread_settings_applied":
		if id := textField(p, "thread_id"); id != "" && id != s.ID {
			return
		}
		settings, _ := p["thread_settings"].(map[string]any)
		s.trendRevision++
		s.applyServiceTier(textField(settings, "service_tier"), at)
		s.configuredEffort = textField(settings, "reasoning_effort")
		if s.configuredEffort != "" && (s.current == nil || s.current.Status != "active") {
			s.effort = s.configuredEffort
		}
	case kind == "event_msg" && event == "task_started":
		s.trendRevision++
		id := textField(p, "turn_id")
		if id == "" {
			id = fmt.Sprintf("local-%d", entry.line)
		}
		if s.current != nil && s.current.ID != id && s.current.Status == "active" {
			s.current.Status = "interrupted"
			s.current.EndedAt = at
		}
		t := s.turn(id, at)
		t.Status = "active"
		if s.configuredEffort != "" {
			s.effort = s.configuredEffort
		}
		t.Effort = s.effort
		t.TimeToFirstTokenMS = nil
		t.ServiceTier = s.serviceTier
		t.ServiceTierSource = loggedServiceTierSource(s.serviceTier)
		s.start, s.generatedEnd, s.firstGenerated = timePointer(at), nil, nil
		s.sawStart = true
	case kind == "turn_context":
		if id := textField(p, "turn_id"); id != "" {
			s.turn(id, at)
		}
		if model := textField(p, "model"); model != "" {
			s.model = model
		}
		if effort := textField(p, "effort"); effort != "" {
			s.effort = effort
		} else if s.configuredEffort != "" {
			s.effort = s.configuredEffort
		}
		if s.current != nil {
			s.current.Model = s.model
			s.current.Effort = s.effort
			s.current.ServiceTier = s.serviceTier
			s.current.ServiceTierSource = loggedServiceTierSource(s.serviceTier)
		}
		if s.generatedEnd == nil {
			s.start = timePointer(at)
		}
	case kind == "event_msg" && (event == "task_complete" || event == "turn_aborted"):
		t := s.current
		if id := textField(p, "turn_id"); id != "" {
			t = s.turnsByID[id]
		}
		if t != nil {
			s.trendRevision++
			t.Status = "completed"
			if event == "turn_aborted" {
				t.Status = "interrupted"
			}
			t.EndedAt = at
			if value, ok := p["time_to_first_token_ms"].(json.Number); ok {
				if milliseconds, err := value.Int64(); err == nil && milliseconds >= 0 {
					t.TimeToFirstTokenMS = &milliseconds
				}
			}
		}
	case kind == "event_msg" && event == "user_message":
		if s.current == nil {
			s.turn("", at)
		}
		s.setTitle(p)
		if s.generatedEnd == nil {
			s.start = timePointer(at)
		}
	case kind == "response_item":
		if textField(p, "role") == "user" {
			if s.current == nil {
				s.turn("", at)
			}
			s.setTitle(p)
		}
		if isGeneratedItem(p) {
			if s.firstGenerated == nil {
				s.firstGenerated = timePointer(at)
			}
			s.generatedEnd = timePointer(at)
		} else if s.generatedEnd == nil && isInputItem(p) {
			s.start = timePointer(at)
		}
	case kind == "event_msg" && event == "token_count":
		previous := s.Metrics.Responses
		s.consumeUsage(p, at)
		s.captureQuota(p, at, previous)
	}
}
func textField(m map[string]any, key string) string { v, _ := m[key].(string); return v }
func (s *liveSession) consumeUsage(p map[string]any, at time.Time) {
	info, _ := p["info"].(map[string]any)
	if info == nil {
		return
	}
	last, _ := info["last_token_usage"].(map[string]any)
	total, _ := info["total_token_usage"].(map[string]any)
	if last == nil && total == nil {
		return
	}
	usage := tokensFrom(last)
	if total != nil {
		current := tokensFrom(total)
		if s.lastTotal != nil {
			delta, monotonic := current.delta(*s.lastTotal)
			if monotonic && delta.empty() {
				return
			} // quota-only/repeated checkpoints
			if monotonic {
				usage = delta
			} else {
				s.warn("累计计数发生重置，重置边界按最近响应用量计入")
			}
		} else if last == nil {
			s.warn("首个累计检查点缺少最近响应用量，已作为基线而不归入当前轮次")
			s.lastTotal = &current
			s.start, s.generatedEnd, s.firstGenerated = timePointer(at), nil, nil
			return
		}
		s.lastTotal = &current
	} else {
		key := fmt.Sprintf("%s/%v", at.Format(time.RFC3339Nano), usage)
		if key == s.lastUsageKey {
			return
		}
		s.lastUsageKey = key
		if s.generatedEnd == nil && usage == tokensFrom(last) {
			s.warn("部分用量仅有最近响应字段，重复记录的识别精度受日志限制")
		}
	}
	if usage.empty() {
		return
	}
	if s.current == nil {
		s.turn("", at)
	}
	t := s.current
	r := liveResponse{Index: s.Metrics.Responses + 1, TurnIndex: len(t.Responses) + 1, TurnID: t.ID, Model: s.model, Effort: s.effort, ServiceTier: s.serviceTier, RecordedAt: at, Tokens: usage}
	limits, _ := p["rate_limits"].(map[string]any)
	r.quotaPlanType = textField(limits, "plan_type")
	// Only accept a native value explicitly scoped to last_token_usage. The
	// task_complete value is turn-wide and remains on liveTurn instead.
	if value, ok := last["time_to_first_token_ms"].(json.Number); ok {
		if ms, err := value.Float64(); err == nil && ms >= 0 {
			r.TTFT = &liveFirstToken{Seconds: ms / 1000, Source: "native_response", Note: "最近一次响应用量直接记录的原生首 Token 耗时。"}
		}
	}
	t.ServiceTier = s.serviceTier
	r.ServiceTierSource = loggedServiceTierSource(r.ServiceTier)
	t.ServiceTierSource = r.ServiceTierSource
	if s.start != nil {
		r.StartedAt = *s.start
	}
	if s.generatedEnd != nil {
		r.CompletedAt = *s.generatedEnd
	}
	if s.firstGenerated != nil {
		r.FirstOutputAt = *s.firstGenerated
	}
	if s.sawStart && s.start != nil && s.generatedEnd != nil {
		elapsed := s.generatedEnd.Sub(*s.start).Seconds()
		if elapsed > 0 {
			r.Seconds = elapsed
		}
	}
	if r.Seconds == 0 {
		s.warn("存在无法计时的响应；TPS 仅计算有可靠时间边界的响应")
	}
	if usage.Reasoning > usage.Output || usage.Cached > usage.Input {
		s.warn("部分日志的 token 分项超过所属总项，请核对原始记录")
	}
	t.appendResponse(r)
	s.trendRevision++
	t.lastEvidence = maxTime(t.lastEvidence, maxTime(at, r.CompletedAt))
	t.Metrics.add(r)
	s.Metrics.add(r)
	if at.After(s.LastResponseAt) {
		s.LastResponseAt = at
	}
	s.start, s.generatedEnd, s.firstGenerated = timePointer(at), nil, nil
}
