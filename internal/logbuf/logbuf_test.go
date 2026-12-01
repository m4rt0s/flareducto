package logbuf

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
)

func newLogger(buf *Buffer) *slog.Logger {
	base := slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.Level(-8)})
	return slog.New(Handler{Handler: base, Buffer: buf})
}

func TestRecentIsNewestFirstAndCapped(t *testing.T) {
	buf := &Buffer{}
	log := newLogger(buf)
	for i := 0; i < 520; i++ {
		log.Info(fmt.Sprint("line ", i))
	}
	got := buf.Recent()
	if len(got) != 500 {
		t.Fatalf("len = %d, want 500", len(got))
	}
	if got[0]["msg"] != "line 519" || got[499]["msg"] != "line 20" {
		t.Fatalf("order wrong: first %v, last %v", got[0]["msg"], got[499]["msg"])
	}
}

func TestEntryShape(t *testing.T) {
	buf := &Buffer{}
	notified := 0
	buf.Notify = func() { notified++ }
	log := newLogger(buf).With("hostname", "a.example.com")
	log.Error("boom", "error", errors.New("bad"), slog.Group("g", "n", 1))
	log.Log(nil, slog.Level(-8), "trace line")
	log.Log(nil, slog.Level(12), "fatal line")

	got := buf.Recent()
	if notified != 3 || len(got) != 3 {
		t.Fatalf("notified=%d entries=%d, want 3 and 3", notified, len(got))
	}
	if got[0]["level"] != "fatal" || got[1]["level"] != "trace" {
		t.Fatalf("levels = %v, %v", got[0]["level"], got[1]["level"])
	}
	e := got[2]
	if e["level"] != "error" || e["msg"] != "boom" || e["hostname"] != "a.example.com" {
		t.Fatalf("entry = %v", e)
	}
	if msg := e["error"].(Entry)["message"]; msg != "bad" {
		t.Fatalf("error not serialized: %v", e["error"])
	}
	if n := e["g"].(Entry)["n"]; n != int64(1) {
		t.Fatalf("group not nested: %v", e["g"])
	}
}

func TestGroupsNestAttributes(t *testing.T) {
	buf := &Buffer{}
	newLogger(buf).WithGroup("req").Info("hit", "path", "/")
	if got := buf.Recent()[0]["req"].(Entry)["path"]; got != "/" {
		t.Fatalf("grouped attr = %v", got)
	}
}
