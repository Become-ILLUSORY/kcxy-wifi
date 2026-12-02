package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var (
	logger = log.New(os.Stdout, "", log.LstdFlags)
)

func logInfo(format string, args ...any)  { logger.Printf("INFO  "+format, args...) }
func logWarn(format string, args ...any)  { logger.Printf("WARN  "+format, args...) }
func logError(format string, args ...any) { logger.Printf("ERROR "+format, args...) }

func second(n int) time.Duration { return time.Duration(n) * time.Second }

// isRiskControlMessage 判断门户是否因为风控/验证码而拒绝认证。
// 这类错误重试再快也没用，反而会延长封禁时间。
func isRiskControlMessage(msg string) bool {
	for _, keyword := range []string{"验证码", "频繁", "稍后再试", "响应超时"} {
		if strings.Contains(msg, keyword) {
			return true
		}
	}
	return false
}

// resolveConfigPath 依次尝试：显式参数、系统配置、当前目录、用户配置。
// 系统级安装（pacman）和直接下载二进制两种用法都能开箱即用。
func resolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	for _, candidate := range []string{
		"/etc/kcxy-wifi/config.ini",
		"config.ini",
		filepath.Join(userConfigDir(), "kcxy-wifi", "config.ini"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "config.ini"
}

func userConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return dir
	}
	return "."
}

// version 由构建时注入：-ldflags "-X main.version=1.0.0"
var version = "dev"

func main() {
	var (
		configPath = flag.String("c", "", "配置文件路径，默认 /etc/kcxy-wifi/config.ini 或当前目录 config.ini")
		once       = flag.Bool("once", false, "只执行一次认证")
		status     = flag.Bool("status", false, "只查询在线状态")
		offline    = flag.Bool("offline", false, "下线：注销并暂停自动认证")
		resume     = flag.Bool("resume", false, "恢复自动认证")
		showVer    = flag.Bool("version", false, "显示版本")
		timeout    = flag.Int("timeout", 8, "单次请求超时（秒）")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("kcxy-wifi %s\n", version)
		return
	}

	cfg, err := LoadConfig(resolveConfigPath(*configPath))
	if err != nil {
		logError("读取配置失败: %v", err)
		os.Exit(2)
	}

	portal := NewPortal(cfg.PortalHost, cfg.Iface, cfg.WlanACName, second(*timeout))

	switch {
	case *offline:
		os.Exit(doOffline(cfg, portal))
	case *resume:
		os.Exit(doResume(cfg))
	case *status:
		if isPaused(cfg) {
			fmt.Printf("离线（已暂停自动认证，%s 起）\n", pausedSince(cfg))
			return
		}
		info, err := portal.OnlineInfo()
		if err != nil {
			logError("查询失败: %v", err)
			os.Exit(1)
		}
		if info.UserIndex != nil && *info.UserIndex != "" {
			fmt.Println("在线")
		} else {
			fmt.Println("离线")
		}
		return
	}

	if len(cfg.Accounts) == 0 {
		logError("没有可用账号：在 config.ini 指定 accounts_file，或设置 KCXY_USERNAME / KCXY_PASSWORD")
		os.Exit(2)
	}

	os.Exit(run(cfg, portal, *once))
}

// doOffline 注销并把进程置为暂停，常驻进程看到标记后不再自动重连。
func doOffline(cfg Config, portal *Portal) int {
	result, err := portal.Logout()
	if err != nil {
		logError("注销请求失败: %v", err)
	} else if result.Result != "success" {
		logWarn("注销返回: %s", result.Message)
	}

	if err := setPaused(cfg, "用户手动下线"); err != nil {
		logError("写入下线状态失败: %v", err)
		return 1
	}
	fmt.Println("已下线，自动认证已暂停。恢复请执行：kcxy-wifi -resume")
	return 0
}

func doResume(cfg Config) int {
	if !isPaused(cfg) {
		fmt.Println("当前未处于暂停状态")
		return 0
	}
	if err := clearPaused(cfg); err != nil {
		logError("清除下线状态失败: %v", err)
		return 1
	}
	fmt.Println("已恢复自动认证")
	return 0
}

func run(cfg Config, portal *Portal, once bool) int {
	failures := 0
	// 记住上次成功的账号，下次优先尝试，避免每次都从失败账号开始
	start := 0
	// 常态在线时不重复打日志，只在状态切换时记录
	healthy := false
	linkReady := false
	pausedNotified := false

	for {
		if isPaused(cfg) {
			if !pausedNotified {
				logInfo("处于下线状态，跳过自动认证（执行 -resume 恢复）")
				pausedNotified = true
			}
			healthy = false
			linkReady = false
			if once {
				return 0
			}
			time.Sleep(second(cfg.CheckInterval))
			continue
		}
		pausedNotified = false

		if !waitForLink(cfg, portal) {
			healthy = false
			linkReady = false
			logWarn("校园网未就绪，%d 秒后重试", cfg.RetryInterval)
			reconnectWifi(cfg)
			if once {
				return 1
			}
			time.Sleep(second(cfg.RetryInterval))
			continue
		}
		if !linkReady {
			if ip, err := InterfaceIPv4(cfg.Iface); err == nil {
				logInfo("网卡 %s 已就绪，IP %s", cfg.Iface, ip)
			}
			linkReady = true
		}

		// 同时看门户侧和实际外网连通性：
		// - 门户离线、外网也不通：正常掉线，重新认证
		// - 门户在线但外网不通：会话已失效或被限速，重新认证
		// - 门户离线但外网能通：USB 共享等场景，不该额外认证触发风控
		online := portal.IsOnline()
		internet := HasInternet(cfg.Iface, cfg.PortalHost, cfg.TestURL, second(5))
		if online && internet {
			if !healthy {
				logInfo("在线状态正常")
			}
			healthy = true
			failures = 0
			if once {
				return 0
			}
			time.Sleep(second(cfg.CheckInterval))
			continue
		}
		if !online && internet {
			if !healthy {
				logInfo("网络已连通，无需认证")
			}
			healthy = true
			failures = 0
			if once {
				return 0
			}
			time.Sleep(second(cfg.CheckInterval))
			continue
		}
		healthy = false
		if online {
			logWarn("门户显示在线但外网探测不通，重新认证")
		} else {
			logInfo("检测到未认证或已掉线，开始登录")
		}

		ok := false
		needValidCode := false
		for i := 0; i < len(cfg.Accounts); i++ {
			idx := (start + i) % len(cfg.Accounts)
			account := cfg.Accounts[idx]
			logInfo("尝试账号 %s（%d/%d）", account.Label(), i+1, len(cfg.Accounts))

			result, err := portal.Login(account.Username, account.Password)
			if err != nil {
				logError("账号 %s 登录请求异常: %v", account.Label(), err)
				continue
			}
			if result.Result == "success" || portal.IsOnline() {
				logInfo("账号 %s 认证成功", account.Label())
				start = idx
				ok = true
				break
			}
			if isRiskControlMessage(result.Message) {
				needValidCode = true
			}
			logWarn("账号 %s 认证失败: %s", account.Label(), result.Message)
		}

		if ok {
			failures = 0
			if once {
				return 0
			}
			time.Sleep(second(cfg.CheckInterval))
			continue
		}

		if needValidCode {
			// 验证码无法自动通过，高频重试只会延长风控，改成长退避等待解除
			logError("门户要求验证码，脚本无法自动完成；%d 秒后再试。请用浏览器登录一次或等待风控解除", cfg.ValidCodeSecond)
			if once {
				return 1
			}
			time.Sleep(second(cfg.ValidCodeSecond))
			failures = 0
			continue
		}

		failures++
		logWarn("所有 %d 个账号均认证失败（第 %d 次）", len(cfg.Accounts), failures)
		if once {
			return 1
		}
		if failures >= cfg.MaxRetries {
			logWarn("连续失败 %d 次，退避 %d 秒", failures, cfg.BackoffSecond)
			time.Sleep(second(cfg.BackoffSecond))
			failures = 0
		} else {
			time.Sleep(second(cfg.RetryInterval) + time.Duration(rand.Intn(2000))*time.Millisecond)
		}
	}
}

func waitForLink(cfg Config, portal *Portal) bool {
	deadline := time.Now().Add(second(30))
	for time.Now().Before(deadline) {
		if _, err := InterfaceIPv4(cfg.Iface); err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if PortalReachable(cfg.PortalHost, 3) {
			return true
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

func reconnectWifi(cfg Config) {
	if cfg.SSID == "" {
		return
	}
	logWarn("尝试重连无线 %s", cfg.SSID)
	// 设备处于「已连接但没网」的半死状态时，device connect 会直接报
	// already connected；按连接名重新激活才会真正重连。
	out, err := exec.Command("nmcli", "connection", "up", "id", cfg.SSID, "ifname", cfg.Iface).CombinedOutput()
	if err == nil {
		logInfo("无线 %s 已重新连接", cfg.SSID)
		return
	}
	logWarn("nmcli connection up 失败: %s", strings.TrimSpace(string(out)))

	exec.Command("nmcli", "device", "disconnect", cfg.Iface).Run()
	out, err = exec.Command("nmcli", "device", "connect", cfg.Iface).CombinedOutput()
	if err != nil {
		logWarn("nmcli 重连失败: %s", strings.TrimSpace(string(out)))
		return
	}
	logInfo("无线 %s 已重新连接", cfg.SSID)
}
