package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Motion events are kept next to the recordings, one file per camera and
// day: events/<camera>/YYYYMMDD.jsonl, one finished event per line, filed
// under the day it started. An event still going on is only held in memory.
const (
	eventsSubdir  = "events"
	eventDayFmt   = "20060102"
	maxEventRange = 31 * 24 * time.Hour // longest from-to span one request may read
)

var eventFileRe = regexp.MustCompile(`^(\d{8})\.jsonl$`)

type EventStore struct {
	mu   sync.Mutex
	open map[string]MotionEvent // camera id -> the event going on
	// The latest starts and ends, numbered, for viewers to pick up with
	// their status poll instead of asking for every camera's list again.
	// epoch tells this run's numbers from an earlier run's.
	epoch  string
	seq    uint64
	recent []eventChange
}

type eventChange struct {
	seq uint64
	ev  MotionEvent
}

// maxRecentEvents is how many changes are kept for Since; a viewer that
// missed more starts over with the lists.
const maxRecentEvents = 256

func newEventStore() *EventStore {
	return &EventStore{open: map[string]MotionEvent{}, epoch: strconv.FormatInt(time.Now().UnixNano(), 36)}
}

// note numbers a change; the caller holds s.mu.
func (s *EventStore) note(ev MotionEvent) {
	s.seq++
	s.recent = append(s.recent, eventChange{s.seq, ev})
	if len(s.recent) > maxRecentEvents {
		s.recent = append(s.recent[:0], s.recent[len(s.recent)-maxRecentEvents:]...)
	}
}

// Since returns the events that started or ended after cursor (from an
// earlier call) and the cursor to pass next time. reset means the changes
// since cursor are not all known (another run, or too many): the caller
// should read the lists again.
func (s *EventStore) Since(cursor string) (next string, evs []MotionEvent, reset bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next = s.epoch + "-" + strconv.FormatUint(s.seq, 10)
	epoch, num, _ := strings.Cut(cursor, "-")
	seq, err := strconv.ParseUint(num, 10, 64)
	if err != nil || epoch != s.epoch || seq > s.seq || (len(s.recent) > 0 && seq+1 < s.recent[0].seq) {
		return next, nil, true
	}
	for _, c := range s.recent {
		if c.seq > seq {
			evs = append(evs, c.ev)
		}
	}
	return next, evs, false
}

// Add records an event that started (End is zero) or ended.
func (s *EventStore) Add(storageDir string, ev MotionEvent) error {
	if !camIDRe.MatchString(ev.Cam) {
		return errors.New("잘못된 카메라 id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.End.IsZero() {
		s.open[ev.Cam] = ev
		s.note(ev)
		return nil
	}
	if o, ok := s.open[ev.Cam]; ok && o.Start.Equal(ev.Start) {
		delete(s.open, ev.Cam)
	}
	dir := filepath.Join(storageDir, eventsSubdir, ev.Cam)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ev.Start.Format(eventDayFmt)+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	// A line cut short by a power failure must not swallow this one: start
	// on a new line, leaving the torn one to be skipped on its own.
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, err = f.Write(append(line, '\n'))
	if err = errors.Join(err, f.Close()); err == nil {
		s.note(ev)
	}
	return err
}

// List returns a camera's events that overlap [from, to), oldest first,
// including the one going on.
func (s *EventStore) List(storageDir, cam string, from, to time.Time) []MotionEvent {
	// Held for the files and the event going on together, so an event that
	// ends meanwhile is seen in one or the other, never in neither.
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []MotionEvent{}
	overlaps := func(ev MotionEvent) bool {
		end := ev.End
		if end.IsZero() {
			end = time.Now()
		}
		return ev.Start.Before(to) && !end.Before(from)
	}
	// An event is filed under the day it started, so one that runs past
	// midnight is found in the file of the day before.
	day := dayOf(from).AddDate(0, 0, -1)
	for ; day.Before(to); day = day.AddDate(0, 0, 1) {
		f, err := os.Open(filepath.Join(storageDir, eventsSubdir, cam, day.Format(eventDayFmt)+".jsonl"))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var ev MotionEvent
			if json.Unmarshal(sc.Bytes(), &ev) == nil && overlaps(ev) { // a torn last line is skipped
				out = append(out, ev)
			}
		}
		f.Close()
	}
	if ev, ok := s.open[cam]; ok && overlaps(ev) {
		out = append(out, ev)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// pruneEvents deletes the event files of days before each camera's oldest
// recording: without the video they would only point at nothing. The day
// before is kept too, since an event filed there may run past midnight into
// the video. oldest has the start of the oldest remaining recording per
// camera; a camera without recordings keeps today's and yesterday's events.
func pruneEvents(storageDir string, oldest map[string]time.Time, now time.Time) (deleted int) {
	root := filepath.Join(storageDir, eventsSubdir)
	cams, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	for _, c := range cams {
		if !c.IsDir() || !camIDRe.MatchString(c.Name()) {
			continue
		}
		keepFrom := dayOf(now)
		if t, ok := oldest[c.Name()]; ok {
			keepFrom = dayOf(t)
		}
		keepFrom = keepFrom.AddDate(0, 0, -1)
		files, _ := os.ReadDir(filepath.Join(root, c.Name()))
		for _, f := range files {
			m := eventFileRe.FindStringSubmatch(f.Name())
			if m == nil {
				continue
			}
			day, err := time.ParseInLocation(eventDayFmt, m[1], now.Location())
			if err != nil || !day.Before(keepFrom) {
				continue
			}
			if os.Remove(filepath.Join(root, c.Name(), f.Name())) == nil {
				deleted++
			}
		}
	}
	return deleted
}
