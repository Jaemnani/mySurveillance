package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDahua answers DVRIP on a local port like an imou camera: the mark
// (drawn) follows changes of CommonOsdEnable, and a restart draws it again
// while the setting stays as it was.
type fakeDahua struct {
	t        *testing.T
	ln       net.Listener
	mu       sync.Mutex
	pass     string
	session  uint32
	setting  bool // CommonOsdEnable
	drawn    bool // the mark on screen
	single   bool // table is one object, not a list
	noOption bool
	noisy    bool // sends a notification and splits answers
	logins   int
	sets     []bool
}

func newFakeDahua(t *testing.T) *fakeDahua {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDahua{t: t, ln: ln, pass: "secret", session: 1000, setting: true, drawn: true}
	old := dvripAddr
	dvripAddr = func(string) string { return ln.Addr().String() }
	t.Cleanup(func() { dvripAddr = old; ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeDahua) restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.session, f.drawn = 1000, true
}

func (f *fakeDahua) cam() Camera {
	return Camera{ID: "c1", Name: "cam", Type: "rtsp", URL: "rtsp://admin:" + f.pass + "@camera.example:554/live", HideLogo: true}
}

func packet(kind byte, body []byte, session uint32) []byte {
	h := make([]byte, 32)
	h[0] = kind
	binary.LittleEndian.PutUint32(h[4:], uint32(len(body)))
	binary.LittleEndian.PutUint32(h[16:], session)
	return append(h, body...)
}

func (f *fakeDahua) serve(c net.Conn) {
	defer c.Close()
	h := make([]byte, 32)
	session := uint32(0)
	for {
		if _, err := io.ReadFull(c, h); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(h[4:]))
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		switch {
		case h[0] == 0xa0 && h[1] == 0x01:
			c.Write(packet(0xb0, []byte("Realm:Login to TEST\r\nRandom:12345\r\n\r\n"), 0))
		case h[0] == 0xa0 && h[1] == 0x05:
			f.mu.Lock()
			f.logins++
			want := "admin&&" + md5Upper("admin:12345:"+md5Upper("admin:Login to TEST:"+f.pass)) + md5Upper("admin:12345:"+dahuaGen1(f.pass))
			r := packet(0xb0, nil, 0)
			if string(body) == want {
				f.session++
				session = f.session
				r[8], r[9] = 0x00, 0x08
				binary.LittleEndian.PutUint32(r[16:], session)
			} else {
				r[8], r[9] = 0x01, 0x00
			}
			f.mu.Unlock()
			c.Write(r)
		case h[0] == 0xf6:
			var req struct {
				Method string `json:"method"`
				ID     uint32 `json:"id"`
				Params struct {
					Name  string          `json:"name"`
					Table json.RawMessage `json:"table"`
				} `json:"params"`
			}
			json.Unmarshal(body, &req)
			ans := f.answer(req.Method, req.Params.Name, req.Params.Table)
			ans["id"], ans["session"] = req.ID, session
			out, _ := json.Marshal(ans)
			if f.noisy {
				note, _ := json.Marshal(map[string]any{"method": "client.notifyEventStream", "params": map[string]any{}, "id": 0})
				c.Write(packet(0xf6, note, session))
				c.Write(packet(0xf6, out[:len(out)/2], session))
				time.Sleep(10 * time.Millisecond)
				c.Write(packet(0xf6, out[len(out)/2:], session))
			} else {
				c.Write(packet(0xf6, out, session))
			}
		}
	}
}

func (f *fakeDahua) answer(method, name string, table json.RawMessage) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := map[string]any{"FontSize": 24, "TimeTitle": map[string]any{"EncodeBlend": true, "Rect": []int{5319, 352, 7929, 769}}}
	if !f.noOption {
		ch["CommonOsdEnable"] = f.setting
	}
	var t any = []any{ch}
	if f.single {
		t = ch
	}
	switch {
	case method == "configManager.getConfig" && name == "VideoWidget":
		return map[string]any{"result": true, "params": map[string]any{"table": t}}
	case method == "configManager.setConfig" && name == "VideoWidget":
		var got map[string]any
		if f.single {
			json.Unmarshal(table, &got)
		} else {
			var list []map[string]any
			json.Unmarshal(table, &list)
			if len(list) == 1 {
				got = list[0]
			}
		}
		v, ok := got["CommonOsdEnable"].(bool)
		if !ok || got["FontSize"] != float64(24) || got["TimeTitle"] == nil {
			f.t.Errorf("setConfig sent %s", table)
			return map[string]any{"result": false}
		}
		f.sets = append(f.sets, v)
		if v != f.setting {
			f.drawn = v
		}
		f.setting = v
		return map[string]any{"result": true, "params": map[string]any{}}
	case method == "global.logout":
		return map[string]any{"result": true}
	}
	return map[string]any{"result": false, "error": map[string]any{"code": 268632064, "message": "InterfaceNotFound"}}
}

func (f *fakeDahua) state() (setting, drawn bool, sets []bool, logins int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setting, f.drawn, append([]bool(nil), f.sets...), f.logins
}

func TestDahuaGen1(t *testing.T) {
	// The well-known hash of Dahua's old default password.
	if got := dahuaGen1("admin"); got != "6QNMIQGe" {
		t.Fatalf("dahuaGen1(admin) = %q", got)
	}
}

func TestHideLogoTurnsOff(t *testing.T) {
	for _, single := range []bool{false, true} {
		f := newFakeDahua(t)
		f.single, f.noisy = single, single
		s, did, err := hideLogo(f.cam(), 0)
		setting, drawn, sets, _ := f.state()
		if err != nil || setting || drawn || len(sets) != 1 || did != "로고를 껐습니다" || s != 1001 {
			t.Fatalf("single=%v: s=%d did=%q err=%v setting=%v drawn=%v sets=%v", single, s, did, err, setting, drawn, sets)
		}
	}
}

func TestHideLogoAfterRestart(t *testing.T) {
	f := newFakeDahua(t)
	s, _, err := hideLogo(f.cam(), 0)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing happened to the camera: nothing to change.
	s, did, err := hideLogo(f.cam(), s)
	if _, _, sets, _ := f.state(); err != nil || did != "" || len(sets) != 1 {
		t.Fatalf("no restart: did=%q err=%v sets=%v", did, err, sets)
	}
	f.restart()
	if _, drawn, _, _ := f.state(); !drawn {
		t.Fatal("fake: restart should draw the mark")
	}
	_, did, err = hideLogo(f.cam(), s)
	setting, drawn, sets, _ := f.state()
	if err != nil || setting || drawn || did != "카메라가 다시 켜져 로고를 다시 껐습니다" || len(sets) != 3 || !sets[1] || sets[2] {
		t.Fatalf("after restart: did=%q err=%v setting=%v drawn=%v sets=%v", did, err, setting, drawn, sets)
	}
}

func TestHideLogoFirstCheckClearsMark(t *testing.T) {
	// The program does not know whether the camera restarted while it was
	// not running, so its first check switches the mark on and off.
	f := newFakeDahua(t)
	f.setting = false // drawn stays true: as after a restart
	_, did, err := hideLogo(f.cam(), 0)
	setting, drawn, sets, _ := f.state()
	if err != nil || setting || drawn || len(sets) != 2 || !strings.Contains(did, "프로그램 시작") {
		t.Fatalf("did=%q err=%v setting=%v drawn=%v sets=%v", did, err, setting, drawn, sets)
	}
}

func TestHideLogoRefusals(t *testing.T) {
	f := newFakeDahua(t)
	f.pass = "other"
	cam := f.cam()
	f.pass = "secret"
	if _, _, err := hideLogo(cam, 0); !errors.Is(err, errDVRIPLogin) {
		t.Fatalf("wrong password: %v", err)
	}
	f.noOption = true
	if _, _, err := hideLogo(f.cam(), 0); !errors.Is(err, errLogoNoOption) {
		t.Fatalf("no option: %v", err)
	}
	if _, _, sets, _ := f.state(); len(sets) != 0 {
		t.Fatalf("changed something: %v", sets)
	}
}

func TestLogoManager(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	state := "starting"
	type call struct {
		url  string
		last uint32
	}
	var calls []call
	var next error
	m := newLogoManager(func() map[string]CamStatus {
		mu.Lock()
		defer mu.Unlock()
		return map[string]CamStatus{"c1": {ID: "c1", State: state}}
	})
	m.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	m.fix = func(c Camera, last uint32) (uint32, string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call{c.URL, last})
		return 1000 + uint32(len(calls)), "", next
	}
	run := func(st string, advance time.Duration) int {
		mu.Lock()
		state = st
		now = now.Add(advance)
		mu.Unlock()
		m.step()
		for i := 0; i < 200; i++ { // let the check finish
			m.mu.Lock()
			busy := false
			for _, lc := range m.cams {
				busy = busy || lc.busy
			}
			m.mu.Unlock()
			if !busy {
				break
			}
			time.Sleep(time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		return len(calls)
	}
	cam := Camera{ID: "c1", Name: "cam", Type: "rtsp", URL: "rtsp://a:b@camera.example/1", HideLogo: true}
	m.Apply(Config{Cameras: []Camera{cam}})
	if n := run("starting", 0); n != 1 || calls[0].last != 0 {
		t.Fatalf("first check: %v", calls)
	}
	// The stream comes up: check again once it has settled.
	if n := run("recording", time.Second); n != 1 {
		t.Fatalf("checked too early: %v", calls)
	}
	if n := run("recording", logoSettle); n != 2 || calls[1].last != 1001 {
		t.Fatalf("after stream came up: %v", calls)
	}
	if n := run("recording", time.Hour); n != 2 {
		t.Fatalf("checked without reason: %v", calls)
	}
	// The camera drops out (e.g. restarts) and comes back.
	run("retrying", time.Second)
	run("recording", time.Second)
	if n := run("recording", logoSettle); n != 3 || calls[2].last != 1002 {
		t.Fatalf("after break: %v", calls)
	}
	// A failure is tried again later.
	mu.Lock()
	next = errUnreachable
	mu.Unlock()
	run("retrying", time.Second)
	run("recording", 0)
	if n := run("recording", logoSettle); n != 4 {
		t.Fatalf("check: %v", calls)
	}
	if n := run("recording", logoRetryMin); n != 5 {
		t.Fatalf("retry: %v", calls)
	}
	// A refused login stops it until the camera's settings change.
	mu.Lock()
	next = errDVRIPLogin
	mu.Unlock()
	n := run("recording", logoRetryMax)
	run("retrying", time.Second)
	if run("recording", time.Hour) != n || run("recording", time.Hour) != n {
		t.Fatalf("kept trying after a refused login: %v", calls)
	}
	mu.Lock()
	next = nil
	mu.Unlock()
	cam.URL = "rtsp://a:c@camera.example/1"
	m.Apply(Config{Cameras: []Camera{cam}})
	if got := run("recording", 0); got != n+1 || calls[n].url != cam.URL || calls[n].last != 0 {
		t.Fatalf("after new password: %v", calls)
	}
	// Turned off: no more checks.
	cam.HideLogo = false
	m.Apply(Config{Cameras: []Camera{cam}})
	run("retrying", time.Second)
	if run("recording", time.Hour) != n+1 {
		t.Fatalf("checked a camera without the setting: %v", calls)
	}
}
