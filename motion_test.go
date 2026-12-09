package main

import (
	"context"
	"math/rand"
	"sync"
	"testing"
	"time"
)

func TestSubstreamURL(t *testing.T) {
	for in, want := range map[string]string{
		"rtsp://u:p@h:554/cam/realmonitor?channel=1&subtype=0":                  "rtsp://u:p@h:554/cam/realmonitor?channel=1&subtype=1",
		"rtsp://h/cam/realmonitor?channel=1&subtype=0&unicast=true&proto=Onvif": "rtsp://h/cam/realmonitor?channel=1&subtype=1&unicast=true&proto=Onvif",
		"rtsp://h:554/Streaming/Channels/101":                                   "rtsp://h:554/Streaming/Channels/102",
		"rtsp://h:554/Streaming/channels/101?transportmode=unicast":             "rtsp://h:554/Streaming/channels/102?transportmode=unicast",
		"rtsp://h:554/stream1":                                                  "",
		"rtsp://h:554/cam/realmonitor?channel=1&subtype=1":                      "",
	} {
		if got := substreamURL(in); got != want {
			t.Errorf("substreamURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGridText(t *testing.T) {
	var g Grid
	for _, i := range []int{0, 63, 64, 100, gridW*gridH - 1} {
		g.set(i)
	}
	b, _ := g.MarshalText()
	var back Grid
	if err := back.UnmarshalText(b); err != nil || back != g || g.count() != 5 {
		t.Fatalf("round trip %s: %v %v, count %d", b, back, err, g.count())
	}
}

// scene draws a textured still background with sensor noise, plus a bright
// square at (x, y) when x >= 0.
type scene struct {
	rnd    *rand.Rand
	light  int
	square int // side of the square
}

func (s *scene) frame(x, y int) []byte {
	f := make([]byte, motionW*motionH)
	for i := range f {
		v := 90 + (i*7)%23 + s.light + s.rnd.Intn(7) - 3
		f[i] = byte(min(255, max(0, v)))
	}
	if x >= 0 {
		for yy := y; yy < y+s.square && yy < motionH; yy++ {
			for xx := x; xx < x+s.square && xx < motionW; xx++ {
				f[yy*motionW+xx] = 230
			}
		}
	}
	return f
}

const frameGap = time.Second / motionFPS

func TestDetectorMotion(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(1)), square: 20}
	d := newDetector(sensitivities["medium"], 2)
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * frameGap) }
	var evs []MotionEvent
	n := 0
	for ; n < 20; n++ { // still picture: nothing happens
		evs = append(evs, d.feed(s.frame(-1, 0), at(n))...)
	}
	if len(evs) != 0 {
		t.Fatalf("events on a still picture: %+v", evs)
	}
	first := n
	for k := 0; k < 10; k++ { // a square moves right across the middle
		evs = append(evs, d.feed(s.frame(40+4*k, 50), at(n))...)
		n++
	}
	lastMove := n - 1
	for k := 0; k < 40; k++ { // 8 s of stillness ends the event
		evs = append(evs, d.feed(s.frame(-1, 0), at(n))...)
		n++
	}
	if len(evs) != 2 || !evs[0].End.IsZero() || evs[1].End.IsZero() {
		t.Fatalf("want start and end, got %+v", evs)
	}
	ev := evs[1]
	if !ev.Start.Equal(at(first)) || !ev.End.Equal(at(lastMove)) {
		t.Errorf("event %v~%v, want %v~%v", ev.Start, ev.End, at(first), at(lastMove))
	}
	cell := func(x, y int) int { return y*gridH/motionH*gridW + x*gridW/motionW }
	if !ev.Cells.has(cell(50, 60)) || !ev.Cells.has(cell(70, 60)) {
		t.Errorf("cells along the square's path missing: %s", must(ev.Cells.MarshalText()))
	}
	if ev.Cells.has(cell(0, 0)) || ev.Cells.has(cell(150, 110)) {
		t.Errorf("cells far from the square marked: %s", must(ev.Cells.MarshalText()))
	}
	if ev.Peak <= 0 || ev.Peak > 0.1 {
		t.Errorf("peak %v", ev.Peak)
	}
}

func must(b []byte, _ error) string { return string(b) }

func TestDetectorIgnoresGlitchesAndLighting(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(2)), square: 20}
	d := newDetector(sensitivities["medium"], 2)
	t0 := time.Now()
	n := 0
	feed := func(f []byte) []MotionEvent { n++; return d.feed(f, t0.Add(time.Duration(n)*frameGap)) }
	var evs []MotionEvent
	for k := 0; k < 10; k++ {
		evs = append(evs, feed(s.frame(-1, 0))...)
	}
	evs = append(evs, feed(s.frame(60, 60))...) // one picture only: a glitch
	for k := 0; k < 10; k++ {
		evs = append(evs, feed(s.frame(-1, 0))...)
	}
	s.light = 80 // the lights come on
	for k := 0; k < 20; k++ {
		evs = append(evs, feed(s.frame(-1, 0))...)
	}
	evs = append(evs, d.flush()...)
	if len(evs) != 0 {
		t.Fatalf("want no events, got %+v", evs)
	}
}

func TestDetectorSplitsLongMotion(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(3)), square: 20}
	d := newDetector(sensitivities["medium"], 2)
	t0 := time.Now()
	var evs []MotionEvent
	for k := 0; k <= int(11*time.Minute/time.Second); k++ { // a picture a second
		x := -1 // still at first, so the background is learned without the square
		if k >= 5 {
			x = 10 + (k%2)*80 // then always moving
		}
		evs = append(evs, d.feed(s.frame(x, 50), t0.Add(time.Duration(k)*time.Second))...)
	}
	evs = append(evs, d.flush()...)
	if len(evs) != 4 || evs[1].End.Sub(evs[1].Start) < motionMaxEvent-time.Second ||
		evs[2].Start.Before(evs[1].End) || evs[3].End.IsZero() {
		t.Fatalf("want two events split at %v, got %+v", motionMaxEvent, evs)
	}
}

// The analyzer ffmpeg must deliver pictures of the expected size that the
// detector can use.
func TestMotionPipeline(t *testing.T) {
	ff := testFFmpeg(t)
	for _, tc := range []struct {
		name, src string
		events    bool
	}{
		{"still", "color=c=gray:s=640x480:r=10:d=3", false},
		{"moving", "testsrc2=s=640x480:r=10:d=3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var evs []MotionEvent
			w := &motionWorker{spec: motionSpec{Cam: Camera{ID: "c"}, StorageDir: t.TempDir(), FFmpeg: ff},
				sink: func(ev MotionEvent) { mu.Lock(); evs = append(evs, ev); mu.Unlock() }}
			frames, err := w.runOnce(context.Background(), motionSource{name: "test", input: []string{"-f", "lavfi", "-i", tc.src}},
				sensitivities["medium"])
			if frames < 13 || frames > 17 {
				t.Fatalf("%d pictures (err %v), want about 15", frames, err)
			}
			if got := len(evs) > 0; got != tc.events {
				t.Errorf("events %+v, want any: %v", evs, tc.events)
			}
			for _, ev := range evs {
				if ev.Cam != "c" {
					t.Errorf("event camera %q", ev.Cam)
				}
			}
		})
	}
}
