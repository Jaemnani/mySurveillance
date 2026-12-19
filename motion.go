package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Motion detection runs one small ffmpeg per camera, separate from the
// recorder so that analysis can never stall or stop a recording. It decodes
// the camera's low-resolution substream, shrinks it to a tiny gray picture a
// few times a second, and compares each picture with a slowly updated
// background. Where enough pixels differ, something moved.
const (
	motionW, motionH = 160, 120
	gridW, gridH     = 16, 12 // motion is located on this grid of cells
	motionFPS        = 5
	motionEndGap     = 5 * time.Second  // an event ends after this long without motion
	motionMaxEvent   = 10 * time.Minute // longer motion is split into several events
	motionStall      = 30 * time.Second // restart the analyzer after this long without a picture
	// Share of the pixels, or of the grid cells, that may change at once before
	// it counts as a lighting change (lights switched, infrared mode, exposure)
	// rather than motion.
	motionLightFrac = 0.6
	motionLightCell = 0.5
	// How fast the background follows still pixels, and pixels that differ
	// (slower, so a slow object is not absorbed at once): the share of the
	// difference taken per picture at motionFPS. Other picture rates are
	// scaled to the same speed in time.
	bgRate       = 0.05
	bgRateMoving = 0.01
	// A cell that keeps differing is part of the scene, not motion: the
	// camera's own clock overlay, a screen, leaves in the wind. cellActRate
	// sets how fast each cell's share of differing pictures is followed
	// (about 15 s). Above noisyCell the cell is left out until it falls
	// below quietCell, which takes about 35 s of calm: the clock's minute
	// digit differs for most of each minute and stays left out in between.
	cellActRate = 0.013
	noisyCell   = 0.5
	quietCell   = 0.1
	// A cell that starts moving on its own, the only one moving, again and
	// again in the same place is a blinking light or the clock's minute
	// digit, not someone: such starts are counted per cell, fading over
	// soloFade, and from the second one within about 20 minutes the cell is
	// left out (soloLimit). Someone moving lights several cells, and
	// different ones over time; a small or distant one moving cell by cell
	// enters a cell next to one that moved within soloNear, which does not
	// count as starting on its own.
	soloFade  = 30 * time.Minute
	soloLimit = 1.5
	soloNear  = 2 * time.Second
	// For this long after the analyzer starts it only learns the scene
	// (background and noisy cells) and reports nothing.
	motionWarmup = 15 * time.Second
)

// sensitivity sets what counts as motion.
type sensitivity struct {
	pixDiff  int     // a pixel differs when it is this much brighter or darker than the background (0-255)
	cellFrac float64 // a cell moved when this share of its pixels differ
	minCells int     // a picture has motion when at least this many cells moved
}

var sensitivities = map[string]sensitivity{
	"low":    {35, 0.30, 2},
	"medium": {25, 0.20, 1},
	"high":   {18, 0.10, 1},
}

const defaultSensitivity = "medium"

// Grid is a set of motion grid cells, bit y*gridW+x for cell (x, y).
type Grid [3]uint64

func (g *Grid) set(i int)     { g[i/64] |= 1 << (i % 64) }
func (g Grid) has(i int) bool { return g[i/64]&(1<<(i%64)) != 0 }
func (g *Grid) add(o Grid) {
	for i := range g {
		g[i] |= o[i]
	}
}
func (g Grid) count() int {
	return bits.OnesCount64(g[0]) + bits.OnesCount64(g[1]) + bits.OnesCount64(g[2])
}

func (g Grid) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%016x%016x%016x", g[0], g[1], g[2]), nil
}

func (g *Grid) UnmarshalText(b []byte) error {
	if len(b) != 48 {
		return errors.New("grid: want 48 hex digits")
	}
	for i := range g {
		if _, err := fmt.Sscanf(string(b[i*16:i*16+16]), "%016x", &g[i]); err != nil {
			return err
		}
	}
	return nil
}

// MotionEvent is one stretch of motion on one camera.
type MotionEvent struct {
	Cam   string    `json:"cam"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`   // last moment with motion; zero while it goes on
	Peak  float64   `json:"peak"`  // largest share of grid cells moving at once, 0..1
	Cells Grid      `json:"cells"` // cells that moved at some point during the event
}

// detector turns pictures into motion events.
type detector struct {
	sens    sensitivity
	confirm int // pictures in a row with motion that start an event

	bg      []float32
	cellAct [gridW * gridH]float32   // how often each cell differed lately, 0..1
	noisy   [gridW * gridH]bool      // cells left out as part of the scene
	solo    [gridW * gridH]float64   // fading count of starts on its own
	wasOn   [gridW * gridH]bool      // the cell differed in the previous picture
	lastAny [gridW * gridH]time.Time // when the cell last differed, unless it flickers
	firstAt time.Time                // time of the first picture
	lastAt  time.Time                // time of the previous picture

	run      int // pictures in a row with motion
	runStart time.Time
	runCells Grid
	runPeak  float64

	ev   *MotionEvent // the event going on, if any
	last time.Time    // last picture with motion in ev
}

func newDetector(sens sensitivity, confirm int) *detector {
	return &detector{sens: sens, confirm: confirm}
}

// rateFor converts a per-picture rate at motionFPS to dt between pictures.
func rateFor(r float64, dt time.Duration) float32 {
	dt = min(max(dt, 0), 10*time.Second)
	return float32(1 - math.Pow(1-r, dt.Seconds()*motionFPS))
}

// analyze compares one picture taken at t with the background and updates it.
func (d *detector) analyze(f []byte, t time.Time) (cells Grid, n int) {
	dt := t.Sub(d.lastAt)
	d.lastAt = t
	if d.bg == nil {
		d.firstAt = t
		d.bg = make([]float32, len(f))
		for i, v := range f {
			d.bg[i] = float32(v)
		}
		return
	}
	var counts [gridW * gridH]int
	changed := 0
	th := float32(d.sens.pixDiff)
	still, moving := rateFor(bgRate, dt), rateFor(bgRateMoving, dt)
	for y := 0; y < motionH; y++ {
		row := y * gridH / motionH * gridW
		for x := 0; x < motionW; x++ {
			i := y*motionW + x
			diff := float32(f[i]) - d.bg[i]
			if diff > th || diff < -th {
				counts[row+x*gridW/motionW]++
				changed++
				d.bg[i] += diff * moving
			} else {
				d.bg[i] += diff * still
			}
		}
	}
	need := d.sens.cellFrac * float64(motionW/gridW*motionH/gridH)
	act := rateFor(cellActRate, dt)
	fade := math.Exp(-dt.Seconds() / soloFade.Seconds())
	all := 0 // differing cells, noisy ones included
	var on [gridW * gridH]bool
	for c, k := range counts {
		if on[c] = float64(k) >= need; on[c] {
			all++
		}
	}
	// A lighting change is no motion and teaches nothing about the cells:
	// only the background is replaced.
	if float64(changed) > motionLightFrac*float64(len(f)) || float64(all) > motionLightCell*gridW*gridH {
		for i, v := range f {
			d.bg[i] = float32(v)
		}
		d.wasOn = [gridW * gridH]bool{}
		return Grid{}, 0
	}
	for c := range on {
		noisy := d.noisy[c] || d.solo[c] >= soloLimit
		d.cellAct[c] += (b2f(on[c]) - d.cellAct[c]) * act
		if a := d.cellAct[c]; a > noisyCell {
			d.noisy[c] = true
		} else if a < quietCell {
			d.noisy[c] = false
		}
		d.solo[c] *= fade
		if on[c] && !d.noisy[c] {
			d.lastAny[c] = t
		}
		if on[c] && !noisy {
			cells.set(c)
			n++
		}
	}
	if n == 1 { // one cell alone: count it if it just started
		for c := range on {
			if cells.has(c) && !d.wasOn[c] && !d.nearMotion(c, t) {
				if d.solo[c]++; d.solo[c] >= soloLimit {
					cells, n = Grid{}, 0
				}
			}
		}
	}
	d.wasOn = on
	if t.Sub(d.firstAt) < motionWarmup {
		return Grid{}, 0
	}
	return cells, n
}

// nearMotion tells whether a cell next to c differed within soloNear of t:
// then motion has moved into c rather than started there on its own.
func (d *detector) nearMotion(c int, t time.Time) bool {
	x, y := c%gridW, c/gridW
	for ny := max(0, y-1); ny <= min(gridH-1, y+1); ny++ {
		for nx := max(0, x-1); nx <= min(gridW-1, x+1); nx++ {
			nb := ny*gridW + nx
			if nb != c && !d.lastAny[nb].IsZero() && t.Sub(d.lastAny[nb]) <= soloNear {
				return true
			}
		}
	}
	return false
}

func b2f(b bool) float32 {
	if b {
		return 1
	}
	return 0
}

// feed processes one picture of motionW x motionH gray bytes taken at t.
// It returns the events that started (End is zero) or ended with it.
func (d *detector) feed(f []byte, t time.Time) []MotionEvent {
	cells, n := d.analyze(f, t)
	moving := n >= d.sens.minCells
	peak := float64(n) / (gridW * gridH)
	if moving {
		if d.run == 0 {
			d.runStart, d.runCells, d.runPeak = t, Grid{}, 0
		}
		d.run++
		d.runCells.add(cells)
		d.runPeak = max(d.runPeak, peak)
	} else {
		d.run = 0
	}

	var out []MotionEvent
	if d.ev != nil {
		if moving {
			d.ev.Cells.add(cells)
			d.ev.Peak = max(d.ev.Peak, peak)
			d.last = t
		}
		if t.Sub(d.last) > motionEndGap || t.Sub(d.ev.Start) >= motionMaxEvent {
			out = append(out, d.end())
			if moving { // split: the motion goes on in a new event
				d.ev, d.last = &MotionEvent{Start: t, Peak: peak, Cells: cells}, t
				out = append(out, *d.ev)
			}
		}
	} else if moving && d.run >= d.confirm {
		d.ev, d.last = &MotionEvent{Start: d.runStart, Peak: d.runPeak, Cells: d.runCells}, t
		out = append(out, *d.ev)
	}
	return out
}

func (d *detector) end() MotionEvent {
	ev := *d.ev
	ev.End = d.last
	d.ev = nil
	return ev
}

// flush ends the event going on, when pictures stop coming.
func (d *detector) flush() []MotionEvent {
	if d.ev == nil {
		return nil
	}
	return []MotionEvent{d.end()}
}

// substreamURL guesses the low-resolution second stream of an IP camera from
// its main stream address, or returns "".
func substreamURL(u string) string {
	switch {
	case strings.Contains(u, "subtype=0"): // Dahua and its many rebrands
		return strings.Replace(u, "subtype=0", "subtype=1", 1)
	case hikMainRe.MatchString(u): // Hikvision: channel 101 -> 102
		return hikMainRe.ReplaceAllString(u, "${1}02${2}")
	}
	return ""
}

var hikMainRe = regexp.MustCompile(`(?i)(/Streaming/Channels/\d*)01(\b|$)`)

// motionSource is one way to get pictures of a camera.
type motionSource struct {
	name      string
	input     []string // ffmpeg input options, ending with -i
	keyframes bool     // only keyframes are decoded: a picture every few seconds
	// liveDir, when set, is where the stream is also written as-is as a live
	// HLS playlist (relative to the storage folder): the low-resolution live
	// view comes from the analyzer's own connection, since cameras often
	// refuse a third one.
	liveDir string
}

// motionSources lists where pictures of an IP camera can come from, best
// first: its low-resolution substream, then only the keyframes of its main
// stream (a picture every 1-4 s; the other pictures are not decoded, which
// keeps even a large H.265 stream cheap). USB and HTTP cameras are not
// analyzed: the device or stream usually allows only one reader.
func motionSources(cam Camera) []motionSource {
	if cam.Type != "rtsp" || cam.URL == "" {
		return nil
	}
	rtsp := []string{"-rtsp_transport", "tcp", "-timeout", "15000000"}
	var out []motionSource
	if sub := substreamURL(cam.URL); sub != "" {
		out = append(out, motionSource{name: "보조 스트림", input: append(rtsp[:4:4], "-i", sub),
			liveDir: liveSubSubdir + "/" + cam.ID})
	}
	return append(out, motionSource{name: "주 스트림 키프레임", keyframes: true,
		input: append(rtsp[:4:4], "-skip_frame", "nokey", "-i", cam.URL)})
}

func motionArgs(src motionSource) []string {
	vf := fmt.Sprintf("fps=%d,scale=%d:%d:flags=area,format=gray", motionFPS, motionW, motionH)
	if src.keyframes {
		vf = fmt.Sprintf("scale=%d:%d:flags=area,format=gray", motionW, motionH)
	}
	a := append([]string{"-hide_banner", "-loglevel", "error", "-nostats"}, src.input...)
	// passthrough: one picture out per picture decoded, never repeated to
	// fill a frame rate
	a = append(a, "-map", "0:v:0", "-an", "-sn", "-dn", "-vf", vf, "-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
	if src.liveDir != "" {
		// Copied, not re-encoded, so it costs next to nothing. A failing live
		// output (disk trouble) must not stop the analysis: tee drops a slave
		// with onfail=ignore but quits once all of them failed, so a null
		// slave that cannot fail keeps it going. liveReady then simply stops
		// offering the live output.
		a = append(a, "-map", "0:v:0", "-an", "-sn", "-dn", "-c:v", "copy", "-f", "tee",
			fmt.Sprintf("[f=hls:onfail=ignore:hls_time=1:hls_list_size=6:hls_flags=delete_segments+omit_endlist:"+
				"hls_segment_type=fmp4:hls_fmp4_init_filename=init.mp4:hls_segment_filename=%s/seg%%05d.m4s]%s/index.m3u8"+
				"|[f=null:onfail=ignore]-",
				src.liveDir, src.liveDir))
	}
	return a
}

type motionSpec struct {
	Cam        Camera
	StorageDir string
	FFmpeg     string
	Sens       string
}

type motionWorker struct {
	spec   motionSpec
	sink   func(MotionEvent)
	cancel context.CancelFunc
	done   chan struct{}
	// The low-resolution live output: when it last got a new segment (unix
	// ns, 0 while not written) and its codec once known.
	liveAt    atomic.Int64
	liveCodec atomic.Value // string
	// Restarts to bring back a failed live output: the wait before the next
	// one may happen, and the earliest time for it (see liveDead).
	liveGap     time.Duration
	liveRetryAt time.Time
}

// liveFresh is how long the low-resolution live output may go without a new
// segment before it is no longer offered (segments are a keyframe interval
// long, often 2-4 s).
const liveFresh = 25 * time.Second

// liveCheck is how often the low-resolution live output is looked at.
const liveCheck = 2 * time.Second

// A live output that failed (ffmpeg drops it and goes on analyzing) is
// brought back by restarting the analyzer once it has written nothing for
// liveDead while pictures still come. Restarts that do not help wait longer
// each time, from liveRetryMin up to liveRetryMax, so a live output that
// cannot work costs the analysis a moment now and then, not every minute.
var (
	liveDead                   = time.Minute
	liveRetryMin, liveRetryMax = 2 * time.Minute, 30 * time.Minute
)

// liveReady reports whether the low-resolution live output works and plays
// everywhere: only H.264 is offered, as some browsers cannot play H.265.
func (w *motionWorker) liveReady() bool {
	at := w.liveAt.Load()
	c, _ := w.liveCodec.Load().(string)
	return at != 0 && time.Since(time.Unix(0, at)) < liveFresh && c == "h264"
}

// MotionManager runs a motion analyzer for each enabled camera.
type MotionManager struct {
	mu      sync.Mutex
	workers map[string]*motionWorker
	sink    func(MotionEvent) // receives every started and ended event; must be quick
}

func newMotionManager(sink func(MotionEvent)) *MotionManager {
	return &MotionManager{workers: map[string]*motionWorker{}, sink: sink}
}

// Apply starts, stops or restarts analyzers so they match cfg.
func (m *MotionManager) Apply(cfg Config, ffmpeg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]motionSpec{}
	if ffmpeg != "" {
		for _, c := range cfg.Cameras {
			if c.Enabled && c.Motion != "off" && len(motionSources(c)) > 0 {
				sens := c.Motion
				if sens == "" {
					sens = defaultSensitivity
				}
				c.PTZ, c.HideLogo = "", false // changing them must not restart the analyzer
				want[c.ID] = motionSpec{c, cfg.StorageDir, ffmpeg, sens}
			}
		}
	}
	for id, w := range m.workers {
		if s, ok := want[id]; !ok || !reflect.DeepEqual(s, w.spec) {
			w.cancel()
			<-w.done
			delete(m.workers, id)
		}
	}
	for id, s := range want {
		if _, ok := m.workers[id]; !ok {
			ctx, cancel := context.WithCancel(context.Background())
			w := &motionWorker{spec: s, sink: m.sink, cancel: cancel, done: make(chan struct{})}
			m.workers[id] = w
			go w.run(ctx)
		}
	}
}

// LiveSub reports whether the camera's low-resolution live view can be
// played now (see motionSource.liveDir).
func (m *MotionManager) LiveSub(id string) bool {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	return w != nil && w.liveReady()
}

func (m *MotionManager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, w := range m.workers {
		w.cancel()
		<-w.done
		delete(m.workers, id)
	}
}

// run keeps an analyzer going. A source that gives no picture at all is
// swapped for the next one, so a camera without a substream still gets
// analyzed.
func (w *motionWorker) run(ctx context.Context) {
	defer close(w.done)
	srcs := motionSources(w.spec.Cam)
	sens, ok := sensitivities[w.spec.Sens]
	if !ok {
		sens = sensitivities[defaultSensitivity]
	}
	idx, backoff := 0, 2*time.Second
	var lastErr string
	for ctx.Err() == nil {
		began := time.Now()
		frames, err := w.runOnce(ctx, srcs[idx], sens)
		if ctx.Err() != nil {
			return
		}
		if msg := fmt.Sprintf("%s: %v", srcs[idx].name, err); msg != lastErr { // log each new failure once
			log.Printf("[%s] 움직임 분석 중단, 다시 시작합니다 (%s)", w.spec.Cam.Name, msg)
			lastErr = msg
		}
		if frames == 0 {
			idx = (idx + 1) % len(srcs)
		}
		if time.Since(began) > time.Minute {
			backoff = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (w *motionWorker) runOnce(ctx context.Context, src motionSource, sens sensitivity) (frames int, err error) {
	s := w.spec
	var liveDir string
	if src.liveDir != "" {
		liveDir = filepath.Join(s.StorageDir, filepath.FromSlash(src.liveDir))
		os.RemoveAll(liveDir) // segments of an earlier run would be mistaken for new ones
		if err := os.MkdirAll(liveDir, 0o755); err != nil {
			src.liveDir, liveDir = "", "" // the live output is extra: analyze without it
		} else {
			w.liveCodec.Store("")
			defer w.liveAt.Store(0)
		}
	}
	cmd := exec.Command(s.FFmpeg, motionArgs(src)...)
	cmd.Dir = s.StorageDir
	setProcAttrs(cmd)
	lowPriority(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("ffmpeg 실행 실패: %w", err)
	}

	var tailMu sync.Mutex
	var tail, liveErr string // the last error, and why the live output failed
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			tailMu.Lock()
			tail = sc.Text()
			if liveErr == "" && strings.Contains(tail, "Slave muxer") { // tee: "Slave muxer #0 failed: ..."
				liveErr = tail
			}
			tailMu.Unlock()
		}
		io.Copy(io.Discard, stderr)
	}()

	// Kill ffmpeg when asked to stop or when pictures stop coming; either
	// way the read below then fails and the loop ends.
	var lastPic atomic.Int64
	lastPic.Store(time.Now().UnixNano())
	var stalled, liveDown atomic.Bool
	readDone, watchDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watchDone)
		t := time.NewTicker(liveCheck)
		defer t.Stop()
		liveSig, liveSince := "", time.Now() // liveSince: the start, or the newest segment
		for {
			select {
			case <-readDone:
				return
			case <-ctx.Done():
				cmd.Process.Kill()
				return
			case <-t.C:
				if liveDir != "" {
					if sig := liveDirSig(liveDir); sig != "" && sig != liveSig {
						liveSig = sig
						if c, _ := w.liveCodec.Load().(string); c == "" {
							w.liveCodec.Store(liveCodec(liveDir))
						}
						w.liveAt.Store(time.Now().UnixNano())
						liveSince, w.liveGap, w.liveRetryAt = time.Now(), 0, time.Time{} // working again: a new failure starts afresh
					} else if now := time.Now(); now.Sub(liveSince) > liveDead && now.Sub(time.Unix(0, lastPic.Load())) < liveDead &&
						!now.Before(w.liveRetryAt) {
						w.liveGap = min(max(2*w.liveGap, liveRetryMin), liveRetryMax)
						w.liveRetryAt = now.Add(w.liveGap)
						liveDown.Store(true)
						cmd.Process.Kill()
						return
					}
				}
				if time.Since(time.Unix(0, lastPic.Load())) > motionStall {
					stalled.Store(true)
					cmd.Process.Kill()
					return
				}
			}
		}
	}()

	confirm := 2
	if src.keyframes {
		confirm = 1
	}
	d := newDetector(sens, confirm)
	emit := func(evs []MotionEvent) {
		for _, ev := range evs {
			ev.Cam = s.Cam.ID
			w.sink(ev)
		}
	}
	pic := make([]byte, motionW*motionH)
	for {
		if _, err = io.ReadFull(stdout, pic); err != nil {
			break
		}
		now := time.Now()
		lastPic.Store(now.UnixNano())
		frames++
		emit(d.feed(pic, now))
	}
	close(readDone)
	<-watchDone // it may mark the live output; that must come before the reset on return
	emit(d.flush())
	cmd.Process.Kill()
	<-stderrDone
	werr := cmd.Wait()

	tailMu.Lock()
	defer tailMu.Unlock()
	switch {
	case stalled.Load():
		return frames, errors.New("영상이 들어오지 않습니다")
	case liveDown.Load():
		why := liveErr
		if why == "" {
			why = tail
		}
		return frames, fmt.Errorf("실시간 저화질 출력이 %s 동안 멈춤: %s", liveDead, redact(why))
	case tail != "":
		return frames, errors.New(redact(tail))
	case werr != nil:
		return frames, werr
	}
	return frames, err
}
