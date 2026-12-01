package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino-ext/components/model/agenticclaude"
	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// AgentModel 返回当前连接的原生 Eino 模型，可直接用于 ADK、Graph、Middleware 或 CheckPoint。
func (c *Client) AgentModel(ctx context.Context, name string) (model.AgenticModel, error) {
	if err := c.ready(); err != nil {
		return nil, err
	}
	name, err := c.config.modelName(name)
	if err != nil {
		return nil, err
	}
	return c.agentModel(ctx, name, c.chatOnly.Load())
}

func (c *Client) agentModel(ctx context.Context, name string, chat bool) (model.AgenticModel, error) {
	httpClient := *c.http
	httpClient.Transport = agentTransport{c}
	if c.config.Provider == Anthropic {
		// Claude SDK 在发送前要求凭据。无鉴权网关使用占位值，transport 只发送面板配置的凭据。
		key := c.config.APIKey
		if key == "" {
			key = "unused"
		}
		return agenticclaude.New(ctx, &agenticclaude.Config{
			BaseURL: c.config.BaseURL, APIKey: key, Model: name, MaxTokens: 4096, HTTPClient: &httpClient,
		})
	}
	if chat {
		return agenticopenai.NewChatModel(ctx, &agenticopenai.ChatConfig{
			BaseURL: c.config.BaseURL, APIKey: c.config.APIKey, Model: name, HTTPClient: &httpClient,
		})
	}
	return agenticopenai.NewResponsesModel(ctx, &agenticopenai.ResponsesConfig{
		BaseURL: c.config.BaseURL, APIKey: c.config.APIKey, Model: name, HTTPClient: &httpClient,
		EnableAutoCache: true, MaxRetries: new(0),
	})
}

type agentTransport struct{ client *Client }
type agentHTTPState struct {
	failure      error
	stream       bool
	jsonResponse *http.Response
	noStore      atomic.Bool
}

var errAgentStreamUnsupported = errors.New("模型不支持流式输出")

type agentHTTPKey struct{}

// Responses SDK 没有暴露 store。数据直接读入 SDK 的缓冲区，只有跨两次 Read 的行需要暂存。
type agentResponseBody struct {
	io.ReadCloser
	partial []byte
	state   *agentHTTPState
}

func (b *agentResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	data := p[:n]
	for len(data) > 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete && err == nil {
			b.partial = append(b.partial, line...)
			break
		}
		if len(b.partial) > 0 {
			line = append(b.partial, line...)
			b.partial = line[:0]
		}
		b.observe(line)
		data = rest
	}
	if err != nil && len(b.partial) > 0 {
		b.observe(b.partial)
		b.partial = nil
	}
	return n, err
}

func (b *agentResponseBody) observe(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"response.completed"`)) || !bytes.Contains(data, []byte(`"store"`)) {
		return
	}
	var event struct {
		Type     string
		Response struct{ Store *bool }
	}
	if json.Unmarshal(data, &event) == nil && event.Type == "response.completed" && event.Response.Store != nil {
		b.state.noStore.Store(!*event.Response.Store)
	}
}

// SDK 使用面板配置的地址与凭据；统一拦截网关错误，避免原始响应携带敏感内容进入日志。
func (t agentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c := t.client
	state, _ := req.Context().Value(agentHTTPKey{}).(*agentHTTPState)
	if state != nil && state.jsonResponse != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		resp := state.jsonResponse
		state.jsonResponse = nil
		return resp, nil
	}
	req = req.Clone(req.Context())
	if c.config.Provider == Anthropic {
		// Claude SDK 自行附加 /v1/messages，面板的 BaseURL 已是完整 API 前缀。
		req.URL = c.endpoint.JoinPath("messages")
	}
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	c.authorize(req)
	transport := c.http.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 4<<20)
		mime := strings.ToLower(resp.Header.Get("Content-Type"))
		responses := strings.HasSuffix(req.URL.Path, "/responses")
		if state != nil && responses && strings.Contains(mime, "text/event-stream") {
			resp.Body = &agentResponseBody{ReadCloser: resp.Body, state: state}
		}
		if state != nil && (responses || state.stream) && strings.Contains(mime, "application/json") {
			// SDK 结束流请求时会取消其 HTTP 上下文。回放 JSON 前先读完并关闭原连接。
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				return nil, readErr
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			if responses {
				var metadata struct{ Store *bool }
				if json.Unmarshal(body, &metadata) == nil {
					state.noStore.Store(metadata.Store != nil && !*metadata.Store)
				}
			}
			if state.stream {
				// 对方直接返回了完整 JSON；交给同一 SDK 的 Generate 解析，避免重复发请求。
				state.jsonResponse = resp
				empty := new(http.Response)
				*empty = *resp
				empty.Header = resp.Header.Clone()
				empty.Header.Set("Content-Type", "text/event-stream")
				empty.Body = http.NoBody
				empty.ContentLength = 0
				return empty, nil
			}
		}
		return resp, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	resp.Body.Close()
	if state != nil {
		problem := c.responseProblem(body)
		var failure error
		if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && problem.streamUnsupported() {
			failure = errAgentStreamUnsupported
		} else if strings.HasSuffix(req.URL.Path, "/responses") {
			// SDK 也可能在工具调用之间自动续接，具体是否重试由本轮状态决定。
			failure = problem.responsesError(resp.StatusCode, body, true)
		}
		if failure == nil {
			failure = problem.httpError(resp.StatusCode)
		}
		state.failure = failure
	}
	// 保留实际 HTTP 状态，供 SDK 执行其正常的错误处理。
	resp.Body = io.NopCloser(strings.NewReader(`{"error":{"message":"model request failed"}}`))
	resp.ContentLength = -1
	return resp, nil
}

// agentTurn 只重试当前模型请求。已经返回给 Runner 的工具调用与执行结果始终保留。
type agentTurn struct {
	onText               func(string)
	result               Response
	client               *Client
	name, previous       string
	chat                 bool
	replayThrough        int // 此位置之前的续接 ID 已失效，之后成功生成的 ID 仍交给 SDK 使用。
	noStream             bool
	httpState            *agentHTTPState
	adapter              model.AgenticModel
	prefix, instructions int
	history              func() ([]*schema.AgenticMessage, error)
}

// Messages 中的角色来自调用方，工具调用和工具结果则由 Eino 在当前轮中生成并关联。
func (c *Client) agentMessages(messages []Message) ([]*schema.AgenticMessage, error) {
	turns, err := inputTurns(messages, true)
	if err != nil {
		return nil, err
	}
	out := make([]*schema.AgenticMessage, 0, len(turns))
	for _, msg := range turns {
		switch msg.role {
		case "system":
			out = append(out, schema.SystemAgenticMessage(msg.text))
		case "user":
			if len(msg.blocks) == 0 {
				out = append(out, schema.UserAgenticMessage(msg.text))
			} else {
				out = append(out, &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser, ContentBlocks: msg.blocks})
			}
		case "assistant":
			out = append(out, &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.AssistantGenText{Text: msg.text})}})
		default:
			return nil, fmt.Errorf("不支持的消息角色 %q", msg.role)
		}
	}
	return out, nil
}

func (m *agentTurn) Generate(ctx context.Context, in []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	sr, err := m.call(ctx, in, false, opts...)
	if err != nil {
		return nil, err
	}
	defer sr.Close()
	msg, err := sr.Recv()
	if err != nil {
		return nil, err
	}
	if _, err = sr.Recv(); !errors.Is(err, io.EOF) {
		return nil, err
	}
	return msg, nil
}
func (m *agentTurn) Stream(ctx context.Context, in []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	return m.call(ctx, in, true, opts...)
}

func (m *agentTurn) call(ctx context.Context, input []*schema.AgenticMessage, streaming bool, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	for {
		in := input
		options := opts
		if m.httpState != nil && m.httpState.noStore.Load() && m.history != nil {
			m.replayThrough = len(input)
			m.previous = ""
		}
		if m.replayThrough > 0 {
			past, err := m.history()
			if err != nil {
				return nil, err
			}
			// 替换最初的请求消息，保留系统指令及当前调用已发生的所有工具交互。
			n := m.instructions
			if n+m.prefix > len(input) {
				return nil, errors.New("恢复模型上下文失败")
			}
			in = make([]*schema.AgenticMessage, 0, len(input)-m.prefix+len(past))
			in = append(in, input[:n]...)
			in = append(in, past...)
			for i := n + m.prefix; i < len(input); i++ {
				item := input[i]
				if !m.chat && i < m.replayThrough && item.Extra != nil {
					// Responses 历史重建时跳过旧游标，保留原始消息供 ADK 使用。
					copy := *item
					copy.Extra = nil
					item = &copy
				}
				in = append(in, item)
			}
		} else if m.previous != "" {
			options = append(append([]model.Option(nil), opts...), agenticopenai.WithHeadPreviousResponseID(m.previous))
		}
		var err error
		if m.adapter == nil {
			m.adapter, err = m.client.agentModel(ctx, m.name, m.chat)
			if err != nil {
				return nil, err
			}
		}
		adapter := m.adapter
		state := &agentHTTPState{stream: streaming && !m.noStream}
		callCtx := context.WithValue(ctx, agentHTTPKey{}, state)
		var sr *schema.StreamReader[*schema.AgenticMessage]
		if state.stream {
			sr, err = adapter.Stream(callCtx, in, options...)
			if state.jsonResponse != nil {
				m.noStream = true
				if sr != nil {
					sr.Close()
				}
			}
		}
		if !state.stream || state.jsonResponse != nil {
			var msg *schema.AgenticMessage
			msg, err = adapter.Generate(callCtx, in, options...)
			if err == nil {
				sr = schema.StreamReaderFromArray([]*schema.AgenticMessage{msg})
			}
		}
		if err == nil {
			m.httpState = state
			return m.checked(sr), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if state.failure == nil {
			return nil, errors.New("模型请求失败，请检查模型服务和网络连接")
		}
		if errors.Is(state.failure, errAgentStreamUnsupported) && state.stream {
			m.noStream = true
			continue
		}
		if !m.chat && m.client.config.Provider != Anthropic {
			switch {
			case errors.Is(state.failure, errResponsesUnsupported):
				m.chat = true
				m.adapter = nil
				m.client.chatOnly.Store(true)
				if m.history != nil {
					m.replayThrough = len(input)
				}
				m.previous = ""
				continue
			case m.replayThrough < len(input) && m.history != nil && (errors.Is(state.failure, errPreviousResponseMissing) || (m.previous != "" || len(input) > m.prefix+m.instructions) && errors.Is(state.failure, errContinuationBadRequest)):
				m.replayThrough = len(input)
				m.previous = ""
				continue
			}
		}
		return nil, state.failure
	}
}

// SDK 也会对截断的 SSE 返回 EOF。只有模型明确结束的一条消息才能推进工具循环。
func (m *agentTurn) checked(src *schema.StreamReader[*schema.AgenticMessage]) *schema.StreamReader[*schema.AgenticMessage] {
	complete := false
	var text strings.Builder
	var responseID string
	var prefix textPrefix
	var next time.Time
	published := 0
	publish := func() {
		if m.onText != nil && text.Len() != published {
			if visible := prefix.visible(text.String()); visible != "" {
				m.onText(visible)
			}
			published = text.Len()
		}
	}
	truncated := errors.New("模型回复中途断开或未正常完成")
	return schema.StreamReaderWithConvert(src, func(msg *schema.AgenticMessage) (*schema.AgenticMessage, error) {
		if msg == nil {
			return nil, nil
		}
		if msg.Role == schema.AgenticRoleTypeAssistant {
			for _, block := range msg.ContentBlocks {
				if block != nil && block.AssistantGenText != nil {
					delta := block.AssistantGenText.Text
					if len(delta) > maxModelResponseBytes-text.Len() {
						return nil, errors.New("模型回复超出大小限制")
					}
					text.WriteString(delta)
				}
			}
			if m.onText != nil && text.Len() != published {
				if now := time.Now(); !now.Before(next) {
					publish()
					next = now.Add(120 * time.Millisecond)
				}
			}
		}
		if msg.ResponseMeta == nil {
			return msg, nil
		}
		meta := msg.ResponseMeta
		switch {
		case meta.OpenAIExtension != nil:
			if id := meta.OpenAIExtension.ID; id != "" {
				responseID = id
			}
			switch meta.OpenAIExtension.Status {
			case "completed":
				complete = true
			case "failed", "cancelled", "incomplete":
				return nil, errors.New("模型回复未正常完成")
			}
		case meta.ClaudeExtension != nil:
			switch meta.ClaudeExtension.StopReason {
			case "end_turn", "tool_use", "stop_sequence":
				complete = true
			}
		default:
			if ext, ok := meta.Extension.(*agenticopenai.ChatResponseMetaExtension); ok && ext != nil {
				complete = complete || ext.FinishReason == "stop" || ext.FinishReason == "tool_calls"
			}
		}
		return msg, nil
	}, schema.WithErrWrapper(func(error) error { return truncated }), schema.WithOnEOF(func() (any, error) {
		if !complete {
			return nil, truncated
		}
		// ADK 可能在推送事件前就开始工具调用。先发布本条消息最后一段，再允许工具执行。
		publish()
		m.result = Response{Text: text.String(), ResponseID: responseID}
		return nil, io.EOF
	}))
}
