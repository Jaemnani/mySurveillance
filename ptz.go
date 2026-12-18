package main

import (
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pan, tilt and zoom for network cameras that can move, over ONVIF.
//
// Which cameras can is found out by asking each one: many fixed cameras
// (these Dahua/imou ones among them) still list a PTZ service with a
// continuous pan/tilt space, so that alone proves nothing. A camera that
// really moves also knows where it is pointing: it offers absolute or
// relative pan/tilt positions. Zoom counts when a continuous zoom speed is
// offered. The camera's "ptz" setting can force it either way.

type ptzInfo struct {
	Pan  bool `json:"pan"` // pan and tilt
	Zoom bool `json:"zoom"`
}

// ptzTarget is how to move one camera.
type ptzTarget struct {
	endpoint, profile, user, pass string
	info                          ptzInfo
	noTimeout                     bool // the camera refused ContinuousMove with a Timeout
	// What the camera said about itself, to recognize a moving model whose
	// firmware leaves out the positions (see PTZManager.infoOf).
	model         string
	continuousPan bool // offers a continuous pan/tilt speed
	positions     bool // offers absolute or relative pan/tilt positions
}

var (
	ptzXAddrRe   = regexp.MustCompile(`(?s)<[\w:]*PTZ>.*?<[\w:]*XAddr>([^<]+)<`)
	ptzProfileRe = regexp.MustCompile(`(?s)<[\w:]*Profiles[^>]*\stoken="([^"]+)"[^>]*>(.*?)</[\w:]*Profiles>`)
	ptzPosRe     = regexp.MustCompile(`AbsolutePanTiltPositionSpace|RelativePanTiltTranslationSpace`)
	ptzModelRe   = regexp.MustCompile(`<[\w:]*Model>([^<]*)<`)
	capsRe       = regexp.MustCompile(`<[\w:]*GetCapabilitiesResponse[\s>]`)
)

// ptzPorts are where the ONVIF device service is looked for, in this order.
var ptzPorts = []string{"80", "8899", "8000"}

// ptzRetry is how long a camera that could not be asked waits for the next try.
var ptzRetry = 10 * time.Minute

// ptzHold is how long one move command lasts: a viewer holding a button
// sends it again sooner. The camera is told so too, where it understands it.
var ptzHold = 2 * time.Second

// ptzProbe asks a camera whether and how it moves. A camera that answers
// but cannot move gives a zero ptzInfo and no error.
func ptzProbe(cam Camera) (ptzTarget, error) {
	u, err := url.Parse(cam.URL)
	if err != nil || u.Hostname() == "" {
		return ptzTarget{}, errors.New("카메라 주소를 해석할 수 없습니다")
	}
	t := ptzTarget{user: u.User.Username()}
	t.pass, _ = u.User.Password()
	var caps string
	var dev *url.URL
	last := errUnreachable
	for _, port := range ptzPorts {
		d := &url.URL{Scheme: "http", Host: net.JoinHostPort(u.Hostname(), port), Path: "/onvif/device_service"}
		body, err := onvifCall(d.String(), t.user, t.pass, `<GetCapabilities xmlns="http://www.onvif.org/ver10/device/wsdl"><Category>All</Category></GetCapabilities>`)
		if err == nil && capsRe.MatchString(body) {
			caps, dev = body, d
			break
		}
		if err == nil {
			err = errors.New("ONVIF 응답이 아닙니다") // a web page answering anything with 200
		}
		if err == errONVIFAuth {
			return ptzTarget{}, err
		}
		if err != errUnreachable {
			last = err // something answered there, but not ONVIF
		}
	}
	if dev == nil {
		return ptzTarget{}, last
	}
	m := ptzXAddrRe.FindStringSubmatch(caps)
	if m == nil {
		return t, nil // no PTZ service
	}
	t.endpoint = sameHost(m[1], dev)
	media := dev.String()
	if mm := mediaXAddrRe.FindStringSubmatch(caps); mm != nil {
		media = sameHost(mm[1], dev)
	}
	profiles, err := onvifCall(media, t.user, t.pass, `<GetProfiles xmlns="http://www.onvif.org/ver10/media/wsdl"/>`)
	if err != nil {
		return ptzTarget{}, err
	}
	for _, p := range ptzProfileRe.FindAllStringSubmatch(profiles, -1) {
		if strings.Contains(p[2], "PTZConfiguration") {
			t.profile = html.UnescapeString(p[1])
			break
		}
	}
	if t.profile == "" {
		return t, nil // no profile can move
	}
	nodes, err := onvifCall(t.endpoint, t.user, t.pass, `<GetNodes xmlns="http://www.onvif.org/ver20/ptz/wsdl"/>`)
	if err != nil {
		return ptzTarget{}, err
	}
	t.continuousPan = strings.Contains(nodes, "ContinuousPanTiltVelocitySpace")
	t.positions = ptzPosRe.MatchString(nodes)
	t.info = ptzInfo{
		Pan:  t.continuousPan && (cam.PTZ == "on" || t.positions),
		Zoom: strings.Contains(nodes, "ContinuousZoomVelocitySpace"),
	}
	if info, err := onvifCall(dev.String(), t.user, t.pass, `<GetDeviceInformation xmlns="http://www.onvif.org/ver10/device/wsdl"/>`); err == nil {
		if m := ptzModelRe.FindStringSubmatch(info); m != nil {
			t.model = strings.TrimSpace(html.UnescapeString(m[1]))
		}
	}
	return t, nil
}

// sameHost keeps the camera's address but takes the port and path of an
// address the camera reported (it sometimes reports another host).
func sameHost(xaddr string, dev *url.URL) string {
	x, err := url.Parse(strings.TrimSpace(html.UnescapeString(xaddr)))
	if err != nil || (x.Scheme != "http" && x.Scheme != "https") {
		return dev.String()
	}
	if port := x.Port(); port != "" {
		x.Host = net.JoinHostPort(dev.Hostname(), port)
	} else {
		x.Host = dev.Hostname()
	}
	return x.String()
}

// PTZManager finds out which cameras move and moves them.
type PTZManager struct {
	mu       sync.Mutex
	cams     map[string]*ptzCam
	retiring map[*ptzCam]bool // removed or changed while moving: being stopped
	probe    func(Camera) (ptzTarget, error)
	closed   bool // the server is stopping: no more moves
}

type ptzCam struct {
	cam       Camera
	target    ptzTarget
	known     bool // probed with an answer
	busy      bool // being probed now
	nextTry   time.Time
	halt      *time.Timer // stops the camera if no newer command comes (see Move)
	gen       int         // counts commands, so a stop armed for an older one stands down
	cmdMu     sync.Mutex  // one command at a time, so they reach the camera in the order counted
	moved     bool        // a move was sent and no stop got through since
	sameModel bool        // counts as moving from another camera of its model (logged once)
}

func newPTZManager() *PTZManager {
	return &PTZManager{cams: map[string]*ptzCam{}, retiring: map[*ptzCam]bool{}, probe: ptzProbe}
}

// Apply follows the camera list: network cameras are asked again when their
// address or PTZ setting changes, and forgotten when removed or set to off.
func (m *PTZManager) Apply(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]Camera{}
	for _, c := range cfg.Cameras {
		if c.Type == "rtsp" && c.URL != "" && c.PTZ != "off" {
			want[c.ID] = c
		}
	}
	for id, pc := range m.cams {
		if c, ok := want[id]; !ok || c.URL != pc.cam.URL || c.PTZ != pc.cam.PTZ {
			if pc.halt != nil || pc.moved { // it may be moving: stop it now, at its old address
				if pc.halt != nil {
					pc.halt.Stop()
				}
				m.retiring[pc] = true
				pc.halt = m.haltAfter(pc, pc.gen, pc.target, 0, ptzStopTries)
			}
			delete(m.cams, id)
		}
	}
	for id, c := range want {
		if _, ok := m.cams[id]; !ok {
			m.cams[id] = &ptzCam{cam: c}
			m.start(id)
		}
	}
}

// start probes a camera in the background; m.mu is held.
func (m *PTZManager) start(id string) {
	pc := m.cams[id]
	if pc == nil || pc.busy || pc.known || time.Now().Before(pc.nextTry) {
		return
	}
	pc.busy = true
	go func() {
		t, err := m.probe(pc.cam)
		m.mu.Lock()
		defer m.mu.Unlock()
		pc.busy = false
		if m.cams[id] != pc {
			return // the camera changed meanwhile
		}
		if err != nil {
			pc.nextTry = time.Now().Add(ptzRetry)
			log.Printf("[%s] PTZ 확인 실패, %s 뒤 다시 확인합니다: %v", pc.cam.Name, ptzRetry, err)
			return
		}
		pc.target, pc.known = t, true
		if t.info.Pan || t.info.Zoom {
			log.Printf("[%s] PTZ 카메라: 상하좌우 %v, 줌 %v", pc.cam.Name, t.info.Pan, t.info.Zoom)
		}
	}()
}

// Info reports how a camera moves, if it does; a camera that could not be
// asked yet is asked again when due.
func (m *PTZManager) Info(id string) (ptzInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pc := m.cams[id]
	if pc == nil {
		return ptzInfo{}, false
	}
	if !pc.known {
		m.start(id)
		return ptzInfo{}, false
	}
	i := m.infoOf(pc)
	return i, i.Pan || i.Zoom
}

// infoOf is how a camera moves. Older firmware of a moving model can leave
// out the positions and then looks just like a fixed camera; such a camera
// counts as moving when another camera of the same model showed positions.
// m.mu is held.
func (m *PTZManager) infoOf(pc *ptzCam) ptzInfo {
	i, t := pc.target.info, pc.target
	if i.Pan || !t.continuousPan || t.model == "" || pc.cam.PTZ != "" {
		return i
	}
	for _, o := range m.cams {
		if o != pc && o.known && o.target.positions && o.target.model == t.model {
			i.Pan = true
			if !pc.sameModel {
				pc.sameModel = true
				log.Printf("[%s] PTZ 카메라로 봅니다: 같은 모델(%s)의 %s이(가) 화면 이동을 지원합니다", pc.cam.Name, t.model, o.cam.Name)
			}
			break
		}
	}
	return i
}

var errNoPTZ = errors.New("이 카메라는 화면 이동을 지원하지 않습니다")

// A stop that failed is sent again, this many times in all, this far apart.
var ptzStopTries, ptzStopGap = 3, time.Second

// Move starts moving a camera at the given speeds (-1..1; x right, y up, z
// in), for ptzHold unless sent again; all zero stops it.
//
// Each move arms a stop of its own, for the camera it went to, ptzHold
// later; a newer command takes its place. So the camera stops when the viewer
// goes quiet, when a later command fails, and when the camera is removed or
// changed meanwhile. A stop that fails is sent again a few times.
func (m *PTZManager) Move(id string, x, y, z float64) error {
	m.mu.Lock()
	pc := m.cams[id]
	ok := pc != nil && pc.known && (m.infoOf(pc).Pan || pc.target.info.Zoom)
	m.mu.Unlock()
	if !ok {
		return errNoPTZ
	}
	moving := x != 0 || y != 0 || z != 0
	// Viewers may send at the same time: a stop must not reach the camera
	// before a move counted earlier. (Never taken while holding m.mu.)
	pc.cmdMu.Lock()
	defer pc.cmdMu.Unlock()
	m.mu.Lock()
	if m.closed && moving { // checked where moved is set, so StopAll sees every move it lets through
		m.mu.Unlock()
		return errClosing
	}
	if m.cams[id] != pc { // removed or changed meanwhile
		m.mu.Unlock()
		return errNoPTZ
	}
	t := pc.target
	t.info = m.infoOf(pc)
	pc.gen++
	gen := pc.gen
	if pc.halt != nil {
		pc.halt.Stop()
		pc.halt = nil
	}
	pc.moved = pc.moved || moving
	m.mu.Unlock()

	refused, err := t.command(x, y, z)

	m.mu.Lock()
	defer m.mu.Unlock()
	if refused {
		pc.target.noTimeout = true
	}
	if !moving && err == nil {
		pc.moved = false
	}
	if moving {
		pc.halt = m.haltAfter(pc, gen, t, ptzHold, ptzStopTries) // even if it failed: it may have arrived
	} else if err != nil {
		pc.halt = m.haltAfter(pc, gen, t, ptzStopGap, ptzStopTries-1)
	}
	return err
}

// haltAfter stops camera t after d, unless a newer command for pc came by
// then, trying up to tries times; m.mu is held.
func (m *PTZManager) haltAfter(pc *ptzCam, gen int, t ptzTarget, d time.Duration, tries int) *time.Timer {
	return time.AfterFunc(d, func() {
		pc.cmdMu.Lock()
		defer pc.cmdMu.Unlock()
		m.mu.Lock()
		current := pc.gen == gen
		m.mu.Unlock()
		if !current {
			return // a newer command came
		}
		_, err := t.command(0, 0, 0)
		m.mu.Lock()
		defer m.mu.Unlock()
		if err == nil {
			pc.moved = false
		}
		if err == nil || tries <= 1 {
			delete(m.retiring, pc)
		}
		if pc.halt = nil; err != nil && tries > 1 {
			pc.halt = m.haltAfter(pc, gen, t, ptzStopGap, tries-1)
		}
	})
}

var errClosing = errors.New("서버가 종료 중입니다")

// StopAll stops every camera that may still be moving, before the server
// exits: for a camera that takes no Timeout the stop armed by its last move
// would otherwise never come; cameras removed or changed while being
// stopped included. A stop that fails is sent again, as in Move;
// it returns once each camera got one, or ran out of tries.
func (m *PTZManager) StopAll() {
	m.mu.Lock()
	m.closed = true
	var moved []*ptzCam
	for _, pc := range m.cams {
		if pc.moved {
			moved = append(moved, pc)
		}
	}
	for pc := range m.retiring {
		moved = append(moved, pc)
	}
	for _, pc := range moved {
		if pc.halt != nil {
			pc.halt.Stop()
			pc.halt = nil
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, pc := range moved {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pc.cmdMu.Lock() // after a move on its way
			defer pc.cmdMu.Unlock()
			m.mu.Lock()
			pc.gen++ // what the move armed stands down
			t := pc.target
			m.mu.Unlock()
			for i := 0; i < ptzStopTries; i++ {
				if i > 0 {
					time.Sleep(ptzStopGap)
				}
				if _, err := t.command(0, 0, 0); err == nil {
					return
				}
			}
		}()
	}
	wg.Wait()
}

// command sends one move (or, all zero, a stop) to the camera. refused
// reports that it does not take a Timeout with a move, so later ones leave
// it out.
func (t ptzTarget) command(x, y, z float64) (refused bool, err error) {
	clamp := func(v float64) string {
		v = max(-1, min(1, v))
		return strconv.FormatFloat(v, 'f', 3, 64)
	}
	if !t.info.Pan {
		x, y = 0, 0
	}
	if !t.info.Zoom {
		z = 0
	}
	prof := `<ProfileToken>` + html.EscapeString(t.profile) + `</ProfileToken>`
	if x == 0 && y == 0 && z == 0 {
		_, err := onvifCall(t.endpoint, t.user, t.pass, `<Stop xmlns="http://www.onvif.org/ver20/ptz/wsdl">`+prof+
			`<PanTilt>true</PanTilt><Zoom>true</Zoom></Stop>`)
		return false, err
	}
	v := ""
	if t.info.Pan {
		v += fmt.Sprintf(`<PanTilt xmlns="http://www.onvif.org/ver10/schema" x="%s" y="%s"/>`, clamp(x), clamp(y))
	}
	if t.info.Zoom {
		v += fmt.Sprintf(`<Zoom xmlns="http://www.onvif.org/ver10/schema" x="%s"/>`, clamp(z))
	}
	body := `<ContinuousMove xmlns="http://www.onvif.org/ver20/ptz/wsdl">` + prof + `<Velocity>` + v + `</Velocity>`
	if !t.noTimeout {
		// The camera stops by itself if the next command never comes, even
		// when this server is gone too.
		_, err := onvifCall(t.endpoint, t.user, t.pass, body+fmt.Sprintf(`<Timeout>PT%gS</Timeout></ContinuousMove>`, ptzHold.Seconds()))
		if err == nil || err == errUnreachable {
			return false, err
		}
		refused = true
	}
	_, err = onvifCall(t.endpoint, t.user, t.pass, body+`</ContinuousMove>`)
	return refused, err
}

// handlePTZ moves a camera: {"x": -1..1, "y": -1..1, "zoom": -1..1}, x to
// the right, y up, zoom in; all zero (or {}) stops it.
func (a *App) handlePTZ(w http.ResponseWriter, r *http.Request) {
	var req struct {
		X    float64 `json:"x"`
		Y    float64 `json:"y"`
		Zoom float64 `json:"zoom"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	switch err := a.ptz.Move(r.PathValue("id"), req.X, req.Y, req.Zoom); {
	case err == errNoPTZ:
		writeErr(w, 404, err.Error())
	case err != nil:
		writeErr(w, 502, err.Error())
	default:
		writeJSON(w, 200, map[string]bool{"ok": true})
	}
}
