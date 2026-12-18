package main

import (
	"context"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	for ; n < 100; n++ { // 20 s of still picture, past the warm-up: nothing happens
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
	for k := 0; k < 100; k++ { // past the warm-up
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
		x, y := -1, 0 // still at first, so the warm-up learns the scene without the square
		if k >= 20 {  // then always moving, all over the picture
			x, y = (k*23)%(motionW-20), (k*37)%(motionH-20)
		}
		evs = append(evs, d.feed(s.frame(x, y), t0.Add(time.Duration(k)*time.Second))...)
	}
	evs = append(evs, d.flush()...)
	if len(evs) != 4 || evs[1].End.Sub(evs[1].Start) < motionMaxEvent-time.Second ||
		evs[2].Start.Before(evs[1].End) || evs[3].End.IsZero() {
		t.Fatalf("want two events split at %v, got %+v", motionMaxEvent, evs)
	}
}

// The analyzer ffmpeg must deliver pictures of the expected size that the
// detector can use. It runs in real time (-re) since the detector's warm-up
// is measured on the clock.
func TestMotionPipeline(t *testing.T) {
	ff := testFFmpeg(t)
	for _, tc := range []struct {
		name, src string
		events    bool
	}{
		{"still", "color=c=gray:s=640x480:r=10:d=17", false},
		{"moving", "color=c=gray:s=640x480:r=10:d=17[bg];testsrc2=s=160x120:r=10:d=17[fg];[bg][fg]overlay=x='if(gt(t,15.5),t*80-1100,-200)':y=200", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var evs []MotionEvent
			w := &motionWorker{spec: motionSpec{Cam: Camera{ID: "c"}, StorageDir: t.TempDir(), FFmpeg: ff},
				sink: func(ev MotionEvent) { mu.Lock(); evs = append(evs, ev); mu.Unlock() }}
			frames, err := w.runOnce(context.Background(), motionSource{name: "test", input: []string{"-re", "-f", "lavfi", "-i", tc.src}},
				sensitivities["medium"])
			if frames < 80 || frames > 90 {
				t.Fatalf("%d pictures (err %v), want about 85", frames, err)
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

// The substream is also copied out as a low-resolution live playlist, offered
// only while it gets new segments; the keyframe fallback writes none.
func TestMotionLiveSub(t *testing.T) {
	srcs := motionSources(Camera{ID: "c", Type: "rtsp", URL: "rtsp://cam/x?channel=1&subtype=0"})
	if len(srcs) != 2 || srcs[0].liveDir != "live-sub/c" || srcs[1].liveDir != "" {
		t.Fatalf("sources %+v", srcs)
	}
	if strings.Contains(strings.Join(motionArgs(srcs[1]), " "), "hls") {
		t.Fatal("keyframe source writes a live playlist")
	}

	ff := testFFmpeg(t)
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=10:d=9",
		"-c:v", "libx264", "-g", "10", "-pix_fmt", "yuv420p", clip).CombinedOutput(); err != nil {
		t.Skipf("no H.264 encoder: %v %s", err, out)
	}
	w := &motionWorker{spec: motionSpec{Cam: Camera{ID: "c"}, StorageDir: dir, FFmpeg: ff}, sink: func(MotionEvent) {}}
	var ready atomic.Bool
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
				if w.liveReady() {
					ready.Store(true)
				}
			}
		}
	}()
	frames, err := w.runOnce(context.Background(), motionSource{name: "test", input: []string{"-re", "-i", clip}, liveDir: "live-sub/c"},
		sensitivities["medium"])
	close(stop)
	if frames < 40 {
		t.Fatalf("%d pictures (err %v)", frames, err)
	}
	if !ready.Load() {
		t.Error("live output never offered")
	}
	if w.liveReady() {
		t.Error("live output still offered after the analyzer stopped")
	}
	if c := liveCodec(filepath.Join(dir, "live-sub", "c")); c != "h264" {
		t.Errorf("live codec %q", c)
	}

	// A live folder that cannot be made (a file is in the way) leaves the
	// analysis running, without the live output.
	blocked := t.TempDir()
	os.WriteFile(filepath.Join(blocked, "live-sub"), nil, 0o644)
	w2 := &motionWorker{spec: motionSpec{Cam: Camera{ID: "c"}, StorageDir: blocked, FFmpeg: ff}, sink: func(MotionEvent) {}}
	if frames, err := w2.runOnce(context.Background(), motionSource{name: "test", input: []string{"-i", clip}, liveDir: "live-sub/c"},
		sensitivities["medium"]); frames != 9*motionFPS || w2.liveReady() {
		t.Errorf("analysis without a live folder: %d pictures (err %v)", frames, err)
	}

	// A live output that cannot be written (here its folder is missing)
	// leaves the analysis running to the end of the input.
	cmd := exec.Command(ff, append([]string{"-nostdin"}, motionArgs(motionSource{input: []string{"-i", clip}, liveDir: "missing/c"})...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if want := motionW * motionH * 9 * motionFPS; err != nil || len(out) != want {
		t.Errorf("analysis with a failing live output: %d bytes, want %d (err %v)", len(out), want, err)
	}
}

// A live output that fails from the start (here the copied stream is raw
// video, which fMP4 cannot hold) restarts the analyzer to bring it back, and
// says why; a restart soon after that is held back, so the analysis then runs
// on without it.
func TestMotionLiveRevive(t *testing.T) {
	ff := testFFmpeg(t)
	defer func(d, lo, hi time.Duration) { liveDead, liveRetryMin, liveRetryMax = d, lo, hi }(liveDead, liveRetryMin, liveRetryMax)
	liveDead, liveRetryMin, liveRetryMax = 3*time.Second, time.Minute, 4*time.Minute
	dir := t.TempDir()
	w := &motionWorker{spec: motionSpec{Cam: Camera{ID: "c"}, StorageDir: dir, FFmpeg: ff}, sink: func(MotionEvent) {}}
	src := motionSource{name: "test", input: []string{"-re", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=10:d=8"}, liveDir: "live-sub/c"}

	began := time.Now()
	frames, err := w.runOnce(context.Background(), src, sensitivities["medium"])
	if took := time.Since(began); err == nil || !strings.Contains(err.Error(), "실시간 저화질 출력") || !strings.Contains(err.Error(), "Slave muxer") ||
		took > 6500*time.Millisecond || frames == 0 {
		t.Fatalf("after %v, %d pictures: err %v", took, frames, err)
	}
	if w.liveGap != time.Minute || time.Until(w.liveRetryAt) < 50*time.Second {
		t.Errorf("next restart after %v, in %v", w.liveGap, time.Until(w.liveRetryAt))
	}

	frames, err = w.runOnce(context.Background(), src, sensitivities["medium"])
	if frames != 8*motionFPS {
		t.Errorf("held back: %d pictures, want the whole input (err %v)", frames, err)
	}
	w.liveRetryAt = time.Time{}
	w.runOnce(context.Background(), src, sensitivities["medium"])
	if w.liveGap != 2*time.Minute {
		t.Errorf("second restart waits %v", w.liveGap)
	}

	// Once the live output works again, a later failure is not held back by
	// the waits of the earlier ones.
	clip := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=10:d=5",
		"-c:v", "libx264", "-g", "10", "-pix_fmt", "yuv420p", clip).CombinedOutput(); err != nil {
		t.Skipf("no H.264 encoder: %v %s", err, out)
	}
	w.runOnce(context.Background(), motionSource{name: "test", input: []string{"-re", "-i", clip}, liveDir: "live-sub/c"}, sensitivities["medium"])
	if w.liveGap != 0 || !w.liveRetryAt.IsZero() {
		t.Errorf("after the live output worked: wait %v, next restart at %v", w.liveGap, w.liveRetryAt)
	}
}

// The camera's clock overlay changes every second in the same spot, and its
// minute digit once a minute: both are learned as part of the scene, and
// someone walking by is still seen.
func TestDetectorIgnoresClockOverlay(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(4)), square: 20}
	d := newDetector(sensitivities["high"], 2)
	t0 := time.Now()
	frame := func(n, x int) []byte {
		f := s.frame(x, 60)
		for y := 2; y < 9; y++ { // digits in the top right corner
			for xx := 142; xx < 150; xx++ { // seconds
				f[y*motionW+xx] = byte(40 + (n/motionFPS)%2*180)
			}
			for xx := 121; xx < 129; xx++ { // minutes
				f[y*motionW+xx] = byte(40 + (n/motionFPS/60)%2*180)
			}
		}
		return f
	}
	var evs []MotionEvent
	n := 0
	// The first change of the minute digit has no history yet and may count
	// once; after that, ten quiet minutes with the clock running report nothing.
	for ; n < 2*60*motionFPS; n++ {
		d.feed(frame(n, -1), t0.Add(time.Duration(n)*frameGap))
	}
	for ; n < 12*60*motionFPS; n++ {
		evs = append(evs, d.feed(frame(n, -1), t0.Add(time.Duration(n)*frameGap))...)
	}
	if len(evs) != 0 {
		t.Fatalf("clock overlay reported as motion: %+v", evs)
	}
	for k := 0; k < 15; k++ { // someone walks across
		evs = append(evs, d.feed(frame(n, 10+8*k), t0.Add(time.Duration(n)*frameGap))...)
		n++
	}
	if len(evs) != 1 {
		t.Fatalf("walking past not seen: %+v", evs)
	}
}

// A small light that blinks briefly now and then in one spot (or a clock
// digit that differs only for a moment after it changes) is left out from
// its second blink on, while a small object crossing a few cells is seen.
func TestDetectorIgnoresRepeatedBlink(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(5)), square: 8}
	d := newDetector(sensitivities["high"], 2)
	t0 := time.Now()
	var evs []MotionEvent
	n := 0
	feed := func(x, y int) { evs = append(evs, d.feed(s.frame(x, y), t0.Add(time.Duration(n)*frameGap))...); n++ }
	for ; n < 100; n++ { // warm-up
		feed(-1, 0)
		n--
	}
	blinks := 0
	for b := 0; b < 20; b++ { // 20 minutes: a 2 s blink every minute
		before := len(evs)
		for k := 0; k < 10; k++ {
			feed(141, 1)
		}
		for k := 0; k < 290; k++ {
			feed(-1, 0)
		}
		if len(evs) > before {
			blinks++
		}
	}
	if blinks > 1 {
		t.Errorf("%d of 20 blinks reported, want at most the first", blinks)
	}
	before := len(evs)
	for k := 0; k < 12; k++ { // a small object crosses the picture
		feed(20+10*k, 80)
	}
	for k := 0; k < 40; k++ {
		feed(-1, 0)
	}
	if len(evs) == before {
		t.Error("small object crossing not seen")
	}
}

// A small or distant object crossing cell by cell along the same route,
// again and again, is seen every time.
func TestDetectorSeesRepeatedSmallCrossings(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(6)), square: 8}
	d := newDetector(sensitivities["high"], 2)
	t0 := time.Now()
	var evs []MotionEvent
	n := 0
	feed := func(x, y int) { evs = append(evs, d.feed(s.frame(x, y), t0.Add(time.Duration(n)*frameGap))...); n++ }
	for k := 0; k < 100; k++ { // warm-up
		feed(-1, 0)
	}
	seen := 0
	for pass := 0; pass < 10; pass++ { // a crossing every minute
		before := len(evs)
		for x := 20; x <= 130; x += 10 {
			feed(x, 60)
			feed(x, 60)
		}
		for n%(60*motionFPS) != 0 { // still until the next minute
			feed(-1, 0)
		}
		if len(evs) > before {
			seen++
		}
	}
	if seen != 10 {
		t.Errorf("seen %d of 10 crossings", seen)
	}
}

// With a picture every 4 s (keyframes only), lighting changes in a row do
// not teach the detector that the whole picture flickers.
func TestDetectorLightingDoesNotMaskScene(t *testing.T) {
	s := &scene{rnd: rand.New(rand.NewSource(7)), square: 20}
	d := newDetector(sensitivities["medium"], 1)
	t0 := time.Now()
	var evs []MotionEvent
	n := 0
	feed := func(x int) {
		evs = append(evs, d.feed(s.frame(x, 50), t0.Add(time.Duration(n)*4*time.Second))...)
		n++
	}
	for k := 0; k < 6; k++ { // warm-up
		feed(-1)
	}
	for _, light := range []int{60, 0, 60} { // three lighting changes in a row
		s.light = light
		feed(-1)
	}
	feed(-1)
	if len(evs) != 0 {
		t.Fatalf("lighting reported as motion: %+v", evs)
	}
	feed(40) // then something moves
	feed(70)
	if len(evs) == 0 {
		t.Error("motion after lighting changes not seen")
	}
}
