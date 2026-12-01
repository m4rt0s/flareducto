package logbuf

import (
	"context"
	"log/slog"
	"strings"
	"sync"
)

type Entry = map[string]any

type Buffer struct {
	mu          sync.Mutex
	entries     [500]Entry
	next, count int
	Notify      func()
}

func (b *Buffer) Recent() []Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Entry, 0, b.count)
	for i := 1; i <= b.count; i++ {
		out = append(out, b.entries[(b.next+len(b.entries)-i)%len(b.entries)])
	}
	return out
}

type Handler struct {
	slog.Handler
	Buffer *Buffer
	attrs  []slog.Attr
	groups []string
}

func (h Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	h.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return h
}

func (h Handler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	h.groups = append(append([]string{}, h.groups...), name)
	return h
}

func (h Handler) Handle(ctx context.Context, record slog.Record) error {
	level := strings.ToLower(record.Level.String())
	switch record.Level {
	case slog.Level(-8):
		level = "trace"
	case slog.Level(12):
		level = "fatal"
	}
	entry := Entry{"time": record.Time.UnixMilli(), "msg": record.Message, "level": level}
	for _, attr := range h.attrs {
		add(entry, attr)
	}
	dest := entry
	for _, group := range h.groups {
		nested := Entry{}
		dest[group] = nested
		dest = nested
	}
	record.Attrs(func(attr slog.Attr) bool { add(dest, attr); return true })
	b := h.Buffer
	b.mu.Lock()
	b.entries[b.next] = entry
	b.next = (b.next + 1) % len(b.entries)
	b.count = min(b.count+1, len(b.entries))
	b.mu.Unlock()
	if b.Notify != nil {
		b.Notify()
	}
	return h.Handler.Handle(ctx, record)
}

func add(dest Entry, attr slog.Attr) {
	value := attr.Value.Resolve()
	if value.Kind() == slog.KindGroup {
		nested := Entry{}
		for _, member := range value.Group() {
			add(nested, member)
		}
		dest[attr.Key] = nested
		return
	}
	if err, ok := value.Any().(error); ok {
		dest[attr.Key] = Entry{"message": err.Error()}
		return
	}
	dest[attr.Key] = value.Any()
}
