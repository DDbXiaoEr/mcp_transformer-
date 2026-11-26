package main

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen  string         `yaml:"listen"`
	Admin   AdminConfig    `yaml:"admin"`
	Servers []ServerConfig `yaml:"servers"`
}

type AdminConfig struct {
	Listen      string `yaml:"listen"`
	StatusPath  string `yaml:"statusPath"`
	ControlPath string `yaml:"controlPath"`
}

// 上游传输类型。默认为 stdio，兼容原有配置。
const (
	transportStdio          = "stdio"
	transportSSE            = "sse"
	transportStreamableHTTP = "streamablehttp"
)

type ServerConfig struct {
	Name            string            `yaml:"name"`
	Endpoint        string            `yaml:"endpoint"`
	Version         string            `yaml:"version"`
	ProtocolVersion string            `yaml:"protocolVersion"`
	Transport       string            `yaml:"transport"` // stdio（默认）/ sse / streamablehttp
	Command         string            `yaml:"command"`   // stdio：启动命令
	Args            []string          `yaml:"args"`      // stdio：命令参数
	Env             map[string]string `yaml:"env"`       // stdio：子进程环境变量
	URL             string            `yaml:"url"`       // sse / streamablehttp：上游地址
	Headers         map[string]string `yaml:"headers"`   // sse / streamablehttp：请求头（如鉴权）
}

const (
	defaultStatusPath  = "/__admin/status"
	defaultControlPath = "/__admin/control"
	defaultListen      = ":8080"
	defaultAdminListen = ":8081"
)

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.Servers) == 0 {
		return nil, fmt.Errorf("no servers configured")
	}
	for i := range cfg.Servers {
		t := normalizeTransport(cfg.Servers[i].Transport)
		if t == "" {
			return nil, fmt.Errorf("server %q: unsupported transport %q (valid: %s, %s, %s)",
				cfg.Servers[i].Name, cfg.Servers[i].Transport, transportStdio, transportSSE, transportStreamableHTTP)
		}
		cfg.Servers[i].Transport = t
	}
	return &cfg, nil
}

// normalizeTransport 接受若干别名并返回规范化的传输名；空值视为 stdio。
func normalizeTransport(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", "stdio":
		return transportStdio
	case "sse":
		return transportSSE
	case "streamablehttp", "streamable-http", "streamable_http":
		return transportStreamableHTTP
	default:
		return ""
	}
}

func validateServer(sc *ServerConfig) error {
	if sc.Name == "" {
		return fmt.Errorf("name is required")
	}
	if sc.Endpoint == "" {
		return fmt.Errorf("endpoint is required")
	}
	if !strings.HasPrefix(sc.Endpoint, "/") {
		return fmt.Errorf("endpoint must start with '/'")
	}
	if sc.ProtocolVersion != "" && !slices.Contains(mcp.ValidProtocolVersions, sc.ProtocolVersion) {
		return fmt.Errorf("unsupported protocolVersion %q (valid: %s)", sc.ProtocolVersion, strings.Join(mcp.ValidProtocolVersions, ", "))
	}

	switch sc.Transport {
	case transportStdio:
		if sc.Command == "" {
			return fmt.Errorf("command is required for stdio transport")
		}
	case transportSSE, transportStreamableHTTP:
		if sc.URL == "" {
			return fmt.Errorf("url is required for %s transport", sc.Transport)
		}
		u, err := url.Parse(sc.URL)
		if err != nil {
			return fmt.Errorf("invalid url: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("url must use http or https scheme")
		}
		if u.Host == "" {
			return fmt.Errorf("url must include a host")
		}
	default:
		return fmt.Errorf("unsupported transport %q", sc.Transport)
	}
	return nil
}

func adminPaths(a AdminConfig) (string, string) {
	statusPath := a.StatusPath
	if statusPath == "" {
		statusPath = defaultStatusPath
	}
	controlPath := a.ControlPath
	if controlPath == "" {
		controlPath = defaultControlPath
	}
	return statusPath, controlPath
}

func validateAdminPath(path, field string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%s must start with '/'", field)
	}
	return nil
}

func envList(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}
