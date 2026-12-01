package ai

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/components/tool"
)

const maxModelResponseBytes = 128 << 10

// Message 是模型可见的一条用户或助手消息。
type Message struct {
	Role    string  `json:"role"`
	Content string  `json:"content"`
	Images  []Image `json:"images,omitempty"`
}

// Image 是随用户消息发送的图片。Data 是不带 data URL 前缀的 Base64 正文。
type Image struct {
	MIMEType string `json:"mime_type"`
	Data     string `json:"data"`
}

// Tool 是 Eino 原生工具接口。一个工具列表可同时使用 AgentTool 和已有的 Eino 工具。
type Tool = tool.BaseTool

// Request 描述本轮输入。Prompt 会作为用户消息追加到 Messages。
type Request struct {
	Model        string
	Instructions string
	Prompt       string
	Messages     []Message
	Tools        []Tool
	Skills       skill.Backend // 提供技能目录，模型选中技能后通过 Get 读取正文。
	RunOptions   []adk.AgentRunOption
	UseAgent     bool         // 即使没有工具或运行选项，也使用 Eino ADK。
	OnText       func(string) // 接收当前已生成的完整正文。
	Memory       Memory
}

// Memory 为自行管理会话的调用方提供服务端续接和历史回退。
type Memory struct {
	ResponseID  string
	LoadHistory func(context.Context) ([]Message, error) // 只返回此前的消息。
	OnExpired   func(context.Context) error              // 可选，通知调用方清理失效的响应 ID。
}

// Response 包含最终正文，以及上游允许续接时返回的响应 ID。
type Response struct {
	Text       string
	ResponseID string
}

// Client 可并发复用，配置在创建后保持固定。
type Client struct {
	config   Config
	endpoint *url.URL
	http     *http.Client
	chatOnly atomic.Bool
}

// NewClient 校验模型连接。只查询 Models 时可以省略默认模型。
func NewClient(config Config) (*Client, error) {
	config, endpoint, err := config.normalized()
	if err != nil {
		return nil, err
	}
	if endpoint == nil {
		return nil, errors.New("请填写模型 Base URL")
	}
	return &Client{config: config, endpoint: endpoint, http: &http.Client{
		Timeout:       3 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) ready() error {
	if c == nil || c.endpoint == nil {
		return errors.New("请先创建模型客户端")
	}
	return nil
}

func (c *Client) authorize(req *http.Request) {
	if c.config.Provider == Anthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		if c.config.APIKey != "" {
			req.Header.Set("x-api-key", c.config.APIKey)
		}
	} else if c.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
}

// Chat 发送一轮对话。传入工具或运行选项时自动使用 Eino ADK。
func (c *Client) Chat(ctx context.Context, req Request) (Response, error) {
	if err := c.ready(); err != nil {
		return Response{}, err
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	name, err := c.config.modelName(req.Model)
	if err != nil {
		return Response{}, err
	}
	req.Model = name
	if strings.TrimSpace(req.Prompt) != "" {
		req.Messages = slices.Concat(req.Messages, []Message{{Role: "user", Content: req.Prompt}})
	}
	if len(req.Messages) == 0 {
		return Response{}, errors.New("消息不能为空")
	}
	if req.UseAgent || len(req.Tools) != 0 || req.Skills != nil || len(req.RunOptions) != 0 {
		return c.runAgent(ctx, req)
	}
	var last string
	var onText func(string)
	if req.OnText != nil {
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

	// 同一轮最多读一次历史。Responses 续接成功时无需查询存储。
	var result Response
	previous := req.Memory.ResponseID
	loadHistory := req.Memory.LoadHistory != nil
	recoveringBadRequest := false
	for {
		chat := c.chatOnly.Load()
		if loadHistory && (previous == "" || chat || c.config.Provider == Anthropic) {
			req.Messages, err = req.withHistory(ctx)
			if err != nil {
				return Response{}, err
			}
			loadHistory = false
		}
		switch {
		case c.config.Provider == Anthropic:
			result.Text, err = c.anthropic(ctx, name, req.Instructions, req.Messages, onText)
		case chat:
			if req.Instructions != "" {
				req.Messages = append([]Message{{Role: "system", Content: req.Instructions}}, req.Messages...)
			}
			result.Text, err = c.completions(ctx, name, req.Messages, onText)
		default:
			result.Text, result.ResponseID, err = c.responses(ctx, name, req.Instructions, previous, req.Messages, onText)
			switch {
			case errors.Is(err, errResponsesUnsupported):
				c.chatOnly.Store(true)
				continue
			case previous != "" && errors.Is(err, errPreviousResponseMissing):
				if req.Memory.OnExpired != nil {
					if e := req.Memory.OnExpired(ctx); e != nil {
						return Response{}, e
					}
				}
				if req.Memory.LoadHistory != nil {
					previous = ""
					continue
				}
			case previous != "" && errors.Is(err, errContinuationBadRequest) && req.Memory.LoadHistory != nil:
				// 通用 400 也可能来自输入，补发历史成功后再清理游标。
				previous = ""
				recoveringBadRequest = true
				continue
			case err == nil && recoveringBadRequest && req.Memory.OnExpired != nil:
				err = req.Memory.OnExpired(ctx)
			}
		}
		if err != nil {
			return Response{}, err
		}
		break
	}
	result.Text = result.visibleText()
	if strings.TrimSpace(result.Text) == "" {
		return Response{}, errors.New("模型回复为空")
	}
	if req.OnText != nil && result.Text != last {
		req.OnText(result.Text)
	}
	return result, nil
}

func (r Request) withHistory(ctx context.Context) ([]Message, error) {
	if r.Memory.LoadHistory == nil {
		return r.Messages, nil
	}
	past, err := r.Memory.LoadHistory(ctx)
	if err != nil {
		return nil, err
	}
	if len(past) == 0 {
		return r.Messages, nil
	}
	return slices.Concat(past, r.Messages), nil
}
