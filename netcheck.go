package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

// PortalReachable 用 TCP 连接判断门户是否可达。
func PortalReachable(host string, timeoutSecond int) bool {
	conn, err := net.DialTimeout("tcp", host+":80", time.Duration(timeoutSecond)*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// connectivityTargets 是标准 captive portal 探测地址。
// 正常联网时返回 204 且无响应体；被门户劫持时会返回 200 HTML 或 302。
var connectivityTargets = []string{
	"http://connect.rom.miui.com/generate_204",
	"http://www.gstatic.com/generate_204",
}

// probeBodyLimit 是检查 test_url 响应内容时最多读取的字节数。
const probeBodyLimit = 4096

// bindToDevice 让连接从指定网卡发出，避免被 USB 共享等其他默认路由抢走。
func bindToDevice(iface string) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var bindErr error
		err := c.Control(func(fd uintptr) {
			bindErr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
		})
		if err != nil {
			return err
		}
		return bindErr
	}
}

func boundTransport(iface string, timeout time.Duration) *http.Transport {
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: bindToDevice(iface),
	}
	return &http.Transport{DialContext: dialer.DialContext}
}

// newBoundClient 不跟随重定向，便于识别门户劫持。
func newBoundClient(iface string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: boundTransport(iface, timeout),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// newBoundFollowClient 跟随重定向，用于用户配置的普通网址。
func newBoundFollowClient(iface string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: boundTransport(iface, timeout),
	}
}

// HasInternet 判断指定网卡是否真的能上外网。
//
// 先做严格的 captive portal 探测：只有 204、无重定向、无响应体才算连通。
// 未认证时门户常见返回 200 的 HTML 提示页或 302，这里都不会被误认为在线。
// 这些目标不可达时，再用配置的 test_url 兜底，但会检查响应是否被劫持到门户。
func HasInternet(iface, portalHost, testURL string, timeout time.Duration) bool {
	client := newBoundClient(iface, timeout)
	for _, target := range connectivityTargets {
		if isCleanCaptiveProbe(client, target) {
			return true
		}
	}
	if testURL == "" {
		return false
	}
	return isCleanTestPage(newBoundFollowClient(iface, timeout), testURL, portalHost)
}

func isCleanCaptiveProbe(client *http.Client, target string) bool {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return false
	}
	return resp.Header.Get("Location") == ""
}

// isCleanTestPage 请求 test_url 并跟随重定向。最终落到门户、状态码不是 2xx
// 或页面内容带门户特征，都视为仍在认证页。
func isCleanTestPage(client *http.Client, testURL, portalHost string) bool {
	req, err := http.NewRequest(http.MethodGet, testURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	if portalHost != "" && resp.Request != nil && resp.Request.URL != nil &&
		containsHost(resp.Request.URL.Host, portalHost) {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if err != nil {
		return false
	}
	return !looksLikePortalPage(string(body), portalHost)
}

// looksLikePortalPage 识别锐捷 eportal 的认证页特征。
func looksLikePortalPage(body, portalHost string) bool {
	if portalHost != "" && strings.Contains(body, portalHost) {
		return true
	}
	for _, marker := range []string{"eportal", "InterFace.do", "wlanuserip"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

func containsHost(location, host string) bool {
	if location == "" || host == "" {
		return false
	}
	return strings.Contains(location, host)
}
