package ai

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
)

const maxModelResponseBytes = 128 << 10

// Message 是模型可见的一条用户或助手消息。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Tool 是 Eino 原生工具接口。一个工具列表可同时使用 AgentTool 和已有的 Eino 工具。
type Tool = tool.BaseTool

// Request 描述本轮输入。History 按需重建含本轮消息的完整上下文。
// OnText 接收目前已生成的公开正文，可直接替换界面中的上一版文本。
type Request struct {
	Model        string
	Instructions string
	PreviousID   string
	Messages     []Message
	Tools        []Tool
	History      func() ([]Message, error)
	OnText       func(string)
	OnExpired    func() error // 上一次回复已失效，调用方可清理已保存的 ID。
}

// Response.ID 可用于续接支持服务端记忆的模型。
type Response struct {
	Text string
	ID   string
}

// Client 可并发复用，配置在创建后保持固定。
type Client struct {
	config   Config
	endpoint *url.URL
	err      error
	http     *http.Client
	chatOnly atomic.Bool
}

func NewClient(config Config) *Client {
	c := &Client{http: &http.Client{
		Timeout:       3 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	c.config, c.err = config.WithSettings(config.BaseURL, config.Model, &config.APIKey)
	if c.err == nil && c.config.BaseURL != "" {
		c.endpoint, c.err = c.config.endpoint()
	}
	return c
}

func (c *Client) ready() error {
	if c.err != nil {
		return c.err
	}
	if c.endpoint == nil {
		return errors.New("请先配置 AI 模型地址和名称")
	}
	return nil
}

func (c *Client) authorize(req *http.Request) {
	if c.config.Provider == "anthropic" {
		req.Header.Set("anthropic-version", "2023-06-01")
		if c.config.APIKey != "" {
			req.Header.Set("x-api-key", c.config.APIKey)
		}
	} else if c.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
}

// Complete 发送一轮对话；传入工具或原生运行选项时，由 Eino 自动执行工具并继续回答。
func (c *Client) Complete(ctx context.Context, req Request, options ...adk.AgentRunOption) (Response, error) {
	if len(req.Tools) != 0 || len(options) != 0 {
		return c.RunAgent(ctx, req, options...)
	}
	if err := c.ready(); err != nil {
		return Response{}, err
	}
	model := c.config.Model
	if req.Model != "" {
		model = strings.TrimSpace(req.Model)
		if model == "" || len(model) > 256 || strings.IndexFunc(model, unicode.IsControl) >= 0 {
			return Response{}, errors.New("模型名称无效")
		}
	}
	history := sync.OnceValues(func() ([]Message, error) {
		if req.History != nil {
			return req.History()
		}
		return req.Messages, nil
	})
	var onText func(string)
	if req.OnText != nil {
		var last string
		var next time.Time
		onText = func(text string) {
			now := time.Now()
			if now.Before(next) {
				return
			}
			if text != "" && text != last {
				req.OnText(text)
				last = text
				next = now.Add(120 * time.Millisecond)
			}
		}
	}
	var text, id string
	var err error
	if c.config.Provider == "anthropic" {
		messages, err := history()
		if err != nil {
			return Response{}, err
		}
		// Messages API 无服务端续接游标，模型返回的消息 ID 不能充当上一轮上下文。
		text, err = c.anthropic(ctx, model, req.Instructions, messages, onText)
		if err != nil {
			return Response{}, err
		}
	} else {
		useChat := c.chatOnly.Load()
		if !useChat {
			previous := req.PreviousID
			var recoveringBadRequest bool
			for {
				input := req.Messages
				if previous == "" {
					input, err = history()
					if err != nil {
						return Response{}, err
					}
				}
				text, id, err = c.responses(ctx, model, req.Instructions, previous, input, onText)
				if errors.Is(err, errResponsesUnsupported) {
					c.chatOnly.Store(true)
					useChat = true
				} else if previous != "" && errors.Is(err, errContinuationBadRequest) && req.History != nil {
					// 通用 400 也可能是输入问题，先用完整历史验证，成功才清除旧游标。
					previous = ""
					recoveringBadRequest = true
					continue
				} else if previous != "" && errors.Is(err, errPreviousResponseMissing) {
					if req.OnExpired != nil {
						if e := req.OnExpired(); e != nil {
							return Response{}, e
						}
					}
					if req.History == nil {
						return Response{}, err
					}
					previous = ""
					continue
				} else if err != nil {
					return Response{}, err
				} else if recoveringBadRequest && req.OnExpired != nil {
					if e := req.OnExpired(); e != nil {
						return Response{}, e
					}
				}
				break
			}
		}
		if useChat {
			messages, err := history()
			if err != nil {
				return Response{}, err
			}
			if req.Instructions != "" {
				messages = append([]Message{{Role: "system", Content: req.Instructions}}, messages...)
			}
			text, err = c.completions(ctx, model, messages, onText)
			if err != nil {
				return Response{}, err
			}
		}
	}
	result := Response{Text: text, ID: id}
	result.Text = result.VisibleText()
	if strings.TrimSpace(result.Text) == "" {
		return Response{}, errors.New("模型回复为空")
	}
	return result, nil
}
