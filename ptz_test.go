package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePTZCamera answers the ONVIF calls the PTZ code makes, like these
// cameras do, and records the move commands it gets.
type fakePTZCamera struct {
	mu        sync.Mutex
	nodes     string // what GetNodes lists
	noPTZ     bool   // no PTZ service at all
	noTimeout bool   // refuses ContinuousMove with a Timeout
	password  string
	failMoves bool          // answers moves with an error
	failStops int           // answers this many stops with an error
	moveDelay time.Duration // takes this long to handle a move
	calls     []string
}

const continuousPT = `<tt:ContinuousPanTiltVelocitySpace><tt:URI>x</tt:URI></tt:ContinuousPanTiltVelocitySpace>`

func (f *fakePTZCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	f.mu.Lock()
	delay := f.moveDelay
	f.mu.Unlock()
	if strings.Contains(body, "<ContinuousMove") && delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.password != "" && !strings.Contains(body, "<Username>admin</Username>") {
		w.WriteHeader(401)
		return
	}
	// The camera reports addresses on another host; only the port and path count.
	_, port, _ := net.SplitHostPort(r.Host)
	reply := func(s string) { w.Write([]byte(`<s:Envelope><s:Body>` + s + `</s:Body></s:Envelope>`)) }
	switch {
	case strings.Contains(body, "<GetCapabilities"):
		caps := `<tt:Media><tt:XAddr>http://10.9.9.9:` + port + `/onvif/media_service</tt:XAddr></tt:Media>`
		if !f.noPTZ {
			caps += `<tt:PTZ><tt:XAddr>http://10.9.9.9:` + port + `/onvif/ptz_service</tt:XAddr></tt:PTZ>`
		}
		reply(`<tds:GetCapabilitiesResponse><tds:Capabilities>` + caps + `</tds:Capabilities></tds:GetCapabilitiesResponse>`)
	case strings.Contains(body, "<GetDeviceInformation"):
		reply(`<tds:GetDeviceInformationResponse><tds:Manufacturer>LC</tds:Manufacturer><tds:Model>IPC-TEST-1</tds:Model></tds:GetDeviceInformationResponse>`)
	case strings.Contains(body, "<GetProfiles") && r.URL.Path == "/onvif/media_service":
		reply(`<trt:GetProfilesResponse><trt:Profiles fixed="true" token="Profile000"><tt:Name>Main</tt:Name>` +
			`<tt:PTZConfiguration token="PTZ000"><tt:NodeToken>PTZ000</tt:NodeToken></tt:PTZConfiguration></trt:Profiles>` +
			`<trt:Profiles token="Profile001"><tt:Name>Sub</tt:Name></trt:Profiles></trt:GetProfilesResponse>`)
	case strings.Contains(body, "<GetNodes") && r.URL.Path == "/onvif/ptz_service":
		reply(`<tptz:GetNodesResponse><tptz:PTZNode token="PTZ000"><tt:SupportedPTZSpaces>` + f.nodes + `</tt:SupportedPTZSpaces></tptz:PTZNode></tptz:GetNodesResponse>`)
	case (strings.Contains(body, "<ContinuousMove") || strings.Contains(body, "<Stop")) && r.URL.Path == "/onvif/ptz_service":
		isStop := strings.Contains(body, "<Stop")
		if (f.noTimeout && strings.Contains(body, "<Timeout>")) || (!isStop && f.failMoves) || (isStop && f.failStops > 0) {
			if isStop {
				f.failStops--
			}
			w.WriteHeader(500)
			w.Write([]byte(`<s:Envelope><s:Body><s:Fault><s:Reason><s:Text>Timeout not supported</s:Text></s:Reason></s:Fault></s:Body></s:Envelope>`))
			return
		}
		i := strings.Index(body, "<s:Body>")
		f.calls = append(f.calls, strings.TrimSuffix(body[i+8:], "</s:Body></s:Envelope>"))
		reply(`<tptz:ContinuousMoveResponse/>`)
	default:
		w.WriteHeader(400)
	}
}

func (f *fakePTZCamera) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// startFakePTZ serves f and points the PTZ code at it, returning the URL of
// a camera on it.
func startFakePTZ(t *testing.T, f *fakePTZCamera) string {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	old := ptzPorts
	ptzPorts = []string{"1", port} // the first one has nothing listening
	t.Cleanup(func() { ptzPorts = old })
	return "rtsp://admin:pw@127.0.0.1:554/cam/realmonitor?channel=1&subtype=0"
}

// ptzInfoWait waits for the background probe to answer.
func ptzInfoWait(m *PTZManager, id string) (ptzInfo, bool) {
	for i := 0; i < 100; i++ {
		m.mu.Lock()
		pc := m.cams[id]
		done := pc != nil && !pc.busy && (pc.known || !pc.nextTry.IsZero())
		m.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return m.Info(id)
}

func TestPTZDetect(t *testing.T) {
	for _, tc := range []struct {
		name, setting, nodes string
		noPTZ                bool
		want                 ptzInfo
		ok                   bool
	}{
		{"moves", "", continuousPT + `<tt:AbsolutePanTiltPositionSpace/><tt:RelativePanTiltTranslationSpace/>`, false, ptzInfo{Pan: true}, true},
		{"moves and zooms", "", continuousPT + `<tt:RelativePanTiltTranslationSpace/><tt:ContinuousZoomVelocitySpace/>`, false, ptzInfo{Pan: true, Zoom: true}, true},
		{"fixed camera with a PTZ stub", "", continuousPT, false, ptzInfo{}, false},
		{"stub, but set to on", "on", continuousPT, false, ptzInfo{Pan: true}, true},
		{"no PTZ service", "", "", true, ptzInfo{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := startFakePTZ(t, &fakePTZCamera{nodes: tc.nodes, noPTZ: tc.noPTZ})
			m := newPTZManager()
			m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url, PTZ: tc.setting}}})
			if got, ok := ptzInfoWait(m, "c"); got != tc.want || ok != tc.ok {
				t.Errorf("got %+v %v, want %+v %v", got, ok, tc.want, tc.ok)
			}
		})
	}

	// Off is not even asked; USB cameras neither.
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "a", Type: "rtsp", URL: "rtsp://x/", PTZ: "off"}, {ID: "b", Type: "usb", VideoDevice: "cam"}}})
	if len(m.cams) != 0 {
		t.Errorf("asked %d cameras", len(m.cams))
	}
}

func TestPTZWrongPasswordRetriesLater(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, password: "x"}
	url := strings.Replace(startFakePTZ(t, f), "admin:pw", "other:pw", 1)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	if _, ok := ptzInfoWait(m, "c"); ok {
		t.Fatal("offered with a wrong password")
	}
	m.mu.Lock()
	next := m.cams["c"].nextTry
	m.mu.Unlock()
	if time.Until(next) < ptzRetry-time.Minute {
		t.Errorf("next try in %v", time.Until(next))
	}
	// The right password (a changed camera address) is asked at once.
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: strings.Replace(url, "other:pw", "admin:pw", 1)}}})
	if _, ok := ptzInfoWait(m, "c"); !ok {
		t.Error("not offered after the address was fixed")
	}
}

func TestPTZMove(t *testing.T) {
	defer func(d time.Duration) { ptzHold = d }(ptzHold)
	ptzHold = 300 * time.Millisecond
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")

	if err := m.Move("c", 0.5, -2, 1); err != nil { // zoom is ignored: this camera has none
		t.Fatal(err)
	}
	if err := m.Move("c", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	calls := f.took()
	if len(calls) != 2 ||
		!strings.Contains(calls[0], `<ContinuousMove xmlns="http://www.onvif.org/ver20/ptz/wsdl"><ProfileToken>Profile000</ProfileToken>`) ||
		!strings.Contains(calls[0], `<PanTilt xmlns="http://www.onvif.org/ver10/schema" x="0.500" y="-1.000"/>`) ||
		strings.Contains(calls[0], "<Zoom") || !strings.Contains(calls[0], "<Timeout>PT0.3S</Timeout>") ||
		!strings.Contains(calls[1], "<Stop ") || !strings.Contains(calls[1], "<ProfileToken>Profile000</ProfileToken>") {
		t.Fatalf("calls %q", calls)
	}

	// A viewer that stops sending (its connection dropped) stops the camera.
	m.Move("c", 0, 1, 0)
	time.Sleep(3 * ptzHold)
	if calls := f.took(); len(calls) != 4 || !strings.Contains(calls[3], "<Stop ") {
		t.Errorf("after the viewer went quiet: %q", calls[2:])
	}
	// Sending again in time keeps it moving.
	m.Move("c", 0, 1, 0)
	time.Sleep(ptzHold * 2 / 3)
	m.Move("c", 0, 1, 0)
	time.Sleep(ptzHold * 2 / 3)
	if calls := f.took(); len(calls) != 6 || strings.Contains(calls[5], "<Stop ") {
		t.Errorf("kept moving: %q", calls[4:])
	}
	m.Move("c", 0, 0, 0)

	if err := m.Move("other", 1, 0, 0); err != errNoPTZ {
		t.Errorf("unknown camera: %v", err)
	}
}

func TestPTZWithoutTimeout(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")
	for i := 0; i < 2; i++ {
		if err := m.Move("c", 1, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	m.Move("c", 0, 0, 0)
	if calls := f.took(); len(calls) != 3 || strings.Contains(calls[0], "<Timeout>") || !m.cams["c"].target.noTimeout {
		t.Errorf("calls %q", calls)
	}
}

func TestHandlePTZ(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`}
	url := startFakePTZ(t, f)
	a := &App{ptz: newPTZManager()}
	a.ptz.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(a.ptz, "c")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/cameras/{id}/ptz", a.handlePTZ)
	for _, tc := range []struct {
		id, body string
		code     int
	}{
		{"c", `{"x":-0.5}`, 200},
		{"c", `{}`, 200},
		{"nope", `{"x":1}`, 404},
		{"c", `not json`, 400},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/cameras/"+tc.id+"/ptz", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("%s %s: %d %s", tc.id, tc.body, rec.Code, rec.Body)
		}
	}
	if calls := f.took(); len(calls) != 2 || !strings.Contains(calls[0], `x="-0.500" y="0.000"`) || !strings.Contains(calls[1], "<Stop ") {
		t.Errorf("calls %q", calls)
	}
}

// Changing only the PTZ setting must not restart the recording or the motion
// analysis.
func TestPTZSettingKeepsRecording(t *testing.T) {
	c := Camera{ID: "c", Name: "c", Type: "rtsp", URL: "rtsp://x/", Enabled: true}
	m := newManager()
	defer m.StopAll()
	m.Apply(Config{Cameras: []Camera{c}}, "ffmpeg-that-does-not-exist")
	before := m.workers["c"]
	c.PTZ = "off"
	m.Apply(Config{Cameras: []Camera{c}}, "ffmpeg-that-does-not-exist")
	if m.workers["c"] != before {
		t.Error("recording restarted")
	}
}

// The stop armed by a move still comes when a later command fails, when the
// camera is removed meanwhile (to the camera that moved), and again when it
// fails itself.
func TestPTZStopsInAnyCase(t *testing.T) {
	defer func(h, g time.Duration) { ptzHold, ptzStopGap = h, g }(ptzHold, ptzStopGap)
	ptzHold, ptzStopGap = 300*time.Millisecond, 100*time.Millisecond
	stops := func(f *fakePTZCamera) int {
		n := 0
		for _, c := range f.took() {
			if strings.Contains(c, "<Stop ") {
				n++
			}
		}
		return n
	}
	setup := func(f *fakePTZCamera) (*PTZManager, Config) {
		url := startFakePTZ(t, f)
		m := newPTZManager()
		cfg := Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}}
		m.Apply(cfg)
		ptzInfoWait(m, "c")
		return m, cfg
	}

	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	m, _ := setup(f)
	m.Move("c", 1, 0, 0)
	f.mu.Lock()
	f.failMoves = true
	f.mu.Unlock()
	if err := m.Move("c", 1, 0, 0); err == nil {
		t.Fatal("the renewal did not fail")
	}
	time.Sleep(2 * ptzHold)
	if n := stops(f); n != 1 {
		t.Errorf("after a failed renewal: %d stops", n)
	}

	f = &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	m, _ = setup(f)
	m.Move("c", 0, 1, 0)
	m.Apply(Config{}) // removed while moving
	time.Sleep(ptzHold / 2)
	if n := stops(f); n != 1 {
		t.Errorf("after removal: %d stops", n)
	}
	time.Sleep(ptzHold)
	if n := stops(f); n != 1 {
		t.Errorf("after removal, later: %d stops", n)
	}

	f = &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, failStops: 2}
	m, _ = setup(f)
	m.Move("c", 0, 1, 0)
	if err := m.Move("c", 0, 0, 0); err == nil {
		t.Fatal("the stop did not fail")
	}
	time.Sleep(5 * ptzStopGap)
	if n := stops(f); n != 1 {
		t.Errorf("a failing stop: %d stops got through", n)
	}
	// A new move in between replaces the retries.
	f.mu.Lock()
	f.failStops = 5
	f.mu.Unlock()
	m.Move("c", 0, 0, 0)
	m.Move("c", 1, 0, 0)
	time.Sleep(ptzStopGap * 3 / 2)
	if n := stops(f); n != 1 {
		t.Errorf("a stop retry overrode a newer move: %d stops", n)
	}
	f.mu.Lock()
	f.failStops = 0
	f.mu.Unlock()
	time.Sleep(2 * ptzHold)
	if n := stops(f); n != 2 {
		t.Errorf("the newer move was not stopped: %d stops", n)
	}
}

// Two viewers at once: a stop sent while a slow move is on its way reaches
// the camera after it.
func TestPTZCommandsInOrder(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true, moveDelay: 300 * time.Millisecond}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")
	m.Move("c", 1, 0, 0) // learns that the camera takes no Timeout
	m.Move("c", 0, 0, 0)
	done := make(chan struct{})
	go func() { m.Move("c", 1, 0, 0); close(done) }()
	time.Sleep(50 * time.Millisecond)
	m.Move("c", 0, 0, 0)
	<-done
	calls := f.took()
	if len(calls) != 4 || !strings.Contains(calls[2], "<ContinuousMove") || !strings.Contains(calls[3], "<Stop ") {
		t.Errorf("order %q", calls)
	}
}

// Shutting down stops a camera that is still moving (one that takes no
// Timeout would go on for good), waits for a move on its way, and takes no
// more moves.
func TestPTZStopAll(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}, {ID: "d", Name: "d", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")
	ptzInfoWait(m, "d")
	m.Move("c", 1, 0, 0) // learns that the camera takes no Timeout
	m.Move("d", 1, 0, 0)
	m.Move("d", 0, 0, 0) // d is still
	f.mu.Lock()
	f.moveDelay = 200 * time.Millisecond
	f.mu.Unlock()
	go m.Move("c", 0, 1, 0)
	time.Sleep(50 * time.Millisecond)
	m.StopAll()
	calls := f.took()
	if n := len(calls); n != 5 || !strings.Contains(calls[3], "<ContinuousMove") || !strings.Contains(calls[4], "<Stop ") {
		t.Errorf("calls %q", calls)
	}
	if err := m.Move("c", 1, 0, 0); err != errClosing {
		t.Errorf("a move after StopAll: %v", err)
	}
}

// A web page on the first port that answers anything with 200 is not taken
// for the camera's ONVIF service.
func TestPTZSkipsWebPage(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><body>camera web page</body></html>"))
	}))
	defer page.Close()
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`}
	url := startFakePTZ(t, f)
	_, pagePort, _ := net.SplitHostPort(page.Listener.Addr().String())
	ptzPorts = append([]string{pagePort}, ptzPorts...)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	if got, ok := ptzInfoWait(m, "c"); !ok || !got.Pan {
		t.Errorf("got %+v %v", got, ok)
	}
}

// A stop that fails at shutdown is sent again before it returns.
func TestPTZStopAllRetries(t *testing.T) {
	defer func(g time.Duration) { ptzStopGap = g }(ptzStopGap)
	ptzStopGap = 50 * time.Millisecond
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")
	m.Move("c", 1, 0, 0)
	f.mu.Lock()
	f.failStops = 1
	f.mu.Unlock()
	m.StopAll()
	if calls := f.took(); len(calls) != 2 || !strings.Contains(calls[1], "<Stop ") {
		t.Errorf("calls %q", calls)
	}
}

// A camera removed while moving, whose stop failed and waits to be sent
// again, is stopped at shutdown before it returns.
func TestPTZStopAllRetiring(t *testing.T) {
	defer func(g time.Duration) { ptzStopGap = g }(ptzStopGap)
	ptzStopGap = time.Hour // the retry would come too late
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`, noTimeout: true}
	url := startFakePTZ(t, f)
	m := newPTZManager()
	m.Apply(Config{Cameras: []Camera{{ID: "c", Name: "c", Type: "rtsp", URL: url}}})
	ptzInfoWait(m, "c")
	m.Move("c", 1, 0, 0)
	f.mu.Lock()
	f.failStops = 1
	f.mu.Unlock()
	m.Apply(Config{})
	time.Sleep(100 * time.Millisecond) // its stop failed
	if calls := f.took(); len(calls) != 1 {
		t.Fatalf("before shutdown: %q", calls)
	}
	m.StopAll()
	if calls := f.took(); len(calls) != 2 || !strings.Contains(calls[1], "<Stop ") {
		t.Errorf("calls %q", calls)
	}
}

// Older firmware of a moving model leaves out the positions and looks like
// a fixed camera; it counts as moving when a camera of the same model with
// newer firmware shows them. A fixed model, or that firmware alone, does not.
func TestPTZSameModel(t *testing.T) {
	f := &fakePTZCamera{nodes: continuousPT + `<tt:AbsolutePanTiltPositionSpace/>`}
	if tg, err := ptzProbe(Camera{URL: startFakePTZ(t, f)}); err != nil || tg.model != "IPC-TEST-1" || !tg.continuousPan || !tg.positions {
		t.Fatalf("probe: %+v %v", tg, err)
	}

	probe := func(c Camera) (ptzTarget, error) {
		switch c.ID {
		case "new":
			return ptzTarget{model: "GS7E", continuousPan: true, positions: true, info: ptzInfo{Pan: true}}, nil
		case "old":
			return ptzTarget{model: "GS7E", continuousPan: true}, nil
		}
		return ptzTarget{model: "F22", continuousPan: true}, nil
	}
	cams := []Camera{{ID: "old", Type: "rtsp", URL: "rtsp://a/"}, {ID: "new", Type: "rtsp", URL: "rtsp://b/"}, {ID: "fixed", Type: "rtsp", URL: "rtsp://c/"}}
	m := newPTZManager()
	m.probe = probe
	m.Apply(Config{Cameras: cams})
	for _, id := range []string{"old", "new", "fixed"} {
		ptzInfoWait(m, id)
	}
	for id, want := range map[string]bool{"old": true, "new": true, "fixed": false} {
		if got, ok := m.Info(id); ok != want || got.Pan != want {
			t.Errorf("%s: %+v %v", id, got, ok)
		}
	}

	m = newPTZManager()
	m.probe = probe
	m.Apply(Config{Cameras: cams[:1]})
	if _, ok := ptzInfoWait(m, "old"); ok {
		t.Error("the old firmware alone counts as moving")
	}
}
