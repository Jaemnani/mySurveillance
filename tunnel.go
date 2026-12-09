package main

import (
	"bufio"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Tunnel publishes the local web server on the internet through Cloudflare
// (cloudflared), so a phone can reach it without router setup. cloudflared
// only makes outgoing connections.
//
// Without a token it opens a free quick tunnel whose random address changes
// every time it restarts. With a tunnel token and host name (a named tunnel
// on the user's own domain) the address stays the same.
type Tunnel struct {
	bin    string // path of cloudflared; "" when it is not installed
	origin string // local address to publish, e.g. http://127.0.0.1:8787

	mu     sync.Mutex
	cancel context.CancelFunc
	token  string // named tunnel token; "" for a quick tunnel
	host   string // public host name of the named tunnel
	state  string // "off", "starting", "on", "retrying"
	url    string
	err    string
}

type TunnelStatus struct {
	Available bool   `json:"available"` // cloudflared was found
	Enabled   bool   `json:"enabled"`
	Fixed     bool   `json:"fixed"` // a named tunnel with a fixed address is configured
	Host      string `json:"host,omitempty"`
	State     string `json:"state"`
	URL       string `json:"url,omitempty"`
	Error     string `json:"error,omitempty"`
}

var (
	tunnelURLRe = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
	// cloudflared logs this once an edge connection of a named tunnel is up.
	tunnelUpRe = regexp.MustCompile(`Registered tunnel connection`)
)

// findCloudflared looks next to the executable, in the data folder, then PATH.
func findCloudflared(dataDir string) string {
	name := "cloudflared"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dirs := []string{filepath.Join(dataDir, "bin")}
	if exe, err := os.Executable(); err == nil {
		dirs = append([]string{filepath.Dir(exe)}, dirs...)
	}
	for _, d := range dirs {
		if fi, err := os.Stat(filepath.Join(d, name)); err == nil && !fi.IsDir() {
			return filepath.Join(d, name)
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func (t *Tunnel) Status() TunnelStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := TunnelStatus{Available: t.bin != "", Enabled: t.cancel != nil, Fixed: t.token != "", Host: t.host,
		State: t.state, URL: t.url, Error: t.err}
	if st.State == "" {
		st.State = "off"
	}
	return st
}

// Apply sets the named tunnel (empty token: quick tunnel) and turns the
// tunnel on or off. A running tunnel restarts when its settings change. It
// returns at once; Status reports progress.
func (t *Tunnel) Apply(on bool, token, host string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := token != t.token || host != t.host
	t.token, t.host = token, host
	if t.cancel != nil && (!on || changed) {
		t.cancel()
		t.cancel, t.state, t.url, t.err = nil, "off", "", ""
	}
	if !on || t.cancel != nil {
		return
	}
	if t.bin == "" {
		t.state, t.err = "off", "cloudflared를 찾을 수 없습니다"
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel, t.state, t.err = cancel, "starting", ""
	go t.loop(ctx, token, host)
}

// Set turns the tunnel on or off with its current settings.
func (t *Tunnel) Set(on bool) {
	t.mu.Lock()
	token, host := t.token, t.host
	t.mu.Unlock()
	t.Apply(on, token, host)
}

func (t *Tunnel) set(ctx context.Context, state, url, err string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ctx.Err() == nil { // not switched off meanwhile
		t.state, t.url, t.err = state, url, err
	}
}

func (t *Tunnel) loop(ctx context.Context, token, host string) {
	wait := 5 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := t.runOnce(ctx, token, host)
		if ctx.Err() != nil {
			return
		}
		msg := "연결이 끊겼습니다. 다시 연결합니다"
		if err != nil {
			msg = err.Error()
		}
		log.Printf("외부 접속 터널 종료: %s", msg)
		t.set(ctx, "retrying", "", msg)
		if time.Since(started) > 10*time.Minute {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if wait *= 2; wait > 5*time.Minute { // Cloudflare limits how often quick tunnels may be created
			wait = 5 * time.Minute
		}
	}
}

func (t *Tunnel) runOnce(ctx context.Context, token, host string) error {
	args := []string{"tunnel", "--no-autoupdate", "--url", t.origin}
	if strings.HasPrefix(t.origin, "https") {
		args = append(args, "--no-tls-verify") // the local certificate is for another name
	}
	if token != "" {
		args = append(args, "run")
	}
	cmd := exec.CommandContext(ctx, t.bin, args...)
	if token != "" {
		// Passed in the environment, not the command line, so other users
		// cannot read it from the process list.
		cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+token)
	}
	setProcAttrs(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(stderr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	announced := false
	for sc.Scan() {
		line := sc.Text()
		if token == "" {
			if u := tunnelURLRe.FindString(line); u != "" {
				log.Printf("외부 접속 주소: %s", u)
				t.set(ctx, "on", u, "")
			}
		} else if !announced && tunnelUpRe.MatchString(line) {
			announced = true
			log.Printf("외부 접속 주소: https://%s", host)
			t.set(ctx, "on", "https://"+host, "")
		}
	}
	return cmd.Wait()
}
