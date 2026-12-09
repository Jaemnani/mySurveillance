//go:build !windows

package main

import (
	"context"
	"errors"
	"net"
	"os/exec"
)

func setProcAttrs(cmd *exec.Cmd)   {}
func lowPriority(cmd *exec.Cmd)    {}
func bindChildren()                {}
func hideConsole()                 {}
func multicastLoop(c *net.UDPConn) {}

var errNoAutostart = errors.New("이 운영체제의 자동 시작 설치는 아직 지원하지 않습니다 (systemd/launchd 예정)")

func runAsService(run func(ctx context.Context)) (bool, error) { return false, nil }
func installAutostart(userMode bool, dataDir string) error     { return errNoAutostart }
func uninstallAutostart() error                                { return errNoAutostart }
func openBrowser(url string) error {
	return errors.New("브라우저에서 직접 주소를 여세요: " + url)
}
