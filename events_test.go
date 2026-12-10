package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEventStore(t *testing.T) {
	dir := t.TempDir()
	s := newEventStore()
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local)
	at := func(h, m, sec int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second)
	}
	var g Grid
	g.set(5)

	early := MotionEvent{Cam: "cam-a", Start: at(9, 0, 0), End: at(9, 0, 20), Peak: 0.1, Cells: g}
	s.Add(dir, MotionEvent{Cam: "cam-a", Start: early.Start, Peak: 0.05})
	if l := s.List(dir, "cam-a", day, day.AddDate(0, 0, 1)); len(l) != 1 || !l[0].End.IsZero() {
		t.Fatalf("ongoing event not listed: %+v", l)
	}
	if err := s.Add(dir, early); err != nil {
		t.Fatal(err)
	}
	// one running past midnight is filed under the day it started
	late := MotionEvent{Cam: "cam-a", Start: at(23, 59, 50), End: at(24, 0, 30), Peak: 0.2, Cells: g}
	s.Add(dir, late)

	l := s.List(dir, "cam-a", day, day.AddDate(0, 0, 1))
	if len(l) != 2 || l[0].End != early.End || l[0].Cells != g || l[1].Start != late.Start {
		t.Fatalf("day 1: %+v", l)
	}
	if l := s.List(dir, "cam-a", day.AddDate(0, 0, 1), day.AddDate(0, 0, 2)); len(l) != 1 || l[0].Start != late.Start {
		t.Fatalf("day 2 should show the event past midnight: %+v", l)
	}
	if l := s.List(dir, "cam-a", at(10, 0, 0), at(11, 0, 0)); len(l) != 0 {
		t.Fatalf("events outside the range: %+v", l)
	}
	if l := s.List(dir, "cam-b", day, day.AddDate(0, 0, 1)); len(l) != 0 {
		t.Fatalf("other camera: %+v", l)
	}

	// a torn last line (power cut while writing) is skipped
	f := filepath.Join(dir, eventsSubdir, "cam-a", "20261209.jsonl")
	fh, _ := os.OpenFile(f, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(`{"cam":"cam-a","start":"2026-12-`)
	fh.Close()
	if l := s.List(dir, "cam-a", day, day.AddDate(0, 0, 1)); len(l) != 2 {
		t.Fatalf("after a torn line: %+v", l)
	}
	// and the next event, written after the power returns, is kept
	next := MotionEvent{Cam: "cam-a", Start: at(10, 0, 0), End: at(10, 0, 5)}
	s.Add(dir, next)
	if l := s.List(dir, "cam-a", day, day.AddDate(0, 0, 1)); len(l) != 3 || l[1].Start != next.Start {
		t.Fatalf("event after a torn line lost: %+v", l)
	}
	if err := s.Add(dir, MotionEvent{Cam: "../x", Start: at(1, 0, 0), End: at(1, 0, 1)}); err == nil {
		t.Error("bad camera id accepted")
	}
}

func TestPruneEvents(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)
	touch := func(cam, day string) string {
		p := filepath.Join(dir, eventsSubdir, cam, day+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("{}\n"), 0o644)
		return p
	}
	a6, a7, a8 := touch("cam-a", "20261206"), touch("cam-a", "20261207"), touch("cam-a", "20261208")
	b7, b8, b9 := touch("cam-b", "20261207"), touch("cam-b", "20261208"), touch("cam-b", "20261209")
	// cam-a's oldest video starts just after midnight: an event filed the
	// day before may run into it, so that day stays
	oldest := map[string]time.Time{"cam-a": time.Date(2026, 12, 8, 0, 0, 5, 0, time.Local)}
	if n := pruneEvents(dir, oldest, now); n != 2 {
		t.Errorf("deleted %d, want 2", n)
	}
	for p, keep := range map[string]bool{a6: false, a7: true, a8: true, b7: false, b8: true, b9: true} {
		if _, err := os.Stat(p); (err == nil) != keep {
			t.Errorf("%s kept=%v, want %v", p, err == nil, keep)
		}
	}
}

func TestHandleEvents(t *testing.T) {
	dir := t.TempDir()
	a := &App{events: newEventStore(), cfg: Config{StorageDir: dir}}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	a.events.Add(dir, MotionEvent{Cam: "cam-a", Start: t0, End: t0.Add(10 * time.Second), Peak: 0.1})
	a.events.Add(dir, MotionEvent{Cam: "cam-a", Start: t0.Add(30 * time.Minute)}) // going on

	get := func(q string) (int, string) {
		w := httptest.NewRecorder()
		a.handleEvents(w, httptest.NewRequest("GET", "/api/v1/events?"+q, nil))
		return w.Code, w.Body.String()
	}
	from, to := t0.Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	code, body := get("camera=cam-a&from=" + from + "&to=" + to)
	var res struct {
		Events []struct {
			Start time.Time  `json:"start"`
			End   *time.Time `json:"end"`
			Cells string     `json:"cells"`
		} `json:"events"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || len(res.Events) != 2 ||
		res.Events[0].End == nil || res.Events[1].End != nil || len(res.Events[0].Cells) != 48 {
		t.Fatalf("%d %s", code, body)
	}
	for _, q := range []string{
		"camera=../x&from=" + from + "&to=" + to,
		"camera=cam-a&from=" + to + "&to=" + from,
		"camera=cam-a&from=2026-01-01T00:00:00Z&to=2026-03-01T00:00:00Z",
		"camera=cam-a&from=yesterday&to=" + to,
	} {
		if code, body := get(q); code != 400 || !strings.Contains(body, "error") {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
}

// Viewers pick up started and ended events from the change feed; a cursor
// from another run, or one too far behind, asks them to read the lists again.
func TestEventFeed(t *testing.T) {
	dir := t.TempDir()
	s := newEventStore()
	cur, evs, reset := s.Since("")
	if !reset || len(evs) != 0 {
		t.Fatalf("first call: %v %v", evs, reset)
	}
	t0 := time.Now().Truncate(time.Second)
	s.Add(dir, MotionEvent{Cam: "cam-a", Start: t0})
	s.Add(dir, MotionEvent{Cam: "cam-a", Start: t0, End: t0.Add(5 * time.Second)})
	next, evs, reset := s.Since(cur)
	if reset || len(evs) != 2 || !evs[0].End.IsZero() || evs[1].End.IsZero() {
		t.Fatalf("changes %+v reset %v", evs, reset)
	}
	if _, evs, reset := s.Since(next); reset || len(evs) != 0 {
		t.Fatalf("nothing new, got %+v %v", evs, reset)
	}
	if _, _, reset := newEventStore().Since(next); !reset {
		t.Error("a cursor from another run was accepted")
	}
	for i := 0; i < maxRecentEvents+5; i++ {
		s.Add(dir, MotionEvent{Cam: "cam-b", Start: t0.Add(time.Duration(i) * time.Second)})
	}
	if _, evs, reset := s.Since(next); !reset || len(evs) != 0 {
		t.Errorf("missed changes not reported: %d %v", len(evs), reset)
	}
}

func TestHandleTimeline(t *testing.T) {
	dir := t.TempDir()
	a := &App{events: newEventStore(), cfg: Config{StorageDir: dir}}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.MkdirAll(filepath.Join(dir, recSubdir, "cam-a"), 0o755)
	os.WriteFile(filepath.Join(dir, recSubdir, "cam-a", t0.Format(recTimeFmt)+".mp4"), []byte("x"), 0o644)
	a.events.Add(dir, MotionEvent{Cam: "cam-b", Start: t0, End: t0.Add(10 * time.Second)})

	get := func(q string) (int, string) {
		w := httptest.NewRecorder()
		a.handleTimeline(w, httptest.NewRequest("GET", "/api/v1/timeline?"+q, nil))
		return w.Code, w.Body.String()
	}
	from, to := t0.Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	code, body := get("camera=cam-a&camera=cam-b&camera=cam-c&from=" + from + "&to=" + to)
	var res struct {
		Cameras map[string]struct {
			Recordings []json.RawMessage `json:"recordings"`
			Events     []json.RawMessage `json:"events"`
		} `json:"cameras"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || len(res.Cameras) != 3 ||
		len(res.Cameras["cam-a"].Recordings) != 1 || len(res.Cameras["cam-b"].Events) != 1 ||
		res.Cameras["cam-c"].Events == nil || strings.Contains(body, "null") {
		t.Fatalf("%d %s", code, body)
	}
	for _, q := range []string{
		"from=" + from + "&to=" + to,
		"camera=cam-a&camera=../x&from=" + from + "&to=" + to,
		"camera=cam-a&from=2026-01-01T00:00:00Z&to=2026-03-01T00:00:00Z",
	} {
		if code, _ := get(q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}
