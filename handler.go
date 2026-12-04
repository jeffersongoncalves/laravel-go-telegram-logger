package telegramlogger

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"runtime"
	"sync"
	"time"
)

// Field is one attribute of a record, flattened to text.
type Field struct {
	Key, Value string
}

// Record is a captured log record.
type Record struct {
	Level   slog.Level
	File    string
	Line    int
	Message string
	Fields  []Field
}

// Fingerprint returns the group key of a record.
func Fingerprint(record Record, grouping Grouping, normalize bool) uint64 {
	message := record.Message
	if normalize {
		message = normalized(message)
	}
	h := fnv.New64a()
	switch grouping {
	case Message:
		fmt.Fprint(h, message)
	case LevelMessage:
		fmt.Fprint(h, record.Level, "\x00", message)
	default:
		fmt.Fprint(h, record.Level, "\x00", record.File, "\x00", record.Line)
	}
	return h.Sum64()
}

var volatile = []struct {
	pattern *regexp.Regexp
	token   string
}{
	{regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`), "{uuid}"},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{16,}\b`), "{hash}"},
	{regexp.MustCompile(`(?i)0x[0-9a-f]+`), "{hex}"},
	{regexp.MustCompile(`\b\d+\b`), "{n}"},
}

// normalized collapses volatile tokens (uuids, hashes, hex, numbers).
func normalized(message string) string {
	for _, v := range volatile {
		message = v.pattern.ReplaceAllString(message, v.token)
	}
	return message
}

type group struct {
	first   time.Time
	repeats int
	record  Record
}

// Gate deduplicates and rate-limits records.
type Gate struct {
	window           time.Duration
	summary          bool
	globalLimit      int
	fingerprintLimit int

	mu             sync.Mutex
	minuteStart    time.Time
	global         int
	perFingerprint map[uint64]int
	groups         map[uint64]*group
}

// NewGate returns a Gate for cfg's dedup and rate-limit settings.
func NewGate(cfg Config) *Gate {
	return &Gate{
		window:           cfg.DedupWindow,
		summary:          cfg.DedupSummary,
		globalLimit:      cfg.RateLimitGlobal,
		fingerprintLimit: cfg.RateLimitPerFingerprint,
		perFingerprint:   map[uint64]int{},
		groups:           map[uint64]*group{},
	}
}

// Allow reports whether this occurrence should be sent now.
func (g *Gate) Allow(fingerprint uint64, record Record, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.window > 0 {
		if existing, ok := g.groups[fingerprint]; ok && now.Sub(existing.first) < g.window {
			existing.repeats++
			return false
		}
		g.groups[fingerprint] = &group{first: now, record: record}
	}

	if g.minuteStart.IsZero() || now.Sub(g.minuteStart) >= time.Minute {
		g.minuteStart, g.global = now, 0
		clear(g.perFingerprint)
	}
	used := g.perFingerprint[fingerprint]
	if (g.fingerprintLimit > 0 && used >= g.fingerprintLimit) || (g.globalLimit > 0 && g.global >= g.globalLimit) {
		return false
	}
	g.global++
	g.perFingerprint[fingerprint] = used + 1
	return true
}

// Summary is a closed dedup window that had repeats.
type Summary struct {
	Record  Record
	Repeats int
}

// Expired closes the windows that ended by now, returning those with repeats.
func (g *Gate) Expired(now time.Time) []Summary {
	g.mu.Lock()
	defer g.mu.Unlock()

	var closed []Summary
	for key, grp := range g.groups {
		if now.Sub(grp.first) < g.window {
			continue
		}
		if g.summary && grp.repeats > 0 {
			closed = append(closed, Summary{Record: grp.record, Repeats: grp.repeats})
		}
		delete(g.groups, key)
	}
	return closed
}

// outgoing is what the delivery goroutine sends.
type outgoing struct {
	record  Record
	repeats int
}

// Handler is the slog.Handler that captures records for Telegram.
type Handler struct {
	shared *shared
	attrs  []Field
	prefix string
}

type shared struct {
	config Config
	gate   *Gate
	queue  chan outgoing
	start  sync.Once
}

// NewHandler returns a handler for cfg. Records are delivered from a
// background goroutine started on the first record.
func NewHandler(cfg Config) *Handler {
	return &Handler{shared: &shared{
		config: cfg,
		gate:   NewGate(cfg),
		// ponytail: bounded queue, records past 256 pending are dropped (rate limit keeps it far below).
		queue: make(chan outgoing, 256),
	}}
}

// Enabled reports whether level is at or above the configured level.
func (h *Handler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.shared.config.Level
}

// Handle captures r and queues it when the gate allows it.
func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	if !h.Enabled(context.Background(), r.Level) {
		return nil
	}
	record := Record{Level: r.Level, Message: r.Message, Fields: append([]Field(nil), h.attrs...)}
	if r.PC != 0 {
		frame, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		record.File, record.Line = frame.File, frame.Line
	}
	r.Attrs(func(attr slog.Attr) bool {
		record.Fields = append(record.Fields, flatten(h.prefix, attr)...)
		return true
	})

	s := h.shared
	key := Fingerprint(record, s.config.Grouping, s.config.Normalize)
	if s.gate.Allow(key, record, time.Now()) {
		s.start.Do(func() { go s.deliver() })
		select {
		case s.queue <- outgoing{record: record}:
		default: // full queue: drop it, logging must never block or fail
		}
	}
	return nil
}

// WithAttrs returns a handler that adds attrs to every record.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append([]Field(nil), h.attrs...)
	for _, attr := range attrs {
		next.attrs = append(next.attrs, flatten(h.prefix, attr)...)
	}
	return &next
}

// WithGroup returns a handler that nests later attributes under name.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.prefix = h.prefix + name + "."
	return &next
}

func flatten(prefix string, attr slog.Attr) []Field {
	attr.Value = attr.Value.Resolve()
	if attr.Value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			prefix += attr.Key + "."
		}
		var fields []Field
		for _, inner := range attr.Value.Group() {
			fields = append(fields, flatten(prefix, inner)...)
		}
		return fields
	}
	return []Field{{Key: prefix + attr.Key, Value: attr.Value.String()}}
}
