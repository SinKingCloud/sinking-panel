package ai

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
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
	if c.Provider != "" && c.Provider != "openai" && c.Provider != "anthropic" {
		return Config{}, errors.New("不支持的模型服务类型")
	}
	baseURL = strings.TrimSpace(baseURL)
	model = strings.TrimSpace(model)
	if (baseURL == "") != (model == "") {
		return Config{}, errors.New("请同时填写模型 Base URL 和模型名称")
	}
	if len(model) > 256 || strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return Config{}, errors.New("模型名称无效")
	}
	updated := Config{Provider: c.Provider, BaseURL: baseURL, Model: model}
	if baseURL != "" {
		endpoint, err := updated.endpoint()
		if err != nil {
			return Config{}, err
		}
		updated.BaseURL = strings.TrimRight(endpoint.String(), "/")
		if key != nil {
			updated.APIKey = strings.TrimSpace(*key)
			if len(updated.APIKey) > 8192 || strings.IndexFunc(updated.APIKey, unicode.IsControl) >= 0 {
				return Config{}, errors.New("API Key 无效")
			}
		} else {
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
			oldURL, err := c.endpoint()
			if err == nil && origin(oldURL) == origin(endpoint) {
				updated.APIKey = c.APIKey
			}
		}
	}
	return updated, nil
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
	return u, nil
}
