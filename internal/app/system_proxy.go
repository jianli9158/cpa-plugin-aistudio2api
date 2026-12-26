package app

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// systemProxyTarget 是判断系统代理是否作用于上游时使用的地址
var systemProxyTarget = &url.URL{Scheme: "https", Host: "aistudio.google.com"}

// systemProxy 优先从环境变量、其次从操作系统设置读取作用于上游的代理 URL，未设置时返回空
func systemProxy() string {
	if proxy, err := http.ProxyFromEnvironment(&http.Request{URL: systemProxyTarget}); err == nil && proxy != nil {
		return proxy.String()
	}
	return osProxy()
}

func withDefaultProxyScheme(address, defaultScheme string) string {
	address = strings.TrimSpace(address)
	if address == "" {
		return ""
	}
	if strings.Contains(address, "://") {
		return address
	}
	return defaultScheme + "://" + address
}

// windowsProxyURL 把 Windows ProxyServer 的 host:port 或按协议分列的写法转换为代理 URL，依次取 https、http 与 socks
func windowsProxyURL(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	// 仅当分列键名不含 "://" 时才按 scheme=host:port 拆分，避免把完整 URL 中的查询参数 "=" 误拆。
	if !strings.Contains(server, "=") || strings.Contains(strings.SplitN(server, "=", 2)[0], "://") {
		return withDefaultProxyScheme(strings.TrimSuffix(server, ";"), "http")
	}
	entries := make(map[string]string)
	for _, item := range strings.Split(server, ";") {
		if name, address, ok := strings.Cut(strings.TrimSpace(item), "="); ok {
			entries[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(address)
		}
	}
	for _, name := range []string{"https", "http"} {
		if address := entries[name]; address != "" {
			return withDefaultProxyScheme(address, "http")
		}
	}
	if address := entries["socks"]; address != "" {
		return withDefaultProxyScheme(address, "socks5")
	}
	return ""
}

// scutilProxyURL 把 macOS scutil --proxy 输出中启用的代理转换为代理 URL，依次取 HTTPS、HTTP 与 SOCKS
func scutilProxyURL(output string) string {
	values := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		if name, value, ok := strings.Cut(line, " : "); ok {
			values[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	for _, item := range []struct{ name, scheme string }{{"HTTPS", "http"}, {"HTTP", "http"}, {"SOCKS", "socks5"}} {
		host, port := values[item.name+"Proxy"], values[item.name+"Port"]
		if values[item.name+"Enable"] == "1" && host != "" && port != "" {
			return item.scheme + "://" + net.JoinHostPort(host, port)
		}
	}
	return ""
}

func redactedProxy(proxy string) string {
	parsed, err := url.Parse(proxy)
	if err != nil {
		return proxy
	}
	return parsed.Redacted()
}
