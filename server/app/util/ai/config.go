package ai

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

const (
	OpenAI    = "openai"
	Anthropic = "anthropic"
)

// Config 指定模型 API 地址、默认模型和访问密钥。
type Config struct {
	Provider string // openai（默认）或 anthropic
	BaseURL  string
	Model    string
	APIKey   string
}

// WithSettings 校验并规范化用户输入。未提供新密钥时，只在同一来源下沿用原密钥。
func (c Config) WithSettings(baseURL, model string, key *string) (Config, error) {
	baseURL = strings.TrimSpace(baseURL)
	model = strings.TrimSpace(model)
	if (baseURL == "") != (model == "") {
		return Config{}, errors.New("请同时填写模型 Base URL 和模型名称")
	}
	updated := Config{Provider: c.Provider, BaseURL: baseURL, Model: model}
	if key != nil && baseURL != "" {
		updated.APIKey = *key
	}
	updated, endpoint, err := updated.normalized()
	if err != nil {
		return Config{}, err
	}
	if key == nil && endpoint != nil && c.APIKey != "" {
		origin := func(u *url.URL) string {
			port := u.Port()
			if port == "" {
				if u.Scheme == "https" {
					port = "443"
				} else {
					port = "80"
				}
			}
			return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
		}
		if oldURL, err := c.endpoint(); err == nil && origin(oldURL) == origin(endpoint) {
			updated.APIKey = c.APIKey
		}
	}
	return updated, nil
}

func (c Config) normalized() (Config, *url.URL, error) {
	if c.Provider == "" {
		c.Provider = OpenAI
	} else if c.Provider != OpenAI && c.Provider != Anthropic {
		return Config{}, nil, errors.New("不支持的模型服务类型")
	}
	c.BaseURL = strings.TrimSpace(c.BaseURL)
	c.Model = strings.TrimSpace(c.Model)
	if c.Model != "" {
		if _, err := c.modelName(c.Model); err != nil {
			return Config{}, nil, err
		}
	}
	c.APIKey = strings.TrimSpace(c.APIKey)
	if len(c.APIKey) > 8192 || strings.IndexFunc(c.APIKey, unicode.IsControl) >= 0 {
		return Config{}, nil, errors.New("API Key 无效")
	}
	if c.BaseURL == "" {
		return c, nil, nil
	}
	endpoint, err := c.endpoint()
	if err != nil {
		return Config{}, nil, err
	}
	c.BaseURL = strings.TrimRight(endpoint.String(), "/")
	return c, endpoint, nil
}

func (c Config) modelName(name string) (string, error) {
	if name == "" {
		name = c.Model
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("请指定模型名称")
	}
	if len(name) > 256 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("模型名称无效")
	}
	return name, nil
}

func (c Config) endpoint() (*url.URL, error) {
	raw := c.BaseURL
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("请输入完整的模型 Base URL，地址不能包含凭据、查询参数或片段")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("模型服务端口无效")
		}
	}
	local := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, errors.New("远程模型需要 HTTPS，本机回环地址可使用 HTTP")
	}
	// Transport 直接使用 JoinPath 的结果，HTTP 请求路径需要从 / 开始。
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}
