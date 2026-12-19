package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Keeping the brand mark of imou / Dahua cameras out of the picture
// (Camera.HideLogo). The mark is the "common OSD" of the VideoWidget setting,
// reachable only through Dahua's own protocol on port 37777 (DVRIP); imou
// firmware answers neither the Dahua web API nor ONVIF for it. The firmware
// draws the mark again whenever the camera starts, even though the setting
// still says off, and only switching it on and off again clears it. See
// docs/camera-settings.md.

var (
	dvripAddr    = func(host string) string { return net.JoinHostPort(host, "37777") }
	dvripTimeout = 8 * time.Second

	errDVRIPLogin   = errors.New("카메라가 로그인을 거부했습니다")
	errLogoNoOption = errors.New("이 카메라에는 로고 설정(VideoWidget.CommonOsdEnable)이 없습니다")
)

// dvrip is one logged-in DVRIP connection.
type dvrip struct {
	conn    net.Conn
	session uint32
	id      uint32
}

// dvripLogin logs in the way Dahua's own tools do: ask for the realm and a
// random number, then send "user&&" and two digests of the password.
func dvripLogin(host, user, pass string) (*dvrip, error) {
	conn, err := net.DialTimeout("tcp", dvripAddr(host), dvripTimeout)
	if err != nil {
		return nil, errUnreachable
	}
	d := &dvrip{conn: conn}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	conn.SetDeadline(time.Now().Add(dvripTimeout))
	req := make([]byte, 32)
	copy(req, []byte{0xa0, 0x01})
	copy(req[24:], []byte{0x05, 0x02, 0x01, 0x01, 0x00, 0x00, 0xa1, 0xaa})
	if _, err := conn.Write(req); err != nil {
		return nil, errUnreachable
	}
	_, body, err := d.read()
	if err != nil {
		return nil, err
	}
	realm, random := dvripField(body, "Realm"), dvripField(body, "Random")
	if realm == "" || random == "" {
		return nil, errors.New("카메라가 로그인 정보(Realm)를 보내지 않았습니다")
	}
	gen2 := md5Upper(user + ":" + realm + ":" + pass)
	login := user + "&&" + md5Upper(user+":"+random+":"+gen2) + md5Upper(user+":"+random+":"+dahuaGen1(pass))
	req = make([]byte, 32, 32+len(login))
	req[0] = 0xa0
	req[1] = 0x05
	binary.LittleEndian.PutUint32(req[4:], uint32(len(login)))
	copy(req[24:], []byte{0x05, 0x02, 0x00, 0x08, 0x00, 0x00, 0xa1, 0xaa})
	if _, err := conn.Write(append(req, login...)); err != nil {
		return nil, errUnreachable
	}
	h, _, err := d.read()
	if err != nil {
		return nil, err
	}
	switch code := uint16(h[8])<<8 | uint16(h[9]); code {
	case 0x0008: // logged in
	case 0x0100, 0x0101, 0x0104: // wrong password, unknown user, account locked
		return nil, fmt.Errorf("%w (코드 %04x)", errDVRIPLogin, code)
	default: // e.g. still starting up
		return nil, fmt.Errorf("카메라 로그인 실패 (코드 %04x)", code)
	}
	d.session = binary.LittleEndian.Uint32(h[16:])
	ok = true
	return d, nil
}

func (d *dvrip) Close() {
	d.conn.SetDeadline(time.Now().Add(time.Second))
	d.send("global.logout", nil) // frees the camera's login slot; the answer does not matter
	d.conn.Close()
}

// read reads one packet: a 32-byte header holding the body length at 4.
func (d *dvrip) read() ([]byte, []byte, error) {
	h := make([]byte, 32)
	if _, err := io.ReadFull(d.conn, h); err != nil {
		return nil, nil, errUnreachable
	}
	n := binary.LittleEndian.Uint32(h[4:])
	if n > 1<<20 {
		return nil, nil, errors.New("카메라가 알 수 없는 응답을 보냈습니다")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(d.conn, body); err != nil {
		return nil, nil, errUnreachable
	}
	return h, body, nil
}

func (d *dvrip) send(method string, params any) error {
	d.id++
	msg, _ := json.Marshal(map[string]any{"method": method, "params": params, "id": d.id, "session": d.session})
	h := make([]byte, 32, 32+len(msg))
	h[0] = 0xf6
	for i, v := range []uint32{uint32(len(msg)), d.id, 0, uint32(len(msg)), 0, d.session, 0} {
		binary.LittleEndian.PutUint32(h[4+4*i:], v)
	}
	if _, err := d.conn.Write(append(h, msg...)); err != nil {
		return errUnreachable
	}
	return nil
}

// call sends one JSON-RPC request and returns the answer's params.
func (d *dvrip) call(method string, params any) (json.RawMessage, error) {
	d.conn.SetDeadline(time.Now().Add(dvripTimeout))
	if err := d.send(method, params); err != nil {
		return nil, err
	}
	// An answer may come in several packets, and the camera may send
	// notifications before it: read until a whole answer to this call.
	var buf []byte
	for {
		_, body, err := d.read()
		if err != nil {
			return nil, err
		}
		buf = append(buf, body...)
		dec := json.NewDecoder(bytes.NewReader(buf))
		for {
			var r struct {
				ID     uint32          `json:"id"`
				Result json.RawMessage `json:"result"`
				Params json.RawMessage `json:"params"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := dec.Decode(&r); err != nil {
				if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
					break // the rest has not come yet
				}
				return nil, errors.New("카메라가 알 수 없는 응답을 보냈습니다")
			}
			if r.ID != d.id {
				buf = buf[dec.InputOffset():] // someone else's message
				dec = json.NewDecoder(bytes.NewReader(buf))
				continue
			}
			if string(r.Result) != "true" {
				if r.Error != nil {
					return nil, fmt.Errorf("%s: %s (%d)", method, r.Error.Message, r.Error.Code)
				}
				return nil, fmt.Errorf("%s: 실패", method)
			}
			return r.Params, nil
		}
	}
}

func dvripField(body []byte, key string) string {
	for _, line := range strings.Split(string(body), "\r\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && k == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func md5Upper(s string) string {
	sum := md5.Sum([]byte(s))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// dahuaGen1 is Dahua's old 8-character password hash.
func dahuaGen1(pass string) string {
	sum := md5.Sum([]byte(pass))
	out := make([]byte, 8)
	for i := range out {
		c := (int(sum[2*i]) + int(sum[2*i+1])) % 62
		switch {
		case c < 10:
			out[i] = byte('0' + c)
		case c < 36:
			out[i] = byte('A' + c - 10)
		default:
			out[i] = byte('a' + c - 36)
		}
	}
	return string(out)
}

// hideLogo turns the camera's brand mark off. last is the login session
// number the camera gave last time (0 = not known). Cameras number logins
// upward from about 1000 after each start, so a number that did not go up
// means the camera started again since, and the mark is back on screen even
// if the setting says off. It returns this login's number and what it did
// ("" = nothing needed).
func hideLogo(cam Camera, last uint32) (uint32, string, error) {
	u, err := url.Parse(cam.URL)
	if err != nil || u.Hostname() == "" {
		return 0, "", errors.New("카메라 주소가 올바르지 않습니다")
	}
	pass, _ := u.User.Password()
	d, err := dvripLogin(u.Hostname(), u.User.Username(), pass)
	if err != nil {
		return 0, "", err
	}
	defer d.Close()
	started := last == 0 || d.session <= last
	raw, err := d.call("configManager.getConfig", map[string]string{"name": "VideoWidget"})
	if err != nil {
		return 0, "", err
	}
	var p struct {
		Table json.RawMessage `json:"table"`
	}
	json.Unmarshal(raw, &p)
	on, found, err := logoState(p.Table)
	if err != nil {
		return 0, "", err
	}
	if !found {
		return 0, "", errLogoNoOption
	}
	if !on && !started {
		return d.session, "", nil
	}
	if !on { // started again: the setting says off but the mark is back
		if err := setLogo(d, p.Table, true); err != nil {
			return 0, "", err
		}
	}
	if err := setLogo(d, p.Table, false); err != nil {
		return 0, "", err
	}
	if on {
		return d.session, "로고를 껐습니다", nil
	}
	if last == 0 {
		return d.session, "로고를 다시 껐습니다 (프로그램 시작)", nil
	}
	return d.session, "카메라가 다시 켜져 로고를 다시 껐습니다", nil
}

// logoState reports whether any channel shows the mark. The table is a list
// of channels, or one channel on some models.
func logoState(table json.RawMessage) (on, found bool, err error) {
	chans, _, err := logoChannels(table)
	if err != nil {
		return false, false, err
	}
	for _, c := range chans {
		if v, ok := c["CommonOsdEnable"]; ok {
			found = true
			if b, _ := v.(bool); b {
				on = true
			}
		}
	}
	return on, found, nil
}

func logoChannels(table json.RawMessage) ([]map[string]any, bool, error) {
	dec := func(b []byte, v any) error {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber() // keep numbers exactly as the camera sent them
		return d.Decode(v)
	}
	var list []map[string]any
	if err := dec(table, &list); err == nil {
		return list, false, nil
	}
	var one map[string]any
	if err := dec(table, &one); err != nil || one == nil {
		return nil, false, errors.New("카메라의 화면 표시(VideoWidget) 설정을 읽을 수 없습니다")
	}
	return []map[string]any{one}, true, nil
}

// setLogo writes the setting back as read, with only the mark switched.
func setLogo(d *dvrip, table json.RawMessage, on bool) error {
	chans, single, err := logoChannels(table)
	if err != nil {
		return err
	}
	for _, c := range chans {
		if _, ok := c["CommonOsdEnable"]; ok {
			c["CommonOsdEnable"] = on
		}
	}
	var t any = chans
	if single {
		t = chans[0]
	}
	_, err = d.call("configManager.setConfig", map[string]any{"name": "VideoWidget", "table": t, "options": []any{}})
	return err
}

const (
	// How long after a camera's stream comes back before touching the
	// setting: a camera that has just started may still be setting itself up.
	logoSettle   = 30 * time.Second
	logoRetryMin = 30 * time.Second
	logoRetryMax = 10 * time.Minute
	logoTick     = 5 * time.Second
)

// LogoManager keeps the mark off on cameras with HideLogo. It checks a camera
// when the program starts, when the setting is turned on, and whenever the
// camera's recording comes back after a break (a camera that restarted
// drops its stream).
type LogoManager struct {
	mu     sync.Mutex
	cams   map[string]*logoCam
	status func() map[string]CamStatus
	fix    func(Camera, uint32) (uint32, string, error)
	now    func() time.Time
}

type logoCam struct {
	cam       Camera
	last      uint32 // login number seen last time
	recording bool
	due       time.Time // next check; zero = none
	busy      bool
	stopped   bool // the camera refused: wait for its settings to change
	fails     int
}

func newLogoManager(status func() map[string]CamStatus) *LogoManager {
	return &LogoManager{cams: map[string]*logoCam{}, status: status, fix: hideLogo, now: time.Now}
}

func (m *LogoManager) Apply(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]Camera{}
	for _, c := range cfg.Cameras {
		if c.HideLogo && c.Type == "rtsp" && c.URL != "" {
			want[c.ID] = c
		}
	}
	for id, lc := range m.cams {
		if c, ok := want[id]; !ok || c.URL != lc.cam.URL {
			delete(m.cams, id)
		}
	}
	for id, c := range want {
		if lc, ok := m.cams[id]; ok {
			lc.cam = c
			continue
		}
		// Checked right away; counted as recording so that a stream already
		// running does not put the check off.
		m.cams[id] = &logoCam{cam: c, due: m.now(), recording: true}
	}
}

func (m *LogoManager) loop(ctx context.Context) {
	t := time.NewTicker(logoTick)
	defer t.Stop()
	for {
		m.step()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// step notices streams that came back and starts the checks that are due.
func (m *LogoManager) step() {
	st := m.status()
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for id, lc := range m.cams {
		rec := st[id].State == "recording"
		if rec && !lc.recording && !lc.stopped {
			if d := now.Add(logoSettle); lc.due.IsZero() || lc.due.Before(d) {
				lc.due = d
			}
		}
		lc.recording = rec
		if lc.busy || lc.stopped || lc.due.IsZero() || now.Before(lc.due) {
			continue
		}
		lc.busy = true
		go m.check(id, lc)
	}
}

func (m *LogoManager) check(id string, lc *logoCam) {
	m.mu.Lock()
	cam, last := lc.cam, lc.last
	m.mu.Unlock()
	session, did, err := m.fix(cam, last)
	m.mu.Lock()
	defer m.mu.Unlock()
	lc.busy = false
	if m.cams[id] != lc || lc.cam.URL != cam.URL {
		return // the camera changed meanwhile; its new entry checks again
	}
	switch {
	case err == nil:
		lc.last, lc.fails, lc.due = session, 0, time.Time{}
		if did != "" {
			log.Printf("[%s] %s", cam.Name, did)
		}
	case errors.Is(err, errDVRIPLogin) || errors.Is(err, errLogoNoOption):
		// Trying again could lock the camera's account (and with it the
		// recording) or cannot help: wait until the settings change.
		lc.stopped, lc.due = true, time.Time{}
		log.Printf("[%s] 로고 숨기기를 멈춥니다: %v", cam.Name, err)
	default:
		lc.fails++
		wait := logoRetryMin << min(lc.fails-1, 5)
		if wait > logoRetryMax {
			wait = logoRetryMax
		}
		lc.due = m.now().Add(wait)
		if lc.fails <= 3 {
			log.Printf("[%s] 로고 숨기기 실패, %s 뒤 다시 시도: %v", cam.Name, wait, err)
		}
	}
}
