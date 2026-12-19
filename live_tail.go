package codextps

import (
	"bytes"
	"encoding/json"
	"os"
	"time"
)

type liveTailSeed struct {
	start            int64
	previous         *liveTokens
	latest           time.Time
	oversized        bool
	serviceTier      string
	serviceTierAt    time.Time
	hasServiceTier   bool
	settingsThreadID string
	configuredEffort string
}

// Locate complete turn boundaries backwards, but replay their events forwards.
// The preceding cumulative checkpoint seeds deduplication without being counted.
func locateLiveTail(file *os.File, size int64, window int) (liveTailSeed, error) {
	return locateLiveTailSince(file, size, window, time.Time{})
}

func locateLiveTailSince(file *os.File, size int64, window int, since time.Time) (liveTailSeed, error) {
	var buffers liveReadBuffers
	return buffers.locateTail(file, size, window, since)
}

func (buffers *liveReadBuffers) locateTail(file *os.File, size int64, window int, since time.Time) (liveTailSeed, error) {
	seed := liveTailSeed{}
	position := size
	lineEnd := int64(-1) // Ignore the final fragment until its newline is written.
	seen := map[string]bool{}
	selected := false
	visit := func(line []byte, offset int64) bool {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return false
		}
		if seed.latest.IsZero() {
			var row struct {
				Timestamp string `json:"timestamp"`
			}
			if json.Unmarshal(line, &row) == nil {
				seed.latest, _ = time.Parse(time.RFC3339Nano, row.Timestamp)
			}
		}
		if selected && offset < seed.start && !seed.hasServiceTier && bytes.Contains(line, []byte("\"thread_settings_applied\"")) {
			var row struct {
				Type      string `json:"type"`
				Timestamp string `json:"timestamp"`
				Payload   struct {
					Type           string         `json:"type"`
					ThreadID       string         `json:"thread_id"`
					ThreadSettings map[string]any `json:"thread_settings"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &row) == nil && row.Type == "event_msg" && row.Payload.Type == "thread_settings_applied" {
				if at, err := time.Parse(time.RFC3339Nano, row.Timestamp); err == nil {
					seed.serviceTier = textField(row.Payload.ThreadSettings, "service_tier")
					seed.settingsThreadID = row.Payload.ThreadID
					seed.configuredEffort = textField(row.Payload.ThreadSettings, "reasoning_effort")
					seed.serviceTierAt = at
					seed.hasServiceTier = true
				}
			}
		}
		if selected && offset < seed.start && bytes.Contains(line, []byte("\"token_count\"")) {
			var row map[string]any
			d := json.NewDecoder(bytes.NewReader(line))
			d.UseNumber()
			if d.Decode(&row) == nil && textField(row, "type") == "event_msg" {
				p, _ := row["payload"].(map[string]any)
				info, _ := p["info"].(map[string]any)
				total, _ := info["total_token_usage"].(map[string]any)
				if textField(p, "type") == "token_count" && total != nil {
					previous := tokensFrom(total)
					seed.previous = &previous
					return true
				}
			}
		}
		if !bytes.Contains(line, []byte("\"task_started\"")) {
			return false
		}
		var row struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Payload   struct {
				Type   string `json:"type"`
				TurnID string `json:"turn_id"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil || row.Type != "event_msg" || row.Payload.Type != "task_started" {
			return false
		}
		id := row.Payload.TurnID
		if id == "" { // Legacy boundaries without IDs require the original full replay.
			selected = false
			seen = map[string]bool{}
			return false
		}
		if !selected && !seen[id] {
			seen[id] = true
			at, err := time.Parse(time.RFC3339Nano, row.Timestamp)
			covered := since.IsZero() || (err == nil && !at.After(since))
			if len(seen) >= window && covered {
				seed.start = offset
				selected = true
			}
		}
		return false
	}
	const blockSize = 1024 * 1024
	buffer := buffers.chunk(min(size, int64(blockSize)))
	var boundaries []int
	for position > 0 {
		length := min(position, int64(blockSize))
		base := position - length
		block := buffer[:length]
		if _, err := file.ReadAt(block, base); err != nil {
			return seed, err
		}
		// Track absolute line boundaries. Never copy a growing remainder when
		// walking backwards through a multi-megabyte tool result.
		boundaries = boundaries[:0]
		for pos := 0; pos < len(block); {
			n := bytes.IndexByte(block[pos:], '\n')
			if n < 0 {
				break
			}
			pos += n + 1
			boundaries = append(boundaries, pos)
		}
		for i := len(boundaries) - 1; i >= 0; i-- {
			start := base + int64(boundaries[i])
			end := lineEnd
			lineEnd = start - 1
			if end < 0 {
				if size-start > liveMaxLine {
					seed.oversized = true
				}
				continue
			}
			if end-start > liveMaxLine {
				seed.oversized = true
				continue
			}
			line, err := buffers.lineAt(file, block, base, start, end)
			if err != nil {
				return seed, err
			}
			if visit(line, start) {
				return seed, nil
			}
		}
		if base == 0 {
			if lineEnd > liveMaxLine || (lineEnd < 0 && size > liveMaxLine) {
				seed.oversized = true
			} else if lineEnd >= 0 {
				line, err := buffers.lineAt(file, block, base, 0, lineEnd)
				if err != nil {
					return seed, err
				}
				visit(line, 0)
			}
			// No earlier checkpoint: full replay preserves legacy/unassigned records.
			seed.start = 0
			seed.previous = nil
			seed.serviceTier = ""
			seed.hasServiceTier = false
			return seed, nil
		}
		position = base
	}
	return seed, nil
}

func (f *liveFile) initialize(file *os.File, info os.FileInfo, buffers *liveReadBuffers) error {
	seed := liveTailSeed{}
	if f.wantedTurns != liveFamilyAllTurns {
		var err error
		seed, err = buffers.locateTail(file, info.Size(), f.wantedTurns, f.wantedSince)
		if err != nil {
			return err
		}
	}
	f.offset = seed.start
	f.hasEarlier = seed.start > 0
	f.loadedWindow = f.wantedTurns
	f.loadedSince = f.wantedSince
	if seed.start > 0 {
		// Only bootstrap metadata from the head; do not count older head responses.
		head := buffers.chunk(min(info.Size(), int64(256*1024)))
		n, _ := file.ReadAt(head, 0)
		for _, line := range bytes.SplitAfter(head[:n], []byte{'\n'}) {
			if len(line) == 0 || line[len(line)-1] != '\n' {
				break
			}
			var row map[string]any
			if json.Unmarshal(line, &row) != nil {
				continue
			}
			p, _ := row["payload"].(map[string]any)
			kind := textField(row, "type")
			if kind == "session_meta" {
				f.session.consume(decodeLiveEntry(line, 1))
			}
			if (kind == "event_msg" && textField(p, "type") == "user_message") || (kind == "response_item" && textField(p, "role") == "user") {
				f.session.setTitle(p)
				if f.session.Title != "" {
					break
				}
			}
		}
		if f.session.hasInheritedMeta {
			// A tail boundary can lie inside an imported parent's task history.
			// Replay this file progressively to find its explicit owner boundary
			// and reconcile all of its existing quota checkpoint keys.
			f.session = newLiveSession(liveID(f.path))
			f.offset, f.hasEarlier = 0, false
		} else {
			f.session.lastTotal = seed.previous
			if seed.hasServiceTier {
				f.session.applyServiceTier(seed.serviceTier, seed.serviceTierAt)
				if seed.settingsThreadID == "" || seed.settingsThreadID == f.session.ID {
					f.session.configuredEffort = seed.configuredEffort
					f.session.effort = seed.configuredEffort
				}
			}
		}
	}
	if !seed.latest.IsZero() {
		f.session.UpdatedAt = seed.latest
	}
	if seed.oversized {
		f.session.warn("存在超过 16 MiB 的日志行，定位最新轮次时已跳过该行")
	}
	f.initialized = true
	return nil
}

func (f *liveFile) requestWindow(window int) {
	f.windowTurns = window
	f.wantedTurns = max(window, f.familyTurns)
	if f.backfill != nil && len(f.session.Turns) >= f.wantedTurns && !f.rangeMissing(f.wantedSince) {
		f.backfill = nil
	}
}
func (f *liveFile) requestSince(since time.Time) {
	f.wantedSince = since
	f.requestWindow(f.windowTurns)
}
func (f *liveFile) rangeMissing(since time.Time) bool {
	if since.IsZero() || !f.hasEarlier || (!f.loadedSince.IsZero() && !f.loadedSince.After(since)) {
		return false
	}
	if len(f.session.Turns) > 0 {
		at := f.session.Turns[0].StartedAt
		if !at.IsZero() && !at.After(since) {
			return false
		}
	}
	return true
}
func (f *liveFile) historyPending(window int) bool {
	return f.hasEarlier && len(f.session.Turns) < window && (f.backfill != nil || window > f.loadedWindow)
}

// Only the poller advances file cursors. Requests can change the desired
// window while disk I/O and JSON decoding proceed, but see a complete batch.
func (m *liveMonitor) readLatest(f *liveFile) error {
	m.mu.RLock()
	next := *f
	m.mu.RUnlock()
	var batch []liveLogEntry
	var err error
	if next.initialized {
		err = next.read(&m.readBuffers, &batch)
	} else {
		next.session = newLiveSession(liveID(next.path))
		err = next.read(&m.readBuffers, nil)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range batch {
		next.session.consume(entry)
	}
	if next.session == f.session {
		next.backfill = f.backfill
	}
	next.wantedTurns, next.windowTurns, next.familyTurns, next.wantedSince = f.wantedTurns, f.windowTurns, f.familyTurns, f.wantedSince
	*f = next
	if err != nil {
		return err
	}
	if f.offset < f.size {
		return nil
	}
	needTurns := f.hasEarlier && f.wantedTurns > f.loadedWindow && len(f.session.Turns) < f.wantedTurns
	if f.backfill == nil && (needTurns || f.rangeMissing(f.wantedSince)) {
		f.backfill = newLiveFile(f.path)
		f.backfill.archived = f.archived
		f.backfill.wantedTurns = f.wantedTurns
		f.backfill.wantedSince = f.wantedSince
	}
	if backfill := f.backfill; backfill != nil {
		// Readers only inspect whether a private replay exists. A new range
		// can cancel it while it is reading; never publish a cancelled replay.
		m.mu.Unlock()
		err := backfill.read(&m.readBuffers, nil)
		m.mu.Lock()
		if f.backfill != backfill {
			return nil
		}
		if err != nil {
			return err
		}
		if f.backfill.offset >= f.backfill.size {
			wanted, base, family, since, title := f.wantedTurns, f.windowTurns, f.familyTurns, f.wantedSince, f.session.Title
			*f = *f.backfill
			f.wantedTurns = wanted
			f.windowTurns, f.familyTurns = base, family
			f.wantedSince = since
			if title != "" {
				f.session.Title = title
			}
		}
	}
	return nil
}
