package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

//go:embed web
var webFS embed.FS

var liveFileRe = regexp.MustCompile(`^(index\.m3u8|init\.mp4|seg\d+\.(ts|m4s))$`)

const cookieName = "ms_token"

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	// Requiring a JSON content type blocks cross-site form posts (CSRF).
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "요청 형식이 올바르지 않습니다")
		return false
	}
	return true
}

func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value
	}
	return ""
}

func (a *App) authed(r *http.Request) bool {
	tok := requestToken(r)
	if tok == "" {
		return false
	}
	h := hashToken(tok)
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, t := range a.cfg.Tokens {
		if t.Hash == h && time.Since(t.Created) < tokenTTL {
			return true
		}
	}
	return false
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.authed(r) {
			writeErr(w, http.StatusUnauthorized, "로그인이 필요합니다")
			return
		}
		next(w, r)
	}
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// routes defines the HTTP API. /api/v1 is the stable contract the mobile
// viewer builds on: login -> status/cameras -> live HLS -> recordings list ->
// range-enabled MP4 playback/download.
func (a *App) routes() http.Handler {
	mux := http.NewServeMux()

	sub, _ := fs.Sub(webFS, "web")
	files, err := loadStatic(sub)
	if err != nil {
		panic(err) // built into the program: cannot fail
	}
	mux.HandleFunc("GET /", serveStatic(files))

	mux.HandleFunc("POST /api/v1/login", a.handleLogin)
	mux.HandleFunc("POST /api/v1/logout", a.auth(a.handleLogout))
	mux.HandleFunc("POST /api/v1/password", a.auth(a.handlePassword))
	mux.HandleFunc("GET /api/v1/status", a.auth(a.handleStatus))
	mux.HandleFunc("GET /api/v1/config", a.auth(a.handleGetConfig))
	mux.HandleFunc("PUT /api/v1/config", a.auth(a.handlePutConfig))
	mux.HandleFunc("GET /api/v1/devices", a.auth(func(w http.ResponseWriter, r *http.Request) {
		if a.ffmpeg == "" {
			writeErr(w, http.StatusServiceUnavailable, "ffmpeg를 찾을 수 없습니다")
			return
		}
		writeJSON(w, 200, listDevices(a.ffmpeg))
	}))
	mux.HandleFunc("GET /api/v1/discover", a.auth(a.handleDiscover))
	mux.HandleFunc("POST /api/v1/discover/onvif", a.auth(a.handleONVIFStream))
	mux.HandleFunc("GET /api/v1/recordings", a.auth(a.handleRecordings))
	mux.HandleFunc("GET /api/v1/timeline", a.auth(a.handleTimeline))
	mux.HandleFunc("GET /api/v1/events", a.auth(a.handleEvents))
	mux.HandleFunc("POST /api/v1/cameras/{id}/ptz", a.auth(a.handlePTZ))
	mux.HandleFunc("GET /api/v1/tunnel", a.auth(a.handleGetTunnel))
	mux.HandleFunc("PUT /api/v1/tunnel", a.auth(a.handlePutTunnel))
	mux.HandleFunc("GET /api/v1/tunnel/qr.png", a.auth(a.handleTunnelQR))
	mux.HandleFunc("GET /rec/{cam}/{file}", a.auth(a.handleRecFile))
	mux.HandleFunc("GET /live/{cam}/{file}", a.auth(a.handleLiveFile))
	mux.HandleFunc("GET /live/{cam}/sub/{file}", a.auth(a.handleLiveSubFile))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if a.limiter.blocked() {
		writeErr(w, http.StatusTooManyRequests, "로그인 시도가 너무 많습니다. 잠시 뒤 다시 시도하세요")
		return
	}
	if !checkPassword(a.Config().PasswordHash, req.Password) {
		a.limiter.fail()
		time.Sleep(time.Second)
		writeErr(w, http.StatusUnauthorized, "비밀번호가 틀렸습니다")
		return
	}
	tok := randomHex(32)
	err := a.Update(func(c *Config) error {
		live := c.Tokens[:0]
		for _, t := range c.Tokens {
			if time.Since(t.Created) < tokenTTL {
				live = append(live, t)
			}
		}
		if len(live) >= maxTokens {
			live = live[len(live)-maxTokens+1:]
		}
		c.Tokens = append(live, Token{Hash: hashToken(tok), Created: time.Now()})
		return nil
	})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r), MaxAge: int(tokenTTL / time.Second)})
	// The token is also returned for native apps, which send it as "Authorization: Bearer".
	writeJSON(w, 200, map[string]any{"token": tok, "expiresInSec": int(tokenTTL / time.Second)})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	h := hashToken(requestToken(r))
	a.Update(func(c *Config) error {
		kept := c.Tokens[:0]
		for _, t := range c.Tokens {
			if t.Hash != h {
				kept = append(kept, t)
			}
		}
		c.Tokens = kept
		return nil
	})
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) handlePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if len(req.New) < 4 {
		writeErr(w, 400, "새 비밀번호는 4자 이상이어야 합니다")
		return
	}
	errShort := fmt.Errorf("외부 접속이 켜져 있어 비밀번호는 %d자 이상이어야 합니다", minRemotePassword)
	if len(req.New) < minRemotePassword && a.Config().Tunnel {
		writeErr(w, 400, errShort.Error())
		return
	}
	verified := a.Config().PasswordHash
	if a.limiter.blocked() || !checkPassword(verified, req.Current) {
		a.limiter.fail()
		writeErr(w, http.StatusForbidden, "현재 비밀번호가 틀렸습니다")
		return
	}
	keep := hashToken(requestToken(r))
	newHash := hashPassword(req.New)
	var verr error
	err := a.Update(func(c *Config) error {
		// Checked again here: another request may have changed the
		// password or turned on remote access since the checks above.
		if c.PasswordHash != verified {
			verr = errPasswordChanged
		} else if len(req.New) < minRemotePassword && c.Tunnel {
			verr = errShort
		}
		if verr != nil {
			return verr
		}
		c.PasswordHash = newHash
		// sign out every other device
		kept := c.Tokens[:0]
		for _, t := range c.Tokens {
			if t.Hash == keep {
				kept = append(kept, t)
			}
		}
		c.Tokens = kept
		return nil
	})
	if verr != nil {
		writeErr(w, http.StatusConflict, verr.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.removeInitialPassword()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.Config()
	states := a.mgr.Status()
	type camOut struct {
		ID      string     `json:"id"`
		Name    string     `json:"name"`
		Type    string     `json:"type"`
		Enabled bool       `json:"enabled"`
		Audio   bool       `json:"audio"`
		State   string     `json:"state"`
		Error   string     `json:"error,omitempty"`
		Since   *time.Time `json:"since,omitempty"`
		LiveURL string     `json:"liveUrl"`
		// The low-resolution live view, while it works (see MotionManager.LiveSub).
		LiveSubURL string `json:"liveSubUrl,omitempty"`
		Source     string `json:"source"` // where the video comes from, without credentials
		// How the camera can be moved, for cameras that can (see PTZManager).
		PTZ *ptzInfo `json:"ptz,omitempty"`
	}
	cams := []camOut{}
	for _, c := range cfg.Cameras {
		o := camOut{ID: c.ID, Name: c.Name, Type: c.Type, Enabled: c.Enabled, Audio: c.Audio,
			State: "disabled", LiveURL: "/live/" + c.ID + "/index.m3u8"}
		if o.Source = c.VideoDevice; c.Type != "usb" {
			if u, err := url.Parse(c.URL); err == nil {
				o.Source = u.Host
			}
		}
		if a.ptz != nil {
			if p, ok := a.ptz.Info(c.ID); ok {
				o.PTZ = &p
			}
		}
		if a.motion != nil && a.motion.LiveSub(c.ID) {
			o.LiveSubURL = "/live/" + c.ID + "/sub/index.m3u8"
		}
		if st, ok := states[c.ID]; ok {
			since := st.Since
			o.State, o.Error, o.Since = st.State, st.Error, &since
		} else if c.Enabled && a.ffmpeg == "" {
			o.State, o.Error = "retrying", "ffmpeg를 찾을 수 없습니다"
		}
		cams = append(cams, o)
	}
	out := map[string]any{
		"version":    version,
		"serverTime": time.Now(),
		"ffmpeg":     a.ffmpeg != "",
		"cameras":    cams,
		"storage":    a.store.Status(),
	}
	// ?motion=<cursor> also returns the motion events that started or ended
	// since the previous poll (an empty cursor just starts the feed).
	if q := r.URL.Query(); q.Has("motion") {
		next, evs, reset := a.events.Since(q.Get("motion"))
		list := []eventOut{}
		for _, ev := range evs {
			list = append(list, newEventOut(ev, true))
		}
		out["motion"] = map[string]any{"cursor": next, "events": list, "reset": reset}
	}
	writeJSON(w, 200, out)
}

type settings struct {
	StorageDir   string   `json:"storageDir"`
	LimitBy      string   `json:"limitBy"`
	MaxDays      float64  `json:"maxDays"`
	MaxStorageGB float64  `json:"maxStorageGB"`
	Cameras      []Camera `json:"cameras"`
}

func (a *App) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	c := a.Config()
	writeJSON(w, 200, settings{c.StorageDir, c.LimitBy, c.MaxDays, c.MaxStorageGB, c.Cameras})
}

func (a *App) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var s settings
	if !readJSON(w, r, &s) {
		return
	}
	var verr error
	err := a.Update(func(c *Config) error {
		c.StorageDir, c.MaxStorageGB = s.StorageDir, s.MaxStorageGB
		c.LimitBy, c.MaxDays = s.LimitBy, s.MaxDays
		c.Cameras = s.Cameras
		if c.Cameras == nil {
			c.Cameras = []Camera{}
		}
		if verr = validateSettings(c); verr == nil {
			a.capLimits(c)
		}
		return verr
	})
	if verr != nil {
		writeErr(w, 400, verr.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.handleGetConfig(w, r)
}

// capLimits keeps the retention limit within what the disk can hold: the
// space recordings use now plus the free space, minus the reserve.
func (a *App) capLimits(c *Config) {
	free, total, err := diskFree(c.StorageDir)
	if err != nil || total == 0 {
		return
	}
	st := a.store.Status()
	room := float64(st.UsedBytes) + float64(free) - float64(reserveBytes(total))
	if room < 0 {
		room = 0
	}
	if c.LimitBy == "size" {
		if gb := math.Floor(room/(1<<30)*10) / 10; c.MaxStorageGB > gb {
			c.MaxStorageGB = gb
		}
	} else if st.BytesPerDay > 0 {
		if days := math.Floor(room/float64(st.BytesPerDay)*10) / 10; c.MaxDays > days {
			c.MaxDays = days
		}
	}
}

func (a *App) handleRecordings(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cam := q.Get("camera")
	if !camIDRe.MatchString(cam) {
		writeErr(w, 400, "camera 값이 필요합니다")
		return
	}
	parse := func(key string) (time.Time, error) {
		v := q.Get(key)
		if v == "" {
			return time.Time{}, nil
		}
		return time.Parse(time.RFC3339, v)
	}
	from, err1 := parse("from")
	to, err2 := parse("to")
	if err := errors.Join(err1, err2); err != nil {
		writeErr(w, 400, "from/to 는 RFC3339 시각이어야 합니다")
		return
	}
	writeJSON(w, 200, map[string]any{"camera": cam, "recordings": recordingsIn(a.Config().StorageDir, cam, from, to)})
}

// recordingsIn lists a camera's recordings overlapping [from, to); a zero
// time leaves that side open.
func recordingsIn(storageDir, cam string, from, to time.Time) []Recording {
	out := []Recording{}
	for _, rec := range listRecordings(storageDir, cam) {
		if (!from.IsZero() && rec.End.Before(from)) || (!to.IsZero() && !rec.Start.Before(to)) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// maxTimelineCameras bounds one timeline request.
const maxTimelineCameras = 64

// handleTimeline returns what the viewer's timeline draws, recordings and
// motion events, for several cameras in one request:
// ?camera=a&camera=b&from=RFC3339&to=RFC3339 (at most 31 days).
func (a *App) handleTimeline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cams := q["camera"]
	if len(cams) == 0 || len(cams) > maxTimelineCameras {
		writeErr(w, 400, "camera 값이 필요합니다")
		return
	}
	for _, c := range cams {
		if !camIDRe.MatchString(c) {
			writeErr(w, 400, "잘못된 camera 값입니다")
			return
		}
	}
	from, err1 := time.Parse(time.RFC3339, q.Get("from"))
	to, err2 := time.Parse(time.RFC3339, q.Get("to"))
	if errors.Join(err1, err2) != nil || !from.Before(to) || to.Sub(from) > maxEventRange {
		writeErr(w, 400, "from/to 는 31일 이내의 RFC3339 시각이어야 합니다")
		return
	}
	type camTimeline struct {
		Recordings []Recording `json:"recordings"`
		Events     []eventOut  `json:"events"`
	}
	dir := a.Config().StorageDir
	out := map[string]camTimeline{}
	for _, c := range cams {
		t := camTimeline{Recordings: recordingsIn(dir, c, from, to), Events: []eventOut{}}
		for _, ev := range a.events.List(dir, c, from.Local(), to.Local()) {
			t.Events = append(t.Events, newEventOut(ev, false))
		}
		out[c] = t
	}
	writeJSON(w, 200, map[string]any{"cameras": out})
}

// eventOut is a motion event as the API shows it.
type eventOut struct {
	Camera string     `json:"camera,omitempty"`
	Start  time.Time  `json:"start"`
	End    *time.Time `json:"end,omitempty"` // missing while the motion goes on
	Peak   float64    `json:"peak"`
	Cells  Grid       `json:"cells"`
}

func newEventOut(ev MotionEvent, withCam bool) eventOut {
	e := eventOut{Start: ev.Start, Peak: ev.Peak, Cells: ev.Cells}
	if withCam {
		e.Camera = ev.Cam
	}
	if !ev.End.IsZero() {
		e.End = &ev.End
	}
	return e
}

func (a *App) handleRecFile(w http.ResponseWriter, r *http.Request) {
	cam, file := r.PathValue("cam"), r.PathValue("file")
	list := strings.HasSuffix(file, ".m3u8")
	if list {
		file = strings.TrimSuffix(file, ".m3u8") + ".mp4"
	}
	if !camIDRe.MatchString(cam) || !recFileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	if list { // the same recording as a seekable playlist of byte ranges
		idx, err := a.vod.get(filepath.Join(a.Config().StorageDir, recSubdir, cam, file))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "private, no-store")
		io.WriteString(w, idx.m3u8(file))
		return
	}
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+cam+"_"+file+`"`)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	// ServeFile supports Range requests: seeking and resumable downloads.
	http.ServeFile(w, r, filepath.Join(a.Config().StorageDir, recSubdir, cam, file))
}

// handleEvents lists a camera's motion events between from and to.
func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cam := q.Get("camera")
	if !camIDRe.MatchString(cam) {
		writeErr(w, 400, "camera 값이 필요합니다")
		return
	}
	from, err1 := time.Parse(time.RFC3339, q.Get("from"))
	to, err2 := time.Parse(time.RFC3339, q.Get("to"))
	if errors.Join(err1, err2) != nil || !from.Before(to) || to.Sub(from) > maxEventRange {
		writeErr(w, 400, "from/to 는 31일 이내의 RFC3339 시각이어야 합니다")
		return
	}
	out := []eventOut{}
	for _, ev := range a.events.List(a.Config().StorageDir, cam, from.Local(), to.Local()) {
		out = append(out, newEventOut(ev, false))
	}
	writeJSON(w, 200, map[string]any{"camera": cam, "events": out})
}

func (a *App) handleLiveFile(w http.ResponseWriter, r *http.Request) {
	a.serveLive(w, r, liveSubdir)
}

func (a *App) handleLiveSubFile(w http.ResponseWriter, r *http.Request) {
	a.serveLive(w, r, liveSubSubdir)
}

func (a *App) serveLive(w http.ResponseWriter, r *http.Request, subdir string) {
	cam, file := r.PathValue("cam"), r.PathValue("file")
	if !camIDRe.MatchString(cam) || !liveFileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasSuffix(file, ".m3u8") {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	}
	http.ServeFile(w, r, filepath.Join(a.Config().StorageDir, subdir, cam, file))
}

// minRemotePassword is the shortest password allowed while the viewer is
// reachable from the internet.
const minRemotePassword = 8

func (a *App) tunnelStatus() TunnelStatus {
	if a.tunnel == nil {
		return TunnelStatus{State: "off"}
	}
	return a.tunnel.Status()
}

func (a *App) handleGetTunnel(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.tunnelStatus())
}

func (a *App) handlePutTunnel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled  bool   `json:"enabled"`
		Password string `json:"password"`
		// Fixed address (named tunnel). Sent only to change it; an empty
		// token removes it. The token is never sent back.
		Host  *string `json:"host"`
		Token *string `json:"token"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	var token, host, verified string
	if req.Token != nil {
		token = strings.TrimSpace(*req.Token)
		if req.Host != nil {
			host = strings.ToLower(strings.TrimSpace(*req.Host))
		}
		if token == "" {
			host = ""
		} else if !hostRe.MatchString(host) {
			writeErr(w, 400, "고정 주소는 cctv.example.com 같은 도메인 이름이어야 합니다")
			return
		} else if !tokenRe.MatchString(token) {
			writeErr(w, 400, "터널 토큰 형식이 올바르지 않습니다")
			return
		}
	}
	if req.Enabled || req.Token != nil {
		if !a.tunnelStatus().Available {
			writeErr(w, http.StatusServiceUnavailable, "cloudflared를 찾을 수 없어 외부 접속을 켤 수 없습니다")
			return
		}
		// Opening to the internet is confirmed with the password, and a short
		// one must be changed first.
		verified = a.Config().PasswordHash
		if a.limiter.blocked() || !checkPassword(verified, req.Password) {
			a.limiter.fail()
			writeErr(w, http.StatusForbidden, "비밀번호가 틀렸습니다")
			return
		}
		if req.Enabled && len(req.Password) < minRemotePassword {
			writeErr(w, 400, fmt.Sprintf("외부 접속을 켜려면 먼저 비밀번호를 %d자 이상으로 바꾸세요", minRemotePassword))
			return
		}
	}
	// Update also applies the tunnel, in the same order as the saved settings.
	var verr error
	err := a.Update(func(c *Config) error {
		// The password checked above must still be the one in use, or a
		// short one set meanwhile could stay while the tunnel is open.
		if verified != "" && c.PasswordHash != verified {
			verr = errPasswordChanged
			return verr
		}
		c.Tunnel = req.Enabled
		if req.Token != nil { // otherwise keep the address set up before
			c.TunnelToken, c.TunnelHost = token, host
		}
		return nil
	})
	if verr != nil {
		writeErr(w, http.StatusConflict, verr.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, a.tunnelStatus())
}

var errPasswordChanged = errors.New("그 사이에 비밀번호가 바뀌었습니다. 새 비밀번호로 다시 시도하세요")

var (
	hostRe  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	tokenRe = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{40,1000}$`)
)

func (a *App) handleTunnelQR(w http.ResponseWriter, r *http.Request) {
	st := a.tunnelStatus()
	if st.URL == "" {
		writeErr(w, 404, "외부 접속 주소가 아직 없습니다")
		return
	}
	png, err := qrcode.Encode(st.URL, qrcode.Medium, 256)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}
